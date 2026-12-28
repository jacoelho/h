package mw_test

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jacoelho/h/mw"
)

func gzipRequest(t *testing.T) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip")
	return req
}

func readGzip(t *testing.T, body []byte) (string, error) {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	return string(data), err
}

func compress(t *testing.T, next http.Handler) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := mw.Gzip(next)(w, req); err != nil {
			t.Error(err)
		}
	})
}

func TestGzipNegotiation(t *testing.T) {
	handler := compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "5")
		w.Header().Set("Vary", "Origin")
		w.Header().Set("ETag", `W/"v1"`)
		_, _ = w.Write([]byte("hello"))
	}))
	for _, tc := range []struct {
		values []string
		want   bool
	}{
		{nil, false},
		{[]string{""}, false},
		{[]string{"br"}, false},
		{[]string{"gzip"}, true},
		{[]string{"x-gzip"}, true},
		{[]string{"gzip;q=0.001"}, true},
		{[]string{"gzip;q=0.2, identity;q=0, *"}, true},
		{[]string{"br", "GZip; Q=0.5"}, true},
		{[]string{"identity;q=1, gzip;q=0.2"}, false},
		{[]string{"identity;q=0.1, gzip;q=0.2"}, true},
		{[]string{"gzip;q=1.001"}, false},
		{[]string{"gzip;q=0.000, *"}, false},
		{[]string{"*;q=0, gzip"}, true},
		{[]string{"*"}, true},
		{[]string{"gzip;q=0.2, *;q=0.5"}, false},
		{[]string{"gzip;q=0.2, *;q=0.5, identity;q=0.1"}, true},
		{[]string{"*;q=0"}, false},
	} {
		t.Run(strings.Join(tc.values, ","), func(t *testing.T) {
			req := gzipRequest(t)
			req.Header["Accept-Encoding"] = tc.values
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			resp := w.Result()
			defer resp.Body.Close()
			h := resp.Header
			if strings.Join(h.Values("Vary"), ",") != "Origin,Accept-Encoding" || h.Get("ETag") != `W/"v1"` || !strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
				t.Fatalf("headers %v", h)
			}
			if !tc.want {
				if h.Get("Content-Encoding") != "" || h.Get("Content-Length") != "5" || w.Body.String() != "hello" {
					t.Fatalf("identity %v, %q", h, w.Body)
				}
				return
			}
			if h.Get("Content-Encoding") != "gzip" || h.Get("Content-Length") != "" {
				t.Fatalf("gzip headers %v", h)
			}
			if got, err := readGzip(t, w.Body.Bytes()); err != nil || got != "hello" {
				t.Fatalf("decompressed %q, %v", got, err)
			}
		})
	}
}

func TestGzipPassThrough(t *testing.T) {
	for _, tc := range []struct {
		method, reqField, reqValue string
		status                     int
		field, value               string
	}{
		{method: http.MethodConnect},
		{reqField: "Range", reqValue: "bytes=0-3"},
		{reqField: "Cache-Control", reqValue: "max-age=0, no-transform"},
		{reqField: "Upgrade", reqValue: "websocket"},
		{status: http.StatusSwitchingProtocols},
		{status: http.StatusNoContent},
		{status: http.StatusResetContent},
		{status: http.StatusPartialContent},
		{status: http.StatusNotModified},
		{field: "ETag", value: `"v1"`},
		{field: "Content-Encoding", value: "br"},
		{field: "Content-Range", value: "bytes 0-3/10"},
		{field: "Cache-Control", value: "private, No-Transform"},
		{field: "Content-Type", value: "image/png"},
		{field: "Content-Type", value: "text/*"},
		{field: "Upgrade", value: "websocket"},
		{status: http.StatusOK, field: "Content-Length", value: "0"},
	} {
		req := gzipRequest(t)
		if tc.method != "" {
			req.Method = tc.method
		}
		if tc.reqField != "" {
			req.Header.Set(tc.reqField, tc.reqValue)
		}
		w := httptest.NewRecorder()
		compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			if tc.field != "" {
				w.Header().Set(tc.field, tc.value)
			}
			if tc.status != 0 {
				w.WriteHeader(tc.status)
			} else {
				_, _ = w.Write([]byte("data"))
			}
		})).ServeHTTP(w, req)
		if got := w.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Errorf("%+v Vary %q", tc, got)
		}
		if w.Header().Get("Content-Encoding") == "gzip" || tc.status != 0 && (w.Code != tc.status || w.Body.Len() != 0) || tc.status == 0 && w.Body.String() != "data" {
			t.Errorf("%+v got %d %v, %q", tc, w.Code, w.Header(), w.Body)
		}
	}
}

func TestGzipRemovesOriginalMetadata(t *testing.T) {
	fields := []string{"Accept-Ranges", "Content-MD5", "Content-Digest", "Repr-Digest", "Digest"}
	rec := httptest.NewRecorder()
	compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		for _, field := range fields {
			w.Header().Set(field, "original")
		}
		_, _ = io.WriteString(w, "body")
	})).ServeHTTP(rec, gzipRequest(t))
	resp := rec.Result()
	defer resp.Body.Close()
	for _, field := range fields {
		if resp.Header.Get(field) != "" {
			t.Errorf("compressed response retained %s", field)
		}
	}
}

func TestGzipWithoutWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
	})).ServeHTTP(rec, gzipRequest(t))
	rec.WriteHeader(http.StatusBadGateway)
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Vary") != "Accept-Encoding" || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("response %d %v", rec.Code, rec.Header())
	}
}

func TestGzipKeepsIdentityAfterFinalStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "body")
	})).ServeHTTP(rec, gzipRequest(t))
	if rec.Body.String() != "body" {
		t.Fatalf("body %q", rec.Body)
	}
}

func TestGzipEarlyFlushSelectsIdentity(t *testing.T) {
	rec := httptest.NewRecorder()
	compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("missing http.Flusher")
		}
		flusher.Flush()
		if !rec.Flushed || rec.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatalf("flushed %t, headers %v", rec.Flushed, rec.Header())
		}
		_, _ = io.WriteString(w, "body")
	})).ServeHTTP(rec, gzipRequest(t))
	if rec.Body.String() != "body" || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("response %v, %q", rec.Header(), rec.Body)
	}
}

func TestGzipFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	log := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(io.Discard, nil))).Status())
	compress(t, log(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set("Vary", "Origin, accept-encoding")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "[")
		if err := http.NewResponseController(w).Flush(); err != nil || !rec.Flushed {
			t.Fatalf("flush %v, flushed %t", err, rec.Flushed)
		}
		if got, err := readGzip(t, rec.Body.Bytes()); got != "[" || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("partial body %q, %v", got, err)
		}
		_, _ = io.WriteString(w, "]")
	}))).ServeHTTP(rec, gzipRequest(t))
	if rec.Code != http.StatusBadRequest || len(rec.Header().Values("Vary")) != 1 {
		t.Fatalf("response %d %v", rec.Code, rec.Header())
	}
	if got, err := readGzip(t, rec.Body.Bytes()); got != "[]" || err != nil {
		t.Fatalf("complete body %q, %v", got, err)
	}
}

func TestGzipAbort(t *testing.T) {
	for _, cause := range []any{http.ErrAbortHandler, "failed"} {
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if got := recover(); got != cause {
					t.Fatalf("panic %v, want %v", got, cause)
				}
			}()
			compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, "incomplete")
				panic(cause)
			})).ServeHTTP(rec, gzipRequest(t))
		}()
		if _, err := readGzip(t, rec.Body.Bytes()); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("aborted stream read error %v", err)
		}
	}
}

type failingGzipWriter struct {
	*httptest.ResponseRecorder
	fail bool
}

func (w *failingGzipWriter) Write(b []byte) (int, error) {
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(b)
}

func TestGzipFlushFailure(t *testing.T) {
	rec := &failingGzipWriter{ResponseRecorder: httptest.NewRecorder()}
	err := mw.Gzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "body")
		rec.fail = true
		if err := http.NewResponseController(w).Flush(); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("flush error %v", err)
		}
	}))(rec, gzipRequest(t))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("finish error %v", err)
	}
}

func TestGzipCloseFailure(t *testing.T) {
	rec := &failingGzipWriter{ResponseRecorder: httptest.NewRecorder()}
	err := mw.Gzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "body")
		rec.fail = true
	}))(rec, gzipRequest(t))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("error %v, want the failed close", err)
	}
}

func TestGzipIgnoresOverflowingContentLength(t *testing.T) {
	rec := httptest.NewRecorder()
	compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "9223372036854775808")
		_, _ = io.WriteString(w, "body")
	})).ServeHTTP(rec, gzipRequest(t))
	if got, err := readGzip(t, rec.Body.Bytes()); err != nil || got != "body" {
		t.Fatalf("decompressed %q, %v", got, err)
	}
}

func TestGzipChecksDeclaredLength(t *testing.T) {
	for _, tc := range []struct {
		name, length, want string
		writes             []string
		rejected           bool
		cause              error
	}{
		{"short", "10", "half", []string{"half"}, false, io.ErrUnexpectedEOF},
		{"long", "1", "", []string{"ab"}, true, http.ErrContentLength},
		{"long after a full body", "10", "0123456789", []string{"0123456789", "extra"}, true, http.ErrContentLength},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			var writeErr error
			err := mw.Gzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Content-Length", tc.length)
				for _, s := range tc.writes {
					var n int
					n, writeErr = io.WriteString(w, s)
					if writeErr != nil && n != 0 {
						t.Errorf("rejected write accepted %d bytes", n)
					}
				}
			}))(rec, gzipRequest(t))
			if !errors.Is(err, tc.cause) {
				t.Fatalf("error %v, want %v", err, tc.cause)
			}
			if got := errors.Is(writeErr, http.ErrContentLength); got != tc.rejected {
				t.Fatalf("write error %v", writeErr)
			}
			if got, err := readGzip(t, rec.Body.Bytes()); got != tc.want || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("client read %q, %v, want an incomplete stream", got, err)
			}
		})
	}
}

func TestGzipHeadMatchesGet(t *testing.T) {
	handler := compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, strings.Repeat("a", 1000))
	}))
	server := httptest.NewServer(handler)
	defer server.Close()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		header, length := exchange(t, server, method)
		if header.Get("Content-Encoding") != "gzip" || header.Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s headers %v", method, header)
		}
		if method == http.MethodHead && length != -1 {
			t.Errorf("HEAD length %d", length)
		}
	}
}

func TestGzipAllowsFullDuplex(t *testing.T) {
	server := httptest.NewServer(compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Error(err)
		}
	})))
	defer server.Close()
	exchange(t, server, http.MethodGet)
}

func TestGzipLeavesHijackedHeadersAlone(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	rec := httptest.NewRecorder()
	compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Fatal(err)
		}
	})).ServeHTTP(hijackWriter{rec, a}, gzipRequest(t))
	if len(rec.Header()) != 0 {
		t.Fatalf("headers after hijack %v", rec.Header())
	}
}

func TestGzipRefusesHijackOnceCompressing(t *testing.T) {
	for _, compressing := range []bool{false, true} {
		hijacked := make(chan bool, 1)
		server := httptest.NewServer(compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if compressing {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
			}
			conn, _, err := http.NewResponseController(w).Hijack()
			hijacked <- err == nil
			if err == nil {
				_, _ = io.WriteString(conn, "HTTP/1.1 204 No Content\r\n\r\n")
				_ = conn.Close()
			}
		})))
		exchange(t, server, http.MethodGet)
		if got := <-hijacked; got == compressing {
			t.Errorf("compressing %v, hijacked %v", compressing, got)
		}
		server.Close()
	}
}

func TestGzipLeavesAnUndeclaredContentTypeToNetHTTP(t *testing.T) {
	server := httptest.NewServer(compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for _, s := range []string{"<", "html", "><p>hello</p></html>"} {
			_, _ = io.WriteString(w, s)
		}
	})))
	defer server.Close()
	header, _ := exchange(t, server, http.MethodGet)
	if header.Get("Content-Type") != "text/html; charset=utf-8" || header.Get("Content-Encoding") != "" {
		t.Errorf("headers %v", header)
	}
}

func TestGzipHeadWithoutAWriteSendsGzipHeaders(t *testing.T) {
	server := httptest.NewServer(compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "1000")
	})))
	defer server.Close()
	header, length := exchange(t, server, http.MethodHead)
	if header.Get("Content-Encoding") != "gzip" || header.Get("Vary") != "Accept-Encoding" || length != -1 {
		t.Errorf("headers %v, length %d", header, length)
	}
}

func exchange(t *testing.T, server *httptest.Server, method string) (header http.Header, length int64) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Header, resp.ContentLength
}

func TestGzipMediaTypes(t *testing.T) {
	for _, typ := range []string{"application/json", "application/x-ndjson", "application/xml", "application/javascript", "image/svg+xml"} {
		rec := httptest.NewRecorder()
		compress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", typ)
			_, _ = io.WriteString(w, "{}\n")
		})).ServeHTTP(rec, gzipRequest(t))
		if got, err := readGzip(t, rec.Body.Bytes()); got != "{}\n" || err != nil {
			t.Errorf("%s decompressed %q, %v", typ, got, err)
		}
	}
}
