package h_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/htest"
	"github.com/jacoelho/h/mw"
	"github.com/jacoelho/h/problem"
)

func TestEmptyGroupPreservesRoot(t *testing.T) {
	for _, base := range []string{"", "/shop"} {
		for _, prefix := range []string{"", "/orders"} {
			for _, path := range []string{"", "/"} {
				r := newRouter(t, h.Config{BasePath: base})
				g := r.Group(prefix).Group("", h.Use(addHeader("X-Scope", "group")))
				g.Get(path, respond(h.OK(item{"ok"})))
				target := base + prefix
				if prefix == "" {
					target += "/"
				}
				w := send(t, r, call{method: "GET", target: target})
				w.Expect(t, http.StatusOK)
				if w.Header().Get("X-Scope") != "group" {
					t.Fatal("scope lost")
				}
				send(t, r, call{method: "GET", target: strings.TrimSuffix(target, "/") + "/extra"}).Expect(t, http.StatusNotFound)
			}
		}
	}
}

func TestRoutes(t *testing.T) {
	r := newRouter(t, h.Config{BasePath: "/shop"})
	g := r.Group("/orders")
	g.Get("/{id}", respond(h.OK(item{"order"})))
	r.Handle("OPTIONS", "/docs/", h.Raw(http.NotFound))
	r.Fallback()
	want := []h.Route{{Method: "GET", Pattern: "/shop/orders/{id}"}, {Method: "OPTIONS", Pattern: "/shop/docs/{$}"}}
	got, err := g.Routes()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("routes %v, %v", got, err)
	}
	got[0].Method = "POST"
	got, err = r.Routes()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("modified routes %v, %v", got, err)
	}
	send(t, r, call{method: "HEAD", target: "/shop/orders/1"}).Expect(t, http.StatusOK)
	r.Use(passThrough)
	if _, err = r.Handler(); !errors.Is(err, h.ErrSetup) {
		t.Fatalf("registration after Routes: %v", err)
	}
	bad := newRouter(t, h.Config{})
	bad.Get("/x", respond(h.OK(item{})))
	bad.Get("/x", respond(h.OK(item{})))
	if routes, e := bad.Routes(); !errors.Is(e, h.ErrSetup) || routes != nil {
		t.Fatalf("partial inventory %v, %v", routes, e)
	}
}

func TestMiddlewareRecovery(t *testing.T) {
	for _, scope := range []string{"root", "group", "route"} {
		t.Run(scope, func(t *testing.T) {
			var log htest.Errors
			r := newRouter(t, h.Config{OnError: log.OnError, Errors: problem.Is(h.ErrPanic, problem.Problem{Status: 418})})
			fail := h.Std(func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					switch req.URL.Path {
					case "/abort":
						panic(http.ErrAbortHandler)
					case "/write":
						_, _ = io.WriteString(w, "partial")
					case "/flush":
						if err := http.NewResponseController(w).Flush(); err != nil {
							t.Fatal(err)
						}
					case "/switch":
						w.WriteHeader(http.StatusSwitchingProtocols)
					default:
						w.Header().Set("Content-Encoding", "invalid")
					}
					panic("private")
				})
			})
			var opts []h.Option
			switch scope {
			case "root":
				r.Use(fail)
			case "group":
				r = r.Group("", h.Use(fail), h.ProblemFormats(problem.Text))
			case "route":
				opts = []h.Option{h.Use(fail)}
			}
			r.Get("/{action}", respond(h.OK(item{})), opts...)
			client := htest.New(t, r)
			if !client.Do("GET", "/abort", nil).Aborted || len(log.All()) != 0 {
				t.Fatal("abort intercepted")
			}
			w := client.Do("GET", "/before", nil)
			w.Expect(t, 500)
			if strings.Contains(w.Body.String(), "private") || w.Header().Get("Content-Encoding") != "" || !errors.Is(log.Last(t).Err, h.ErrPanic) {
				t.Fatalf("panic response %s %v", w.Body, w.Header())
			}
			if scope == "group" && w.Header().Get("Content-Type") != problem.Text.MediaType() {
				t.Fatalf("wrong format %v", w.Header())
			}
			for _, target := range []string{"/write", "/flush", "/switch"} {
				w = client.Do("GET", target, nil)
				f := log.Last(t)
				if !w.Aborted || !errors.Is(f.Err, h.ErrPanic) || !errors.Is(f.Err, h.ErrEncodeAfterCommit) || w.Body.Len() > len("partial") {
					t.Fatalf("%s: %v %s", target, f.Err, w.Body)
				}
			}
			if len(log.All()) != 4 {
				t.Fatalf("got %d reports", len(log.All()))
			}
		})
	}
}

func TestObserverPanicCrossesMiddleware(t *testing.T) {
	calls := 0
	r := newRouter(t, h.Config{OnError: func(h.Failure) {
		calls++
		if calls == 1 {
			panic("observer")
		}
	}})
	r.Use(passThrough)
	r.Group("", h.Use(passThrough)).Get("/", failing(errors.New("failed")))
	defer func() {
		if v := recover(); v != "observer" || calls != 1 {
			t.Fatalf("panic %v calls %d", v, calls)
		}
	}()
	send(t, r, call{method: "GET", target: "/"})
}

func TestLimitSharedByGroup(t *testing.T) {
	if _, err := mw.Limit(0); err == nil {
		t.Fatal("accepted zero capacity")
	}
	limit, err := mw.Limit(1)
	if err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var errs htest.Errors
	r := newRouter(t, h.Config{OnError: errs.OnError})
	g := r.Group("", h.Use(limit))
	g.Get("/slow", h.Func(func(context.Context, h.Empty) (h.Empty, error) { close(entered); <-release; return h.Empty{}, nil }))
	g.Get("/fast", respond(h.OK(item{})))
	g.Get("/panic", respond(h.OK(item{})), h.Use(h.Std(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("panic") })
	})))
	s := handlerOf(t, r)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		defer close(done)
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/slow", http.NoBody))
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	cancel()
	result := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/fast", http.NoBody))
		result <- w.Code
	}()
	select {
	case code := <-result:
		if code != 503 {
			t.Fatalf("overload %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued instead of rejecting")
	}
	if f := errs.Last(t); !errors.Is(f.Err, mw.ErrLimit) || f.Problem.Status != 503 {
		t.Errorf("failure %+v, want mw.ErrLimit with 503", f)
	}
	unblock()
	<-done
	send(t, s, call{method: "GET", target: "/panic"}).Expect(t, 500)
	send(t, s, call{method: "GET", target: "/fast"}).Expect(t, 200)
}

func TestMiddlewarePanicAfterHints(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			panic("after hints")
		})
	}))
	s := serve(t, r)
	resp, _, err := get(t, s.URL+"/", nil)
	if err != nil || resp.StatusCode != http.StatusInternalServerError || resp.Header.Get("Content-Type") != problem.RFC9457.MediaType() {
		t.Fatalf("after hints %v %v", resp, err)
	}
}

func TestMiddlewarePanicAfterHijack(t *testing.T) {
	var log htest.Errors
	r := newRouter(t, h.Config{OnError: log.OnError})
	r.Use(h.Std(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
			panic("after hijack")
		})
	}))
	a, b := net.Pipe()
	defer b.Close()
	w := &hijackRecorder{httptest.NewRecorder(), a}
	defer func() {
		if v := recover(); v != any(http.ErrAbortHandler) || !errors.Is(log.Last(t).Err, h.ErrEncodeAfterCommit) || w.Body.Len() != 0 {
			t.Fatalf("panic %v, body %q", v, w.Body)
		}
	}()
	handlerOf(t, r).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/", http.NoBody))
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestOuterWritePreventsInnerProblem(t *testing.T) {
	for _, scope := range []string{"route", "endpoint", "handle", "missing", "wrong method"} {
		t.Run(scope, func(t *testing.T) {
			var log htest.Errors
			r := newRouter(t, h.Config{OnError: log.OnError})
			r.Use(h.Std(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					_, _ = io.WriteString(w, "prefix")
					next.ServeHTTP(mw.Record(w), req)
				})
			}))
			switch scope {
			case "route":
				r.Get("/", respond(h.OK(item{})), h.Use(h.Std(func(http.Handler) http.Handler {
					return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("route") })
				})))
			case "missing":
				r.Fallback()
			case "wrong method":
				r.Post("/", respond(h.OK(item{})))
				r.Fallback()
			case "endpoint":
				r.Get("/", failing(errors.New("failed")))
			case "handle":
				r.Handle("GET", "/", func(http.ResponseWriter, *http.Request) error { panic("handle") })
			}
			w := send(t, r, call{method: "GET", target: "/"})
			if !w.Aborted || w.Body.String() != "prefix" || len(log.All()) != 1 || !errors.Is(log.Last(t).Err, h.ErrEncodeAfterCommit) {
				t.Fatalf("abort=%v body=%q failures=%v", w.Aborted, w.Body, log.All())
			}
		})
	}
}

func TestConnectRedirectLog(t *testing.T) {
	var buf bytes.Buffer
	r := newRouter(t, h.Config{})
	r.Use(accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Pattern()))
	r.Handle("CONNECT", "/users/{id}/", h.Raw(http.NotFound))
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/users/private", http.NoBody)
	req.Method = http.MethodConnect
	rec := httptest.NewRecorder()
	handlerOf(t, r).ServeHTTP(rec, req)
	if rec.Code != http.StatusTemporaryRedirect || strings.Contains(buf.String(), "private") {
		t.Fatalf("status %d log %q", rec.Code, buf.String())
	}
}

type footerFailure struct {
	*httptest.ResponseRecorder
	fail bool
}

func (w *footerFailure) Write(p []byte) (int, error) {
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func TestGzipCloseReportsFailure(t *testing.T) {
	var log htest.Errors
	r := newRouter(t, h.Config{OnError: log.OnError})
	rec := &footerFailure{ResponseRecorder: httptest.NewRecorder()}
	r.Use(accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(io.Discard, nil))).Status()), mw.Gzip)
	r.Handle("GET", "/", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "text/plain")
		_, err := io.WriteString(w, "text")
		rec.fail = true
		return err
	})
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip")
	defer func() {
		if v := recover(); v != any(http.ErrAbortHandler) || len(log.All()) != 1 || !errors.Is(log.Last(t).Err, io.ErrClosedPipe) || !errors.Is(log.Last(t).Err, h.ErrEncodeAfterCommit) || log.Last(t).Hidden() {
			t.Fatalf("panic %v failures %v", v, log.All())
		}
	}()
	handlerOf(t, r).ServeHTTP(rec, req)
}

func TestGzipCloseFailureSurvivesRecoveryMiddleware(t *testing.T) {
	for _, repanic := range []bool{false, true} {
		testGzipCloseFailureBehindRecovery(t, repanic)
	}
}

func testGzipCloseFailureBehindRecovery(t *testing.T, repanic bool) {
	t.Helper()
	var log htest.Errors
	var recovered any
	r := newRouter(t, h.Config{OnError: log.OnError})
	rec := &footerFailure{ResponseRecorder: httptest.NewRecorder()}
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer func() {
				recovered = recover()
				if repanic {
					panic("cleanup")
				}
			}()
			next.ServeHTTP(w, req)
		})
	}), mw.Gzip)
	r.Handle("GET", "/", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "text/plain")
		_, err := io.WriteString(w, "text")
		rec.fail = true
		return err
	})
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip")
	defer func() {
		if v := recover(); v != any(http.ErrAbortHandler) || recovered != any(http.ErrAbortHandler) {
			t.Fatalf("server saw %v, middleware saw %v, want http.ErrAbortHandler", v, recovered)
		}
		failures := log.All()
		want := 1
		if repanic {
			want = 2
		}
		if len(failures) != want || !errors.Is(failures[0].Err, io.ErrClosedPipe) || errors.Is(failures[want-1].Err, h.ErrPanic) != repanic {
			t.Fatalf("repanic %v, failures %v", repanic, log.All())
		}
	}()
	handlerOf(t, r).ServeHTTP(rec, req)
}

func accessLog(tb testing.TB, b mw.LogBuilder) h.Middleware {
	tb.Helper()
	log, err := b.Build()
	if err != nil {
		tb.Fatal(err)
	}
	return h.Std(log)
}
