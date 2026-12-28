package h_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/mw"
)

func BenchmarkSpillSingleWrite(b *testing.B) {
	data := make([]byte, 8<<20)
	r, _ := h.New(h.Config{SpillAt: 64 << 10})
	r.Get("/", h.Func(func(context.Context, h.Empty) ([]byte, error) { return data, nil }))
	handler := handlerOf(b, r)
	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequestWithContext(b.Context(), http.MethodGet, "/", http.NoBody)
		req.Header.Set("Accept", "text/plain")
		w := discardWriter{header: http.Header{}}
		handler.ServeHTTP(&w, req)
		if w.status != http.StatusOK {
			b.Fatal(w.status)
		}
	}
}

func BenchmarkMiddleware(b *testing.B) {
	for _, tc := range []struct {
		name  string
		chain []h.Middleware
	}{
		{"bare", nil},
		{"pass", []h.Middleware{passThrough}},
		{"disabled-log", []h.Middleware{accessLog(b, mw.AccessLog(slog.New(slog.DiscardHandler)).Level(slog.LevelDebug).Status())}},
	} {
		b.Run(tc.name, func(b *testing.B) { benchmarkChain(b, h.Config{}, tc.chain...) })
	}
}

func benchmarkChain(b *testing.B, cfg h.Config, ms ...h.Middleware) {
	b.Helper()
	r, _ := h.New(cfg)
	r.Use(ms...)
	r.Get("/items/{id}", h.Func(func(context.Context, h.Empty) (h.Empty, error) { return h.Empty{}, nil }))
	handler := handlerOf(b, r)
	template := httptest.NewRequestWithContext(b.Context(), http.MethodGet, "/items/7", http.NoBody)
	req := new(http.Request)
	w := discardWriter{header: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		*req = *template
		clear(w.header)
		w.status = 0
		handler.ServeHTTP(&w, req)
		if w.status != http.StatusNoContent {
			b.Fatal(w.status)
		}
	}
}

func BenchmarkComposed(b *testing.B) {
	limit, err := mw.Limit(32)
	if err != nil {
		b.Fatal(err)
	}
	log := accessLog(b, mw.AccessLog(slog.New(slog.NewJSONHandler(io.Discard, nil))).Status().Bytes().Duration().Abnormal())
	metrics := h.Config{OnRequest: func(s h.RequestStats) {
		if s.Status != http.StatusNoContent {
			b.Fatal(s)
		}
	}}
	b.Run("metrics", func(b *testing.B) { benchmarkChain(b, metrics) })
	b.Run("metrics-logged", func(b *testing.B) { benchmarkChain(b, metrics, log) })
	b.Run("limit", func(b *testing.B) { benchmarkChain(b, h.Config{}, limit) })
	b.Run("logged", func(b *testing.B) { benchmarkChain(b, h.Config{}, log) })
	b.Run("stack", func(b *testing.B) { benchmarkChain(b, h.Config{}, log, limit, h.Std(mw.Timeout(time.Second))) })
	for _, tc := range []struct {
		name    string
		metrics bool
	}{{"gzip", false}, {"metrics-logged-gzip", true}} {
		b.Run(tc.name, func(b *testing.B) {
			data := bytes.Repeat([]byte("hello world\n"), 1024)
			var cfg h.Config
			if tc.metrics {
				cfg.OnRequest = func(s h.RequestStats) {
					if s.Status != http.StatusOK {
						b.Fatal(s)
					}
				}
			}
			r, _ := h.New(cfg)
			r.Use(log, limit, mw.Gzip)
			r.Get("/", h.Func(func(context.Context, h.Empty) ([]byte, error) { return data, nil }))
			handler := handlerOf(b, r)
			template := httptest.NewRequestWithContext(b.Context(), http.MethodGet, "/", http.NoBody)
			template.Header.Set("Accept", "text/plain")
			template.Header.Set("Accept-Encoding", "gzip")
			req := new(http.Request)
			w := discardWriter{header: http.Header{}}
			b.ReportAllocs()
			for b.Loop() {
				*req = *template
				clear(w.header)
				handler.ServeHTTP(&w, req)
				if w.header.Get("Content-Encoding") != "gzip" {
					b.Fatal(w.header)
				}
			}
		})
	}
}

func BenchmarkHandleBody(b *testing.B) {
	r, _ := h.New(h.Config{})
	r.Handle("POST", "/", func(w http.ResponseWriter, req *http.Request) error {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	handler := handlerOf(b, r)
	for _, size := range []int{0, 1024} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			data := make([]byte, size)
			reader := bytes.NewReader(data)
			template := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "/", http.NoBody)
			if size > 0 {
				template.Body = io.NopCloser(reader)
				template.ContentLength = int64(size)
			}
			req := new(http.Request)
			w := discardWriter{header: http.Header{}}
			b.ReportAllocs()
			for b.Loop() {
				*req = *template
				reader.Reset(data)
				clear(w.header)
				w.status = 0
				handler.ServeHTTP(&w, req)
				if w.status != http.StatusNoContent || reader.Len() != 0 {
					b.Fatal(w.status, reader.Len())
				}
			}
		})
	}
}
