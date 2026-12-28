package h_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/mw"
)

type failedUpload struct{ io.Reader }

func (failedUpload) Close() error { return io.ErrClosedPipe }

func TestRequestBodyReportsReadAndCloseFailures(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Handle("POST", "/", func(_ http.ResponseWriter, req *http.Request) error {
		n, err := req.Body.Read(make([]byte, 1))
		if n != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("read = %d, %v", n, err)
		}
		if closeErr := req.Body.Close(); !errors.Is(closeErr, io.ErrClosedPipe) {
			t.Errorf("close = %v", closeErr)
		}
		return err
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", failedUpload{iotest.ErrReader(io.ErrUnexpectedEOF)})
	w := httptest.NewRecorder()
	handlerOf(t, r).ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d", w.Code)
	}
}

func TestStalledBodyTimesOut(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(mw.Timeout(100 * time.Millisecond)))
	r.Post("/items", echo(nil))
	s := serve(t, r)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "POST /items HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"name\":")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	status, err := readStatusLine(conn)
	if err != nil {
		t.Fatalf("no response within 3s: %v", err)
	}
	if status != "HTTP/1.1 408 Request Timeout" {
		t.Fatalf("status line %q", status)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("408 took %v", elapsed)
	}
}

func readStatusLine(conn net.Conn) (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		if _, err := conn.Read(buf); err != nil {
			return b.String(), err
		}
		if buf[0] == '\n' {
			return strings.TrimSuffix(b.String(), "\r"), nil
		}
		b.WriteByte(buf[0])
	}
}

// deadlineOnly reports a deadline without ever expiring itself, so the test
// observes only cancellations caused by the connection.
type deadlineOnly struct {
	context.Context
	at time.Time
}

func withReportedDeadline(parent context.Context, at time.Time) context.Context {
	return deadlineOnly{parent, at}
}

func (d deadlineOnly) Deadline() (time.Time, bool) { return d.at, true }

func TestFullyReadBodyKeepsContextPastDeadline(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := withReportedDeadline(req.Context(), time.Now().Add(100*time.Millisecond))
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	}))
	r.Post("/items", func(ctx context.Context, req h.Request[item]) (h.Response[item], error) {
		time.Sleep(300 * time.Millisecond)
		if err := ctx.Err(); err != nil {
			return h.Response[item]{}, fmt.Errorf("request context ended after the body was read: %w", err)
		}
		return h.OK(req.Body()), nil
	})
	s := serve(t, r)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+"/items", strings.NewReader(`{"name":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
}

func TestParallelRequestsKeepTheirBodies(t *testing.T) {
	r := newRouter(t, h.Config{SpillAt: 64})
	r.Post("/items", echo(nil))
	handler := handlerOf(t, r)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 64 {
		wg.Go(func() {
			name := fmt.Sprintf("item-%d-%s", i, strings.Repeat("x", i*7))
			w := send(t, handler, call{method: "POST", target: "/items", body: `{"name":"` + name + `"}`, header: jsonHeader()})
			if want := `{"name":"` + name + `"}`; strings.TrimSpace(w.Body.String()) != want {
				errs <- fmt.Errorf("request %d got %q", i, w.Body)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestEmptyBodyPastDeadlineLeavesConnectionUsable(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(mw.Timeout(100 * time.Millisecond)))
	r.Post("/upload", func(ctx context.Context, req h.Request[h.RawBody]) (h.Response[h.Empty], error) {
		if _, err := io.Copy(io.Discard, req.Body().Reader()); err != nil {
			return h.Response[h.Empty]{}, err
		}
		if req.HTTP().URL.Query().Has("slow") {
			time.Sleep(300 * time.Millisecond)
		}
		return h.Response[h.Empty]{}, ctx.Err()
	}, h.Consumes("application/octet-stream"))
	s := serve(t, r)
	client := s.Client()
	post := func(target string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+target, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	post("/upload?slow")
	if got := post("/upload"); got != http.StatusNoContent {
		t.Fatalf("next request on the connection answered %d, want 204", got)
	}
}

func TestReplacedBodyPastDeadlineLeavesConnectionUsable(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			b, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(b))
			next.ServeHTTP(w, req)
		})
	}), h.Std(mw.Timeout(100*time.Millisecond)))
	r.Post("/upload", func(ctx context.Context, req h.Request[h.RawBody]) (h.Response[h.Empty], error) {
		if _, err := io.Copy(io.Discard, req.Body().Reader()); err != nil {
			return h.Response[h.Empty]{}, err
		}
		if req.HTTP().URL.Query().Has("slow") {
			time.Sleep(300 * time.Millisecond)
		}
		return h.Response[h.Empty]{}, ctx.Err()
	}, h.Consumes("application/octet-stream"))
	s := serve(t, r)
	post := func(target string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+target, strings.NewReader("xyz"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := s.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	post("/upload?slow")
	if got := post("/upload"); got != http.StatusNoContent {
		t.Fatalf("next request on the connection answered %d, want 204", got)
	}
}

func TestUnreadStalledBodyIsBoundedByReadTimeout(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Post("/ping", func(context.Context, h.Request[h.Empty]) (h.Response[h.Empty], error) {
		return h.NoContent[h.Empty](), nil
	})
	s := httptest.NewUnstartedServer(handlerOf(t, r))
	s.Config.ReadTimeout = 300 * time.Millisecond
	s.Start()
	t.Cleanup(s.Close)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "POST /ping HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\npartial")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	status, err := readStatusLine(conn)
	if err != nil || status != "HTTP/1.1 204 No Content" {
		t.Fatalf("status line %q, %v", status, err)
	}
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatalf("connection not closed by the server: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("connection held %v past a 300ms ReadTimeout", elapsed)
	}
}

func TestPanickingOnErrorReachesServerErrorLog(t *testing.T) {
	r := newRouter(t, h.Config{OnError: func(h.Failure) { panic("observer broke") }})
	r.Get("/x", failing(errors.New("boom")))
	var logged syncBuffer
	s := httptest.NewUnstartedServer(handlerOf(t, r))
	s.Config.ErrorLog = log.New(&logged, "", 0)
	s.Start()
	t.Cleanup(s.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/x", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("got status %d, want the connection closed", resp.StatusCode)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logged.String(), "observer broke") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(logged.String(), "observer broke") {
		t.Fatalf("server log %q", logged.String())
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMaxBodyBoundsEmptyInputRoutes(t *testing.T) {
	var readErr error
	r := newRouter(t, h.Config{MaxBody: 4})
	r.Post("/raw", func(_ context.Context, req h.Request[h.Empty]) (h.Response[h.Empty], error) {
		_, readErr = io.ReadAll(req.HTTP().Body)
		return h.Response[h.Empty]{}, readErr
	})
	send(t, r, call{method: "POST", target: "/raw", body: "far too long"}).Expect(t, http.StatusRequestEntityTooLarge)
	if _, ok := errors.AsType[*h.RequestError](readErr); !ok {
		t.Fatalf("read error %v, want *h.RequestError", readErr)
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	set []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.set = append(d.set, t)
	return nil
}

func TestBodyReadDeadlineFollowsTheContextWhileABodyIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		ahead := now.Add(time.Nanosecond)
		for _, c := range []struct {
			name     string
			body     string
			deadline time.Time
			want     []time.Time
		}{
			{"body and a deadline ahead", `{"name":"a"}`, ahead, []time.Time{ahead, {}}},
			{"no body", "", ahead, nil},
			{"deadline now", `{"name":"a"}`, now, nil},
			{"a deadline already passed", `{"name":"a"}`, now.Add(-time.Minute), nil},
			{"no deadline", `{"name":"a"}`, time.Time{}, nil},
		} {
			r := newRouter(t, h.Config{})
			r.Post("/items", echo(nil))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/items", strings.NewReader(c.body))
			req.Header.Set("Content-Type", "application/json")
			if !c.deadline.IsZero() {
				req = req.WithContext(withReportedDeadline(req.Context(), c.deadline))
			}
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			handlerOf(t, r).ServeHTTP(w, req)
			if !slices.EqualFunc(w.set, c.want, time.Time.Equal) {
				t.Errorf("%s: read deadlines set %v, want %v", c.name, w.set, c.want)
			}
		}
	})
}

func TestEvenTheShortestServerReadTimeoutIsPreserved(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Post("/items", echo(nil))
	ctx := context.WithValue(t.Context(), http.ServerContextKey, &http.Server{ReadTimeout: time.Nanosecond})
	req := httptest.NewRequestWithContext(withReportedDeadline(ctx, time.Now().Add(time.Minute)), http.MethodPost, "/items", strings.NewReader(`{"name":"a"}`))
	req.Header.Set("Content-Type", "application/json")
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	handlerOf(t, r).ServeHTTP(w, req)
	if w.Code != http.StatusOK || len(w.set) != 0 {
		t.Fatalf("status %d, read deadlines %v", w.Code, w.set)
	}
}

func TestBodyLimitDoesNotTrustContentLength(t *testing.T) {
	r := newRouter(t, h.Config{MaxBody: 3})
	r.Post("/typed", func(_ context.Context, req h.Request[h.Empty]) (h.Response[h.Empty], error) {
		_, err := io.Copy(io.Discard, req.HTTP().Body)
		return h.NoContent[h.Empty](), err
	})
	r.Handle("POST", "/handle", func(w http.ResponseWriter, req *http.Request) error {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	handler := handlerOf(t, r)
	for _, path := range []string{"/typed", "/handle"} {
		for _, tc := range []struct {
			body string
			want int
		}{{"", 204}, {"abc", 204}, {"abcd", 413}} {
			req := httptest.NewRequestWithContext(t.Context(), "POST", path, http.NoBody)
			if tc.body != "" {
				req.Body = io.NopCloser(strings.NewReader(tc.body))
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s body %q got %d want %d", path, tc.body, rec.Code, tc.want)
			}
		}
	}
}

func TestAbsentBodyStillUsesInputContract(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Post("/json", echo(nil))
	r.Post("/raw", h.Func(func(_ context.Context, body h.RawBody) (h.Empty, error) {
		data, err := io.ReadAll(body.Reader())
		if len(data) != 0 {
			t.Fatalf("raw body %q", data)
		}
		return h.Empty{}, err
	}), h.Consumes("application/octet-stream"))
	r.Post("/form", h.Func(func(_ context.Context, form h.Form) (h.Empty, error) {
		return h.Empty{}, form.Parse(func(p *h.FormParams) {
			if got := p.ValueOr("q", "absent", h.String); got != "absent" {
				t.Errorf("form value %q", got)
			}
		})
	}))
	for _, tc := range []struct {
		path, media string
		want        int
	}{
		{"/json", "application/json", 400}, {"/raw", "application/octet-stream", 204},
		{"/raw", "application/json", 415}, {"/form", "application/x-www-form-urlencoded", 204},
	} {
		send(t, r, call{method: "POST", target: tc.path, header: http.Header{"Content-Type": {tc.media}}}).Expect(t, tc.want)
	}
}

func TestOuterMiddlewareCanFinishReadingBody(t *testing.T) {
	r := newRouter(t, h.Config{})
	r.Use(h.Std(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req)
			data, err := io.ReadAll(req.Body)
			if err != nil || string(data) != "abc" {
				t.Fatalf("body %q, %v", data, err)
			}
		})
	}))
	r.Post("/", h.Func(func(context.Context, h.Empty) (h.Empty, error) { return h.Empty{}, nil }), h.Use(passThrough))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	req := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader("abc"))
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	handlerOf(t, r).ServeHTTP(w, req)
	if !slices.EqualFunc(w.set, []time.Time{deadline, {}}, time.Time.Equal) {
		t.Fatalf("read deadlines %v, want %v then cleared", w.set, deadline)
	}
}

func TestOversizedBodyClosesConnection(t *testing.T) {
	for _, wrap := range []h.Middleware{passThrough, accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(io.Discard, nil))).Status())} {
		r := newRouter(t, h.Config{MaxBody: 4})
		r.Use(wrap)
		r.Post("/endpoint", echo(nil))
		r.Handle("POST", "/handle", func(_ http.ResponseWriter, req *http.Request) error {
			_, err := io.ReadAll(req.Body)
			return err
		})
		s := serve(t, r)
		for _, path := range []string{"/endpoint", "/handle"} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+path, strings.NewReader(`{"name":"too long"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge || !resp.Close {
				t.Errorf("%s: status %d, connection closed %v", path, resp.StatusCode, resp.Close)
			}
		}
	}
}
