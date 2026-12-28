// Package mw holds middleware for h.Router.Use and h.Use. RequestID,
// Timeout and AccessLog are standard net/http middleware: register them with
// h.Std, or wrap any http.Handler. Limit and Gzip can fail, so they are
// h.Middleware.
package mw

import (
	"context"
	"crypto/rand"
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
//
//   - Status returns the first final status, including 101 or a 200 implied
//     by Write or a successful flush. It is zero until then, and stays zero
//     if a transport flush failed before the status was known.
//   - Bytes returns the number of body bytes accepted by Write.
//   - Hijacked reports whether Hijack succeeded.
//
// It implements http.Flusher and http.Hijacker.
type Recorder = httpresponse.Recorder

// Record wraps w and supports http.ResponseController.
func Record(w http.ResponseWriter) *Recorder { return httpresponse.Record(w) }
