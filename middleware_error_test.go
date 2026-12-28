package h_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/htest"
	"github.com/jacoelho/h/mw"
	"github.com/jacoelho/h/problem"
)

var errDenied = errors.New("denied")

func failWith(err error, before func(http.ResponseWriter)) h.Middleware {
	return func(http.Handler) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, _ *http.Request) error {
			if before != nil {
				before(w)
			}
			return err
		}
	}
}

func TestMiddlewareErrorUsesItsScope(t *testing.T) {
	denied := func(status int) problem.Mapper {
		return problem.Is(errDenied, problem.Problem{Status: status})
	}
	for _, tc := range []struct {
		name   string
		status int
		format problem.Format
		setup  func(r *h.Router, fail h.Middleware)
	}{
		{"root", 401, problem.RFC9457, func(r *h.Router, fail h.Middleware) {
			r.Use(fail)
			r.Get("/", respond(h.OK(item{})))
		}},
		{"group", 403, problem.Text, func(r *h.Router, fail h.Middleware) {
			r.Group("", h.Errors(denied(403)), h.ProblemFormats(problem.Text), h.Use(fail)).Get("/", respond(h.OK(item{})))
		}},
		{"route", 404, problem.RFC9457, func(r *h.Router, fail h.Middleware) {
			r.Get("/", respond(h.OK(item{})), h.Errors(denied(404)), h.Use(fail))
		}},
		{"inside Handle", 409, problem.RFC9457, func(r *h.Router, fail h.Middleware) {
			r.Handle("GET", "/", fail(nil), h.Errors(denied(409)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errs htest.Errors
			var logs bytes.Buffer
			r := newRouter(t, h.Config{OnError: errs.OnError, Errors: denied(401)})
			r.Use(accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&logs, nil))).Status().Abnormal()))
			tc.setup(r, failWith(errDenied, nil))
			w := htest.New(t, r).Do("GET", "/", nil)
			w.Expect(t, tc.status)
			if got := w.Header().Get("Content-Type"); got != tc.format.MediaType() {
				t.Errorf("content type %q", got)
			}
			if len(errs.All()) != 1 || !errors.Is(errs.Last(t).Err, errDenied) || errs.Last(t).Problem.Status != tc.status {
				t.Errorf("failures %+v", errs.All())
			}
			if got := logs.String(); !strings.Contains(got, "status="+w.Result().Status[:3]) || strings.Contains(got, "abnormal") {
				t.Errorf("access log %q", got)
			}
		})
	}
}

func TestMiddlewareRequestErrorAsksRequestErrorsMappers(t *testing.T) {
	r := newRouter(t, h.Config{RequestErrors: problem.Is(errDenied, problem.Problem{Status: 503, Header: http.Header{"Retry-After": {"1"}}})})
	r.Use(failWith(&h.RequestError{Status: 503, Err: errDenied}, nil))
	w := htest.New(t, r).Do("GET", "/", nil)
	w.Expect(t, 503)
	if w.Header().Get("Retry-After") != "1" {
		t.Errorf("headers %v", w.Header())
	}
}

func TestMiddlewareErrorAfterTheResponseStartedAborts(t *testing.T) {
	var errs htest.Errors
	r := newRouter(t, h.Config{OnError: errs.OnError})
	r.Use(failWith(errDenied, func(w http.ResponseWriter) { _, _ = io.WriteString(w, "partial") }))
	w := htest.New(t, r).Do("GET", "/", nil)
	if !w.Aborted || w.Body.String() != "partial" {
		t.Errorf("aborted %v, body %q", w.Aborted, w.Body)
	}
	if len(errs.All()) != 1 || !errors.Is(errs.Last(t).Err, errDenied) || !errors.Is(errs.Last(t).Err, h.ErrEncodeAfterCommit) {
		t.Errorf("failures %+v", errs.All())
	}
}

func TestRecoveryMiddlewareCannotEndACutResponse(t *testing.T) {
	var errs htest.Errors
	r := newRouter(t, h.Config{OnError: errs.OnError})
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer func() { _ = recover() }()
			next.ServeHTTP(w, req)
		})
	}))
	r.Handle("GET", "/", func(w http.ResponseWriter, _ *http.Request) error {
		_, _ = io.WriteString(w, "partial")
		return errDenied
	})
	if w := htest.New(t, r).Do("GET", "/", nil); !w.Aborted || len(errs.All()) != 1 {
		t.Errorf("aborted %v, failures %+v", w.Aborted, errs.All())
	}
}

func TestMiddlewareErrorIsReportedBehindAWriterWithoutUnwrap(t *testing.T) {
	var errs htest.Errors
	r := newRouter(t, h.Config{OnError: errs.OnError})
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			req = req.WithContext(context.WithValue(req.Context(), markerKey{}, "outer"))
			next.ServeHTTP(struct{ http.ResponseWriter }{w}, req)
		})
	}), failWith(errDenied, nil))
	htest.New(t, r).Do("GET", "/", nil).Expect(t, 500)
	if len(errs.All()) != 1 || !errors.Is(errs.Last(t).Err, errDenied) || errs.Last(t).Request.Context().Value(markerKey{}) != "outer" {
		t.Errorf("failures %+v", errs.All())
	}
}

type discardingWriter struct{ http.ResponseWriter }

func (discardingWriter) WriteHeader(int) {}

func (discardingWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w discardingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestBufferingMiddlewareCanReplaceAnAbortedResponse(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer func() {
				if recover() != nil {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, "fallback")
				}
			}()
			next.ServeHTTP(discardingWriter{w}, req)
		})
	}))
	r.Handle("GET", "/", func(w http.ResponseWriter, _ *http.Request) error {
		_, _ = io.WriteString(w, "partial")
		return errDenied
	})
	w := htest.New(t, r).Do("GET", "/", nil)
	if w.Expect(t, http.StatusBadGateway); w.Aborted || w.Body.String() != "fallback" {
		t.Errorf("aborted %v, body %q", w.Aborted, w.Body)
	}
}

func TestProblemRestoresFieldsOuterMiddlewareSet(t *testing.T) {
	override := func(w http.ResponseWriter) { w.Header().Set("Cache-Control", "public, max-age=3600") }
	r := newRouter(t, h.Config{})
	r.Use(addHeader("Cache-Control", "no-store"))
	r.Get("/middleware", respond(h.OK(item{})), h.Use(failWith(errDenied, override)))
	r.Handle("GET", "/handle", failWith(errDenied, override)(nil))
	client := htest.New(t, r)
	for _, target := range []string{"/middleware", "/handle"} {
		w := client.Do("GET", target, nil)
		w.Expect(t, http.StatusInternalServerError)
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s Cache-Control %q", target, got)
		}
	}
}

func TestLimitOnNestedScopesTakesOneSlot(t *testing.T) {
	limit, err := mw.Limit(1)
	if err != nil {
		t.Fatal(err)
	}
	r := newRouter(t, h.Config{})
	r.Group("/g", h.Use(limit)).Get("/x", respond(h.NoContent[h.Empty]()), h.Use(limit))
	client := htest.New(t, r)
	for range 2 {
		client.Do("GET", "/g/x", nil).Expect(t, http.StatusNoContent)
	}
}

func TestLimitTakesOneSlotThroughATimeoutHandler(t *testing.T) {
	limit, err := mw.Limit(1)
	if err != nil {
		t.Fatal(err)
	}
	r := newRouter(t, h.Config{})
	r.Use(limit, h.Std(func(next http.Handler) http.Handler {
		return http.TimeoutHandler(next, time.Minute, "")
	}))
	r.Get("/x", respond(h.NoContent[h.Empty]()), h.Use(limit))
	htest.New(t, r).Do("GET", "/x", nil).Expect(t, http.StatusNoContent)
}

func TestLimitCountsARequestWhoseContextOutlivedItsSlot(t *testing.T) {
	limit, err := mw.Limit(1)
	if err != nil {
		t.Fatal(err)
	}
	r := newRouter(t, h.Config{})
	r.Use(limit)
	var kept context.Context
	var handler http.Handler
	nested := 0
	r.Handle("GET", "/keep", func(w http.ResponseWriter, req *http.Request) error {
		kept = context.WithoutCancel(req.Context())
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	r.Handle("GET", "/hold", func(w http.ResponseWriter, _ *http.Request) error {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(kept, "GET", "/keep", http.NoBody))
		nested = rec.Code
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	handler = handlerOf(t, r)
	send(t, handler, call{method: "GET", target: "/keep"}).Expect(t, http.StatusNoContent)
	send(t, handler, call{method: "GET", target: "/hold"}).Expect(t, http.StatusNoContent)
	if nested != http.StatusServiceUnavailable {
		t.Errorf("request with a kept context answered %d while the slot was taken, want 503", nested)
	}
}

func TestErrorAfterASilentHandlerIsAnsweredThroughGzip(t *testing.T) {
	commitFails := func(next http.Handler) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, req *http.Request) error {
			next.ServeHTTP(w, req)
			return &h.RequestError{Status: http.StatusConflict, Err: errors.New("commit failed")}
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		r := newRouter(t, h.Config{})
		r.Use(commitFails, mw.Gzip)
		r.Handle(method, "/", func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("Content-Type", "text/plain")
			return nil
		})
		req := httptest.NewRequestWithContext(t.Context(), method, "/", http.NoBody)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		handlerOf(t, r).ServeHTTP(w, req)
		if w.Code != http.StatusConflict || w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s answered %d %v", method, w.Code, w.Header())
		}
	}
}

func TestCanceledRequestHasNoGzipBody(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(mw.Gzip)
	r.Handle("GET", "/", func(w http.ResponseWriter, req *http.Request) error {
		w.Header().Set("Content-Type", "text/plain")
		return req.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	handlerOf(t, r).ServeHTTP(w, req)
	if w.Code != 499 || w.Body.Len() != 0 || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("%d %v, %d body bytes", w.Code, w.Header(), w.Body.Len())
	}
}
