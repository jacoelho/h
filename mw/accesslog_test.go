package mw_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jacoelho/h/mw"
)

func TestAccessLogFieldSelection(t *testing.T) {
	var buf bytes.Buffer
	base := mw.AccessLog(slog.New(slog.NewJSONHandler(&buf, nil)))
	selected := base.Status().Pattern().Query("page")
	_ = selected.Path().RequestID().Query("token")
	for _, tc := range []struct {
		log  mw.LogBuilder
		want map[string]any
	}{
		{base, map[string]any{}},
		{selected.Query("page"), map[string]any{"status": float64(202), "pattern": "GET /users/{id}", "query": map[string]any{"page": []any{"1", "2"}}}},
		{base.Path().RequestID(), map[string]any{"path": "/users/private", "request_id": "sensitive"}},
	} {
		buf.Reset()
		handler := mw.RequestID("X-Request-Id")(accessLog(t, tc.log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Pattern = "GET /users/{id}"
			w.WriteHeader(http.StatusAccepted)
		})))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/users/private?page=1&token=secret&page=2&Page=secret", http.NoBody)
		req.Header.Set("X-Request-Id", "sensitive")
		req.Header.Set("Authorization", "Bearer secret")
		handler.ServeHTTP(httptest.NewRecorder(), req)
		var got map[string]any
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"time", "msg", "level"} {
			delete(got, key)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("got %v, want %v", got, tc.want)
		}
	}
}

func TestAccessLogLevelChangesWhileServing(t *testing.T) {
	var buf bytes.Buffer
	var level slog.LevelVar
	handler := accessLog(t, mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Level(&level))(http.NotFoundHandler())
	for _, tc := range []struct {
		level slog.Level
		want  string
	}{{slog.LevelWarn, "level=WARN"}, {slog.LevelDebug, ""}, {slog.LevelError, "level=ERROR"}} {
		buf.Reset()
		level.Set(tc.level)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
		if got := buf.String(); tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("at %v logged %q", tc.level, got)
		}
	}
}

func accessLog(tb testing.TB, b mw.LogBuilder) func(http.Handler) http.Handler {
	tb.Helper()
	log, err := b.Build()
	if err != nil {
		tb.Fatal(err)
	}
	return log
}

func TestAccessLogRejectsANilLogger(t *testing.T) {
	if log, err := mw.AccessLog(nil).Status().Build(); err == nil || log != nil {
		t.Fatalf("got middleware %v, error %v", log != nil, err)
	}
}

type eventLog struct {
	slog.Handler
	records []slog.Record
}

func (l *eventLog) Handle(_ context.Context, r slog.Record) error {
	l.records = append(l.records, r.Clone())
	return nil
}

func TestAccessLogOnlyRequestedAttributes(t *testing.T) {
	log := &eventLog{Handler: slog.NewTextHandler(io.Discard, nil)}
	base := mw.AccessLog(slog.New(log))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	for _, b := range []mw.LogBuilder{base, base.Query("missing"), base.Duration()} {
		accessLog(t, b)(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), req)
	}
	if len(log.records) != 3 || log.records[0].NumAttrs() != 0 || log.records[1].NumAttrs() != 0 || log.records[2].NumAttrs() != 1 {
		t.Fatalf("request events %v", log.records)
	}
	log.records[2].Attrs(func(a slog.Attr) bool {
		if a.Key != "duration" || a.Value.Kind() != slog.KindDuration || a.Value.Duration() < 0 {
			t.Errorf("duration attribute %v", a)
		}
		return true
	})
}

func TestAccessLogHijack(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	var buf bytes.Buffer
	log := mw.AccessLog(slog.New(slog.NewTextHandler(&buf, nil))).Hijacked()
	handler := accessLog(t, log)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Fatal(err)
		}
	}))
	handler.ServeHTTP(hijackWriter{httptest.NewRecorder(), a}, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if !strings.Contains(buf.String(), "hijacked=true") {
		t.Fatalf("log %q", buf.String())
	}
}

func TestRecorderFlushCommitsOK(t *testing.T) {
	w := httptest.NewRecorder()
	r := mw.Record(w)
	r.Flush()
	if !w.Flushed || r.Status() != http.StatusOK {
		t.Fatalf("flushed=%v status=%d", w.Flushed, r.Status())
	}
}
