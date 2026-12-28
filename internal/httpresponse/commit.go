package httpresponse

import (
	"iter"
	"net/http"
)

// State is one writer's view of the response, visible through Unwrap.
type State struct {
	// Started is set when the response may have been committed, including
	// when a transport flush fails after sending headers.
	Started bool
	// Aborted is set by Abort, for a recovery boundary to raise again when
	// middleware swallowed the panic.
	Aborted bool
}

func (s *State) responseState() *State { return s }

type stateful interface{ responseState() *State }

func writers(w http.ResponseWriter) iter.Seq[http.ResponseWriter] {
	return func(yield func(http.ResponseWriter) bool) {
		for yield(w) {
			u, ok := w.(interface{ Unwrap() http.ResponseWriter })
			if !ok {
				return
			}
			w = u.Unwrap()
		}
	}
}

// Innermost returns the writer at the end of w's Unwrap chain.
func Innermost(w http.ResponseWriter) http.ResponseWriter {
	last := w
	for inner := range writers(w) {
		last = inner
	}
	return last
}

// Started reports whether any writer in w's chain has committed the
// response, including through middleware supporting ResponseController.
func Started(w http.ResponseWriter) bool {
	for inner := range writers(w) {
		if s, ok := inner.(stateful); ok && s.responseState().Started {
			return true
		}
	}
	return false
}

// Abort cuts the response by panicking with http.ErrAbortHandler, and marks
// every started writer in w's chain. Middleware that buffered the response
// can still answer through a writer that has not started.
func Abort(w http.ResponseWriter) {
	for inner := range writers(w) {
		if s, ok := inner.(stateful); ok && s.responseState().Started {
			s.responseState().Aborted = true
		}
	}
	panic(http.ErrAbortHandler)
}
