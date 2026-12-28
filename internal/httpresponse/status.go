// Package httpresponse classifies final statuses and carries whether a
// response started or was aborted across nested response writers.
package httpresponse

import "net/http"

// Final reports whether a status ends the sequence of informational responses.
func Final(code int) bool {
	return code >= http.StatusOK || code == http.StatusSwitchingProtocols
}
