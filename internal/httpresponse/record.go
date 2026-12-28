package httpresponse

import (
	"bufio"
	"net"
	"net/http"
)

// Recorder tracks the response written through it. Use Record to create one.
type Recorder struct {
	http.ResponseWriter
	status    int
	bytes     int64
	hijacked  bool
	uncertain bool
}

// Record wraps w and supports http.ResponseController.
func Record(w http.ResponseWriter) *Recorder { return &Recorder{ResponseWriter: w} }

// Status returns the first final status, including 101 or a 200 implied
// by Write or a successful flush. It returns zero until then and stays
// zero if a transport flush failed before the status was known.
func (r *Recorder) Status() int { return r.status }

// Bytes returns the number of body bytes accepted by Write.
func (r *Recorder) Bytes() int64 { return r.bytes }

// Hijacked reports whether Hijack succeeded.
func (r *Recorder) Hijacked() bool { return r.hijacked }

func (r *Recorder) recordStatus(code int) {
	if !r.hijacked && !r.uncertain && r.status == 0 && Final(code) {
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
		if FlushStarted(err) {
			r.uncertain = true
		}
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

// CompletionStatus includes the implicit 200 on normal return without writes.
func CompletionStatus(r *Recorder, abnormal bool) int {
	if r.status == 0 && !abnormal && !r.hijacked && !r.uncertain {
		return http.StatusOK
	}
	return r.status
}
