// Package httpresponse records responses, classifies final statuses and
// carries whether a response started or was aborted across nested response
// writers.
package httpresponse

import (
	"errors"
	"net/http"
)

// Final reports whether a status ends the sequence of informational responses.
func Final(code int) bool {
	return code >= http.StatusOK || code == http.StatusSwitchingProtocols
}

// FlushStarted reports whether a flush may have committed headers.
// net/http sends an implicit 200 before flushing the transport.
func FlushStarted(err error) bool {
	return !errors.Is(err, errors.ErrUnsupported)
}
