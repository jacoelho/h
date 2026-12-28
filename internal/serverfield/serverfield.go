// Package serverfield owns which response header fields the router writes
// itself, so that neither an endpoint's response nor a problem sets them.
// It also merges names into Vary, which several writers add to.
package serverfield

import (
	"net/http"
	"strings"
)

// Owned reports whether the canonical header field name is one the router
// writes: the body's type and length, and the CORS fields, which only the
// router's policy may answer with.
func Owned(canonical string) bool {
	return canonical == "Content-Type" || canonical == "Content-Length" || strings.HasPrefix(canonical, "Access-Control-")
}

// AddVary adds each field name in value to the Vary field unless present.
func AddVary(h http.Header, value string) {
	for name := range strings.SplitSeq(value, ",") {
		if name = strings.TrimSpace(name); name != "" && !varies(h, name) {
			h.Add("Vary", name)
		}
	}
}

func varies(h http.Header, name string) bool {
	for _, v := range h["Vary"] {
		for member := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(member), name) {
				return true
			}
		}
	}
	return false
}
