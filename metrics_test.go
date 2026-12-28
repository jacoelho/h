package h_test

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/htest"
	"github.com/jacoelho/h/mw"
)

func TestOnRequestRoute(t *testing.T) {
	var events []h.RequestStats
	r := newRouter(t, h.Config{BasePath: "/shop", TrustedOrigins: []string{"https://example.org"}, OnRequest: func(s h.RequestStats) { events = append(events, s) }})
	r.Handle("GET", "/items/{id}", h.Raw(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("HEAD", "/items/one", h.Raw(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("GET", "/files/{path...}", h.Raw(http.NotFound))
	r.Group("/other").Fallback()
	mux := http.NewServeMux()
	mux.Handle(r.Mount(), handlerOf(t, r))
	for _, tc := range []struct {
		method, path string
		status       int
		route        h.Route
	}{
		{"GET", "/items/1", 200, h.Route{Method: "GET", Pattern: "/shop/items/{id}"}},
		{"HEAD", "/items/2", 200, h.Route{Method: "GET", Pattern: "/shop/items/{id}"}},
		{"HEAD", "/items/one", 200, h.Route{Method: "HEAD", Pattern: "/shop/items/one"}},
		{"GET", "/missing", 404, h.Route{}},
		{"GET", "/other/missing", 404, h.Route{}},
		{"GET", "/files", http.StatusTemporaryRedirect, h.Route{}},
		{"POST", "/items/1", 405, h.Route{}},
		{"OPTIONS", "/items/1", 204, h.Route{}},
	} {
		events = nil
		req := httptest.NewRequestWithContext(t.Context(), tc.method, "/shop"+tc.path, http.NoBody)
		if tc.method == "OPTIONS" {
			req.Header.Set("Origin", "https://example.org")
			req.Header.Set("Access-Control-Request-Method", "GET")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if len(events) != 1 || events[0].Route != tc.route || events[0].Status != tc.status || events[0].Abnormal || events[0].Hijacked || events[0].Bytes != int64(w.Body.Len()) {
			t.Errorf("%s %s: %+v, want %d %+v", tc.method, tc.path, events, tc.status, tc.route)
		}
	}
}

func TestOnRequestInitialMatch(t *testing.T) {
	var got h.RequestStats
	r := newRouter(t, h.Config{OnRequest: func(s h.RequestStats) { got = s }})
	r.Use(func(next http.Handler) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, req *http.Request) error {
			if req.URL.Path == "/stop" {
				w.WriteHeader(http.StatusForbidden)
				return nil
			}
			req.URL.Path = "/other"
			next.ServeHTTP(w, req)
			return nil
		}
	})
	r.Handle("GET", "/{action}", h.Raw(http.NotFound))
	r.Handle("GET", "/other", h.Raw(func(http.ResponseWriter, *http.Request) { panic("recovered") }))
	for path, status := range map[string]int{"/stop": 403, "/rewrite": 500} {
		send(t, r, call{method: "GET", target: path}).Expect(t, status)
		if got.Route.Pattern != "/{action}" || got.Status != status || got.Abnormal {
			t.Errorf("%s: %+v", path, got)
		}
	}
}

func TestOnRequestGzip(t *testing.T) {
	var got h.RequestStats
	r := newRouter(t, h.Config{OnRequest: func(s h.RequestStats) { got = s }})
	r.Use(mw.Gzip)
	r.Handle("GET", "/", func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "text/plain")
		_, err := io.WriteString(w, strings.Repeat("text", 1024))
		return err
	})
	resp := send(t, r, call{method: "GET", target: "/"}).Expect(t, 200)
	if got.Bytes != 4096 || resp.Body.Len() != 4096 {
		t.Fatal(got)
	}
	resp = send(t, r, call{method: "GET", target: "/", header: http.Header{"Accept-Encoding": {"gzip"}}}).Expect(t, 200)
	if got.Bytes != int64(resp.Body.Len()) || got.Bytes >= 4096 || got.Bytes == 0 || got.Duration <= 0 {
		t.Fatal(got)
	}
}

type committedFlush struct{ *httptest.ResponseRecorder }

func (w committedFlush) FlushError() error {
	w.Flush()
	return io.ErrClosedPipe
}

func TestFlushFailureAccounting(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		abort     bool
		logStatus string
	}{
		{"unknown", 0, false, "status=0"},
		{"explicit", 202, false, "status=202"},
		{"abort", 0, true, "status=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got h.RequestStats
			var buf bytes.Buffer
			r := newRouter(t, h.Config{OnRequest: func(s h.RequestStats) { got = s }})
			r.Use(accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Status()), mw.Gzip)
			r.Handle("GET", "/", func(w http.ResponseWriter, _ *http.Request) error {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				err := http.NewResponseController(w).Flush()
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatal(err)
				}
				if tc.abort {
					return err
				}
				return nil
			})
			w := committedFlush{httptest.NewRecorder()}
			handler := handlerOf(t, r)
			defer func() {
				v := recover()
				if (tc.abort && v != any(http.ErrAbortHandler)) || (!tc.abort && v != nil) || got.Abnormal != tc.abort || got.Status != tc.status || w.Body.Len() != 0 || !strings.Contains(buf.String(), tc.logStatus) {
					t.Fatalf("panic=%v stats=%+v body=%q log=%s", v, got, w.Body, buf.String())
				}
			}()
			handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/", http.NoBody))
		})
	}
}

func TestOnRequestAbortAndHijack(t *testing.T) {
	var got h.RequestStats
	r := newRouter(t, h.Config{OnRequest: func(s h.RequestStats) { got = s }})
	r.Handle("GET", "/abort", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("partial"))
		return errors.New("after commit")
	})
	r.Handle("GET", "/socket", func(w http.ResponseWriter, _ *http.Request) error {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return err
		}
		return conn.Close()
	})
	if resp := htest.New(t, r).Do("GET", "/abort", nil); !resp.Aborted || !got.Abnormal || got.Status != 201 || got.Bytes != 7 {
		t.Fatal(got)
	}
	a, b := net.Pipe()
	defer b.Close()
	handlerOf(t, r).ServeHTTP(&hijackRecorder{httptest.NewRecorder(), a}, httptest.NewRequestWithContext(t.Context(), "GET", "/socket", http.NoBody))
	if !got.Hijacked || got.Abnormal || got.Status != 0 {
		t.Fatal(got)
	}
}

func TestOnRequestInformationalResponse(t *testing.T) {
	events := make(chan h.RequestStats, 1)
	r := newRouter(t, h.Config{OnRequest: func(s h.RequestStats) { events <- s }})
	r.Handle("GET", "/hints", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusAccepted)
		_, err := io.WriteString(w, "ok")
		return err
	})
	s := httptest.NewServer(handlerOf(t, r))
	t.Cleanup(s.Close)
	resp, body, err := get(t, s.URL+"/hints", nil)
	s.Close()
	if err != nil || resp.StatusCode != http.StatusAccepted || string(body) != "ok" {
		t.Fatalf("response %+v, %q, %v", resp, body, err)
	}
	select {
	case got := <-events:
		if got.Status != resp.StatusCode || got.Bytes != 2 || got.Abnormal {
			t.Fatal(got)
		}
	default:
		t.Fatal("missing request stats")
	}
}
