package mw

import (
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/jacoelho/h/internal/httpresponse"
	"github.com/jacoelho/h/internal/media"
	"github.com/jacoelho/h/internal/serverfield"
)

const acceptEncoding = "Accept-Encoding"

var gzipEncoders = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

// Gzip streams text, JSON, NDJSON, XML and JavaScript responses with gzip
// when accepted. Identity wins if its weight, named or through *, is higher.
// Responses that cannot be transformed pass through unchanged.
//
// Set Content-Type before the first status or write: a response without one
// passes through. A flush before any status or write selects identity.
// A body that does not match the handler's Content-Length, or a failed close,
// is an error that aborts the response.
// Avoid compression when mixing secrets and attacker-controlled text.
func Gzip(next http.Handler) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, req *http.Request) error {
		if req.Method == http.MethodConnect || req.Header.Get("Upgrade") != "" {
			serverfield.AddVary(w.Header(), acceptEncoding)
			next.ServeHTTP(w, req)
			return nil
		}
		g := &gzipWriter{
			ResponseWriter: w,
			head:           req.Method == http.MethodHead,
			enabled: req.Header.Get("Range") == "" &&
				prefersGzip(req.Header.Values(acceptEncoding)) && !noTransform(req.Header),
		}
		next.ServeHTTP(g, req)
		if !g.started {
			// Only the header is set, so outer middleware can still answer. A
			// HEAD handler may have skipped a body that GET would compress.
			if g.head {
				g.start(http.StatusOK)
			}
			serverfield.AddVary(w.Header(), acceptEncoding)
		}
		if g.encoder == nil {
			return nil
		}
		if err := g.finish(); err != nil {
			return err
		}
		g.encoder.Reset(io.Discard)
		gzipEncoders.Put(g.encoder)
		g.encoder = nil
		return nil
	}
}

func prefersGzip(values []string) bool {
	coding, wildcard, identity := -1, 0, -1
	for _, value := range values {
		for member := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(member, ";")
			q, ok := media.Quality(params)
			if !ok {
				q = 0
			}
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "gzip", "x-gzip":
				coding = q
			case "identity":
				identity = q
			case "*":
				wildcard = q
			}
		}
	}
	if coding < 0 {
		coding = wildcard
	}
	if identity < 0 {
		identity = wildcard
	}
	return coding > 0 && coding >= identity
}

func noTransform(h http.Header) bool {
	for _, value := range h.Values("Cache-Control") {
		for member := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(member), "no-transform") {
				return true
			}
		}
	}
	return false
}

func compressible(h http.Header, status int) bool {
	switch status {
	case http.StatusSwitchingProtocols, http.StatusNoContent, http.StatusResetContent,
		http.StatusNotModified, http.StatusPartialContent:
		return false
	}
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" ||
		h.Get("Content-Length") == "0" || h.Get("Upgrade") != "" || noTransform(h) {
		return false
	}
	if tag := h.Get("ETag"); tag != "" && !strings.HasPrefix(tag, "W/") {
		return false
	}
	t, ok := media.Parse(h.Get("Content-Type"))
	if !ok || !t.Concrete() {
		return false
	}
	return t.Main == "text" || t.Sub == "json" || t.Sub == "x-ndjson" || t.Sub == "xml" || t.Sub == "javascript" ||
		strings.HasSuffix(t.Sub, "+json") || strings.HasSuffix(t.Sub, "+xml")
}

type gzipWriter struct {
	http.ResponseWriter
	encoder *gzip.Writer
	// declared is the handler's Content-Length, or 0 if none. Compression removes
	// the field, so net/http cannot check the body against it.
	declared int64
	// written counts the bytes the handler offered, as net/http does, so a
	// refused write still shows.
	written int64
	head    bool
	// discard drops a HEAD body that GET would compress, since net/http
	// would otherwise send its uncompressed length.
	discard bool
	enabled bool
	started bool
}

// Hijack takes over the connection. It fails once compression started, since
// the client then expects a gzip stream.
func (g *gzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if g.encoder != nil {
		return nil, nil, errors.New("mw: cannot hijack a response that is being compressed")
	}
	conn, brw, err := http.NewResponseController(g.ResponseWriter).Hijack()
	if err == nil {
		g.started = true
	}
	return conn, brw, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (g *gzipWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *gzipWriter) WriteHeader(code int) {
	if g.started {
		return
	}
	if httpresponse.Final(code) {
		g.start(code)
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipWriter) start(code int) {
	g.started = true
	h := g.Header()
	serverfield.AddVary(h, acceptEncoding)
	if g.enabled && compressible(h, code) {
		if n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil && n > 0 {
			g.declared = n
		}
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		h.Del("Accept-Ranges")
		h.Del("Content-MD5")
		h.Del("Content-Digest")
		h.Del("Repr-Digest")
		h.Del("Digest")
		if g.head {
			g.discard = true
			return
		}
		g.encoder = gzipEncoders.Get().(*gzip.Writer) //nolint:errcheck,forcetypeassert,revive // gzipEncoders holds only *gzip.Writer.
		g.encoder.Reset(g.ResponseWriter)
	}
}

func (g *gzipWriter) Write(p []byte) (int, error) {
	if !g.started {
		g.start(http.StatusOK)
	}
	if g.discard {
		_, err := g.ResponseWriter.Write(nil)
		return len(p), err
	}
	if g.encoder != nil {
		g.written += int64(len(p))
		if g.declared > 0 && g.written > g.declared {
			return 0, http.ErrContentLength
		}
		return g.encoder.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

// finish ends the gzip stream, unless the body is not the length the handler
// declared: the stream then stays incomplete, so the client can tell.
func (g *gzipWriter) finish() error {
	if g.declared == 0 || g.written == g.declared {
		return g.encoder.Close()
	}
	if err := g.encoder.Flush(); err != nil {
		return err
	}
	cause := io.ErrUnexpectedEOF
	if g.written > g.declared {
		cause = http.ErrContentLength
	}
	return fmt.Errorf("mw: handler wrote %d of %d declared bytes: %w", g.written, g.declared, cause)
}

// Flush sends buffered data, ignoring errors as http.Flusher requires.
func (g *gzipWriter) Flush() { _ = g.FlushError() } //nolint:errcheck // http.Flusher has no error result.

// FlushError drains the compressor before flushing the transport.
func (g *gzipWriter) FlushError() error {
	if !g.started {
		serverfield.AddVary(g.Header(), acceptEncoding)
	}
	if g.encoder != nil {
		if err := g.encoder.Flush(); err != nil {
			return err
		}
	}
	err := http.NewResponseController(g.ResponseWriter).Flush()
	if httpresponse.FlushStarted(err) {
		g.started = true
	}
	return err
}
