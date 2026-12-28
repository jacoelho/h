package mw

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/jacoelho/h"
)

// ErrLimit is the cause of the 503 that Limit answers at capacity.
var ErrLimit = errors.New("mw: concurrency limit reached")

// admitted is the context key of an *atomic.Bool that is true while the
// request holds one of slots, since a context can outlive the slot.
type admitted struct{ slots chan struct{} }

// Limit shares max concurrent handler calls across every use of the returned
// middleware. Excess requests are refused immediately with a 503
// *h.RequestError wrapping ErrLimit. A request takes one slot, however many
// uses are on its path, and holds it until the handler exits, even if its
// context is canceled. Requests the handler serves in process with its
// context count as part of it.
func Limit(maxConcurrent int) (h.Middleware, error) {
	if maxConcurrent <= 0 {
		return nil, fmt.Errorf("mw: concurrency limit must be positive, got %d", maxConcurrent)
	}
	slots := make(chan struct{}, maxConcurrent)
	return func(next http.Handler) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			if held, ok := r.Context().Value(admitted{slots}).(*atomic.Bool); ok && held.Load() {
				next.ServeHTTP(w, r)
				return nil
			}
			select {
			case slots <- struct{}{}:
				held := &atomic.Bool{}
				held.Store(true)
				defer func() {
					held.Store(false)
					<-slots
				}()
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), admitted{slots}, held)))
				return nil
			default:
				return &h.RequestError{Status: http.StatusServiceUnavailable, Err: ErrLimit}
			}
		}
	}, nil
}
