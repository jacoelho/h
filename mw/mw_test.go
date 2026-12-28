package mw_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jacoelho/h/mw"
)

func TestRequestID(t *testing.T) {
	var seen string
	handler := mw.RequestID("X-Request-Id")(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		seen, _ = mw.RequestIDFrom(req.Context())
	}))
	cases := []struct {
		name, in string
		kept     bool
	}{
		{"kept from the request", "abc-123", true},
		{"made when absent", "", false},
		{"kept at 128 bytes", strings.Repeat("x", 128), true},
		{"made when too long", strings.Repeat("x", 129), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			if c.in != "" {
				req.Header.Set("X-Request-Id", c.in)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			echoed := w.Header().Get("X-Request-Id")
			if echoed == "" || echoed != seen {
				t.Fatalf("echoed %q, context %q", echoed, seen)
			}
			if (seen == c.in) != c.kept {
				t.Fatalf("id %q from input %q", seen, c.in)
			}
		})
	}
}

func TestAccessLog(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("hello"))
	})
	handler := mw.RequestID("X-Request-Id")(accessLog(t, mw.AccessLog(log).Level(slog.LevelDebug).Method().Pattern().Path().Status().Bytes().RequestID())(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, req.Pattern = mux.Handler(req)
		mux.ServeHTTP(w, req)
	})))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/items/7", http.NoBody)
	req.Header.Set("X-Request-Id", "r1")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("client got status %d through AccessLog, want 418", w.Code)
	}
	line := buf.String()
	for _, want := range []string{"level=DEBUG", "method=GET", `pattern="GET /items/{id}"`, "path=/items/7", "status=418", "bytes=5", "request_id=r1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line %q lacks %s", line, want)
		}
	}
}

func TestAccessLogWriterSupportsResponseController(t *testing.T) {
	var flushErr error
	handler := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))).Status())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flushErr = http.NewResponseController(w).Flush()
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if flushErr != nil {
		t.Fatalf("Flush through the access log writer: %v", flushErr)
	}
}

func TestTimeoutSetsDeadline(t *testing.T) {
	var left time.Duration
	handler := mw.Timeout(time.Minute)(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		d, ok := req.Context().Deadline()
		if ok {
			left = time.Until(d)
		}
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if left <= 50*time.Second || left > time.Minute {
		t.Fatalf("deadline %v away, want about a minute", left)
	}
}

func TestAccessLogWithoutALevelLogsAtInfo(t *testing.T) {
	var buf bytes.Buffer
	handler := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Status())(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if !strings.Contains(buf.String(), "level=INFO") || !strings.Contains(buf.String(), "status=200") {
		t.Fatalf("log %q, want an info line with status 200", buf.String())
	}
}

func TestAccessLogRecordsTheFirstFinalStatus(t *testing.T) {
	for name, c := range map[string]struct {
		handler http.HandlerFunc
		want    int
	}{
		"informational first": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusOK)
			w.WriteHeader(http.StatusInternalServerError)
		}, http.StatusOK},
		"body first": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("x"))
			w.WriteHeader(http.StatusInternalServerError)
		}, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			handler := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Status())(c.handler)
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
			if want := fmt.Sprintf("status=%d", c.want); !strings.Contains(buf.String(), want) {
				t.Fatalf("log %q, want %s, the final status net/http sends", buf.String(), want)
			}
		})
	}
}

func TestAccessLogDisabled(t *testing.T) {
	var buf bytes.Buffer
	w := httptest.NewRecorder()
	handler := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Level(slog.LevelDebug))(http.HandlerFunc(func(got http.ResponseWriter, _ *http.Request) {
		if got != w {
			t.Error("disabled logger wrapped the response writer")
		}
		got.WriteHeader(http.StatusAccepted)
	}))
	handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if w.Code != http.StatusAccepted || buf.Len() != 0 {
		t.Fatalf("got status %d and log %q, want 202 and no log", w.Code, buf.String())
	}
}

func TestAccessLogAbort(t *testing.T) {
	var buf bytes.Buffer
	handler := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Status().Abnormal())(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer func() {
		if got := recover(); got != any(http.ErrAbortHandler) {
			t.Fatalf("got panic %v, want ErrAbortHandler", got)
		}
		if !strings.Contains(buf.String(), "status=0") || !strings.Contains(buf.String(), "abnormal=true") {
			t.Fatalf("got log %q, want status=0 and abnormal=true", buf.String())
		}
	}()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
}

func TestRecord(t *testing.T) {
	r := mw.Record(httptest.NewRecorder())
	r.WriteHeader(http.StatusEarlyHints)
	if r.Status() != 0 {
		t.Fatalf("status after early hints = %d", r.Status())
	}
	r.WriteHeader(http.StatusSwitchingProtocols)
	if r.Status() != http.StatusSwitchingProtocols {
		t.Fatalf("status after protocol switch = %d", r.Status())
	}
	r = mw.Record(httptest.NewRecorder())
	if err := http.NewResponseController(r).Flush(); err != nil {
		t.Fatal(err)
	}
	r.WriteHeader(http.StatusBadGateway)
	if r.Status() != http.StatusOK {
		t.Fatalf("status after flush = %d", r.Status())
	}
}

type partialWriter struct{ http.ResponseWriter }

func (partialWriter) Write([]byte) (int, error) { return 2, io.ErrShortWrite }

func TestRecordPartialWrite(t *testing.T) {
	r := mw.Record(partialWriter{httptest.NewRecorder()})
	if n, err := r.Write([]byte("hello")); n != 2 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("write returned %d, %v", n, err)
	}
	if r.Status() != http.StatusOK || r.Bytes() != 2 {
		t.Fatalf("got status %d and %d bytes", r.Status(), r.Bytes())
	}
}

type hijackWriter struct {
	http.ResponseWriter
	conn net.Conn
}

func (w hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestRecordHijack(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	r := mw.Record(hijackWriter{httptest.NewRecorder(), a})
	if conn, _, err := http.NewResponseController(r).Hijack(); err != nil || conn != a {
		t.Fatalf("hijack returned %v, %v", conn, err)
	}
	if !r.Hijacked() || r.Status() != 0 {
		t.Fatalf("got hijacked=%v status=%d", r.Hijacked(), r.Status())
	}
}
