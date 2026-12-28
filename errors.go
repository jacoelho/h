package h

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/jacoelho/h/codec"
)

// Errors the router reports to OnError. Endpoints never need to return them.
var (
	// ErrUnsupportedMediaType reports a request body in a media type the
	// route does not read (415).
	ErrUnsupportedMediaType = codec.ErrUnsupportedMediaType
	// ErrNotAcceptable reports a request whose Accept field admits none of
	// the media types the route writes (406).
	ErrNotAcceptable = codec.ErrNotAcceptable
	// ErrInvalidResponse reports a Response that cannot be written, such as
	// a body with status 204 or a Content-Type set by the endpoint.
	ErrInvalidResponse = errors.New("h: invalid response")
	// ErrInvalidProblem reports a problem the router discarded: a mapper,
	// Annotate or problem.Error answer that is invalid, a RequestErrors
	// answer or a problem.Error inside a refusal that is neither 4xx nor the
	// refusal's own status, an Annotate answer that changes the status, or a
	// RequestError with a status outside 400 to 599.
	ErrInvalidProblem = errors.New("h: invalid problem")
	// ErrPanic reports a panic while serving a request; see PanicError.
	ErrPanic = errors.New("h: panic serving request")
	// ErrCrossOrigin reports an unsafe cross-origin browser request refused
	// by cross-site request forgery protection (403).
	ErrCrossOrigin = errors.New("h: cross-origin request refused")
	// ErrEncodeAfterCommit reports a failure after the response status was
	// sent; the connection is aborted.
	ErrEncodeAfterCommit = errors.New("h: response failed after it started")
	// ErrProblemFormat reports a problem format that failed to write; the
	// problem is written as text instead.
	ErrProblemFormat = errors.New("h: problem format failed")
	// ErrMissing reports a required parameter that the request lacks.
	ErrMissing = errors.New("h: missing")
	// ErrConsumed reports a second pass over a single-pass Seq.
	ErrConsumed = errors.New("h: sequence already consumed")

	// errCleanup marks a request resource that could not be released, which
	// never changes the response.
	errCleanup = errors.New("h: cleanup failed")
	// errConnectionLost marks a failure after the response started that is
	// the connection's. The router records it in the error as the response
	// fails, since every server cancels the request's context once the
	// handler returns and the context cannot tell afterwards.
	errConnectionLost = errors.New("h: connection lost")
)

// RequestError is a request the router refuses with a fixed status: a body
// that is too large (413), malformed (400) or too slow (408), or in a media
// type the route does not read (415), an Accept field it cannot satisfy
// (406), a refused cross-origin request (403, ErrCrossOrigin), or, with
// Fallback, a path no route matches (404, ErrNoRoute) or a method it does
// not serve (405, ErrMethodNotAllowed), or, with Static, a missing file
// (404, fs.ErrNotExist) or one the filesystem denies (403,
// fs.ErrPermission). Middleware refuses with a fixed status
// by returning one. The router returns it from the boundaries it owns, such as the body
// reader, so an error the endpoint produces itself is never mistaken for
// one. RequestErrors mappers describe it, keeping its status or choosing a
// 4xx; they are offered the RequestError and what it wraps, while errors
// wrapped around it, by a decoder or an endpoint, are reported to OnError
// but not matched. Errors mappers are never offered it.
//
// When the router refuses a body it reads, a 413 wraps *http.MaxBytesError,
// or multipart.ErrMessageTooLarge for a multipart form too large to parse,
// and a 408 wraps os.ErrDeadlineExceeded. Any other read failure is a 400
// wrapping the server's error, told apart only by Status.
type RequestError struct {
	Status int
	Err    error
}

// Error describes the refused request and its cause.
func (e *RequestError) Error() string {
	return fmt.Sprintf("h: request refused with %d %s: %v", e.Status, http.StatusText(e.Status), e.Err)
}

// Unwrap returns the cause.
func (e *RequestError) Unwrap() error { return e.Err }

// PanicError is a recovered panic, reported to OnError. It matches ErrPanic.
type PanicError struct {
	Value any
	Stack []byte
}

// Error describes the panic value.
func (e *PanicError) Error() string { return fmt.Sprintf("h: panic serving request: %v", e.Value) }

// Unwrap returns ErrPanic, so errors.Is(err, ErrPanic) matches.
func (e *PanicError) Unwrap() error { return ErrPanic }

// sourceError is an error a Seq's source iterator yielded while the
// response was being encoded, as opposed to a failure of the encoder.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return e.err.Error() }

func (e *sourceError) Unwrap() error { return e.err }

func requestFault(err error, status int) error {
	if _, ok := errors.AsType[*RequestError](err); ok {
		return err
	}
	return &RequestError{Status: status, Err: err}
}

// decodeFault classifies a decoder's error: a body read failure keeps its
// status, malformed input is 400, and anything else is a codec failure.
func decodeFault(err error) error {
	if _, ok := errors.AsType[*RequestError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*codec.DecodeError](err); ok {
		return &RequestError{Status: http.StatusBadRequest, Err: err}
	}
	return err
}
