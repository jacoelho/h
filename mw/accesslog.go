package mw

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jacoelho/h/internal/httpresponse"
)

// LogBuilder selects exactly which attributes to add to each request event.
// Each method returns an independent value.
type LogBuilder struct {
	logger                                      *slog.Logger
	level                                       slog.Leveler
	query                                       []string
	method, pattern, path, id                   bool
	status, bytes, duration, abnormal, hijacked bool
}

// AccessLog starts an info-level log with no request or response attributes.
func AccessLog(logger *slog.Logger) LogBuilder { return LogBuilder{logger: logger} }

// Level sets the severity of request events, read once per request. A
// *slog.LevelVar can change it while serving. Nil means info.
func (b LogBuilder) Level(level slog.Leveler) LogBuilder { b.level = level; return b }

// Method includes the request method.
func (b LogBuilder) Method() LogBuilder { b.method = true; return b }

// Pattern includes the routing pattern supplied by the handler.
func (b LogBuilder) Pattern() LogBuilder { b.pattern = true; return b }

// Path includes the decoded request path, which can contain personal data.
func (b LogBuilder) Path() LogBuilder { b.path = true; return b }

// RequestID includes the ID set by an outer RequestID middleware.
// The ID may have come from the client.
func (b LogBuilder) RequestID() LogBuilder { b.id = true; return b }

// Query includes all decoded values of the named parameters under query.
// Names are case sensitive. Values are client input and can contain secrets.
func (b LogBuilder) Query(names ...string) LogBuilder {
	for _, name := range names {
		if !slices.Contains(b.query, name) {
			b.query = append(slices.Clip(b.query), name)
		}
	}
	return b
}

// Status includes the final status, zero if unknown after an abort, hijack
// or failed transport flush.
func (b LogBuilder) Status() LogBuilder { b.status = true; return b }

// Bytes includes the number of body bytes accepted by the wrapped writer.
func (b LogBuilder) Bytes() LogBuilder { b.bytes = true; return b }

// Duration includes the time spent serving the request.
func (b LogBuilder) Duration() LogBuilder { b.duration = true; return b }

// Abnormal adds abnormal=true when the handler did not return normally.
func (b LogBuilder) Abnormal() LogBuilder { b.abnormal = true; return b }

// Hijacked adds hijacked=true when the handler took over the connection.
func (b LogBuilder) Hijacked() LogBuilder { b.hijacked = true; return b }

// Build returns middleware that records one event when the handler exits, or
// an error when the logger is nil.
func (b LogBuilder) Build() (func(http.Handler) http.Handler, error) {
	if b.logger == nil {
		return nil, errors.New("mw: access log needs a logger")
	}
	leveler := b.level
	if leveler == nil {
		leveler = slog.LevelInfo
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			level := leveler.Level()
			if !b.logger.Enabled(ctx, level) {
				next.ServeHTTP(w, req)
				return
			}
			var start time.Time
			if b.duration {
				start = time.Now()
			}
			var rw *Recorder
			if b.status || b.bytes || b.hijacked {
				rw = Record(w)
				w = rw
			}
			abnormal := true
			defer func() {
				var buf [8]slog.Attr
				attrs := b.responseAttrs(buf[:0], rw, start, abnormal)
				b.logger.LogAttrs(ctx, level, "request", b.requestAttrs(attrs, req)...)
			}()
			next.ServeHTTP(w, req)
			abnormal = false
		})
	}, nil
}

func (b LogBuilder) responseAttrs(attrs []slog.Attr, rw *Recorder, start time.Time, abnormal bool) []slog.Attr {
	if b.duration {
		attrs = append(attrs, slog.Duration("duration", time.Since(start)))
	}
	if b.status {
		status := httpresponse.CompletionStatus(rw, abnormal)
		attrs = append(attrs, slog.Int("status", status))
	}
	if b.bytes {
		attrs = append(attrs, slog.Int64("bytes", rw.Bytes()))
	}
	if b.abnormal && abnormal {
		attrs = append(attrs, slog.Bool("abnormal", true))
	}
	if b.hijacked && rw.Hijacked() {
		attrs = append(attrs, slog.Bool("hijacked", true))
	}
	return attrs
}

func (b LogBuilder) requestAttrs(attrs []slog.Attr, req *http.Request) []slog.Attr {
	if b.method {
		attrs = append(attrs, slog.String("method", req.Method))
	}
	// ServeMux may put the literal redirect path in Pattern for CONNECT.
	if b.pattern && (req.Method != http.MethodConnect || strings.HasPrefix(req.Pattern, http.MethodConnect+" ")) {
		attrs = append(attrs, slog.String("pattern", req.Pattern))
	}
	if b.path {
		attrs = append(attrs, slog.String("path", req.URL.Path))
	}
	if b.id {
		if id, ok := RequestIDFrom(req.Context()); ok {
			attrs = append(attrs, slog.String("request_id", id))
		}
	}
	if len(b.query) > 0 {
		values := req.URL.Query()
		var selected []slog.Attr
		for _, name := range b.query {
			if vs, ok := values[name]; ok {
				selected = append(selected, slog.Any(name, vs))
			}
		}
		if len(selected) > 0 {
			attrs = append(attrs, slog.GroupAttrs("query", selected...))
		}
	}
	return attrs
}
