// Package mw holds middleware for h.Router.Use and h.Use. RequestID,
// Timeout and AccessLog are standard net/http middleware: register them with
// h.Std, or wrap any http.Handler. Limit and Gzip can fail, so they are
// h.Middleware.
package mw

import (
	"bufio"
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"time"

	"github.com/jacoelho/h/internal/httpresponse"
)

type requestIDKey struct{}

// RequestID returns middleware that takes a request's ID from the header
// field named header, or makes a random one when the field is absent or
// longer than 128 bytes, stores it in the request context and echoes it in
// the response's header field of the same name.
func RequestID(header string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			id := req.Header.Get(header)
			if id == "" || len(id) > 128 {
				id = rand.Text()
			}
			w.Header().Set(header, id)
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), requestIDKey{}, id)))
		})
	}
}

// RequestIDFrom returns the request ID RequestID stored in ctx, and whether
// there was one.
func RequestIDFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(requestIDKey{}).(string)
	return id, ok
}

// Timeout returns middleware that gives each request a context deadline d
// from now. The router bounds request body reads by it, and endpoints see
// it through their context; a request that exceeds it is answered with 503.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx, cancel := context.WithTimeout(req.Context(), d)
			defer cancel()
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	}
}

// Recorder tracks the response written through it. Use Record to create one.
type Recorder struct {
	http.ResponseWriter
	status   int
	bytes    int64
	hijacked bool
}

// Record wraps w and supports http.ResponseController.
func Record(w http.ResponseWriter) *Recorder { return &Recorder{ResponseWriter: w} }

// Status returns the first final status, including 101 or a 200 implied
// by Write or a successful flush. It returns zero until then.
func (r *Recorder) Status() int { return r.status }

// Bytes returns the number of body bytes accepted by Write.
func (r *Recorder) Bytes() int64 { return r.bytes }

// Hijacked reports whether Hijack succeeded.
func (r *Recorder) Hijacked() bool { return r.hijacked }

func (r *Recorder) recordStatus(code int) {
	if !r.hijacked && r.status == 0 && httpresponse.Final(code) {
		r.status = code
	}
}

// WriteHeader forwards code and records the first final status.
func (r *Recorder) WriteHeader(code int) {
	r.ResponseWriter.WriteHeader(code)
	r.recordStatus(code)
}

// Write forwards b and counts bytes written.
func (r *Recorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.recordStatus(http.StatusOK)
	r.bytes += int64(n)
	return n, err
}

// Flush implements http.Flusher. Use http.ResponseController to see errors.
func (r *Recorder) Flush() { _ = r.FlushError() } //nolint:errcheck // http.Flusher has no error result.

// FlushError flushes buffered data through http.ResponseController.
func (r *Recorder) FlushError() error {
	if err := http.NewResponseController(r.ResponseWriter).Flush(); err != nil {
		return err
	}
	r.recordStatus(http.StatusOK)
	return nil
}

// Hijack takes over the connection through http.ResponseController.
func (r *Recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(r.ResponseWriter).Hijack()
	if err == nil {
		r.hijacked = true
	}
	return conn, brw, err
}

// Unwrap returns the underlying response writer.
func (r *Recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
