package h

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"

	"github.com/jacoelho/h/problem"
)

// Static registers GET and HEAD for files beneath prefix. Use "/" for
// the root. A final slash is optional. Like http.FileServerFS, Static
// requires files that implement io.Seeker. Only expose a filesystem
// whose contents, including dotfiles and symlink targets, are public.
//
// Directories serve index.html or return 404. Missing files and denied
// access are RequestErrors wrapping fs.ErrNotExist and fs.ErrPermission
// respectively. http.ServeContent handles ranges and preconditions, and
// answers a range it cannot satisfy with a plain-text 416.
func (r *Router) Static(prefix string, files fs.FS, opts ...Option) {
	if !r.mutable(fmt.Sprintf("Static %q registered", prefix)) {
		return
	}
	if files == nil {
		r.core.failf("Static %q: nil filesystem", prefix)
		return
	}
	base := strings.TrimSuffix(prefix, "/")
	if prefix == "" || !validPrefix(base) {
		r.core.failf("Static prefix %q must start with / and be clean", prefix)
		return
	}
	root := http.FS(files)
	key := "file"
	for strings.Contains(r.prefix+base, "{"+key+"}") {
		key += "_"
	}
	r.handle(http.MethodGet, base+"/{"+key+"...}", func(tw *trackingWriter, req *http.Request) error {
		tail := req.PathValue(key)
		name := strings.TrimSuffix(tail, "/")
		if tail == "" {
			name = "."
		} else if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00") {
			return requestFault(fs.ErrNotExist, http.StatusNotFound)
		}
		if strings.Contains(req.URL.RawPath, "%2F") || strings.Contains(req.URL.RawPath, "%2f") {
			return requestFault(fs.ErrNotExist, http.StatusNotFound)
		}
		return serveStatic(tw, req, root, name, false)
	}, opts)
}

func serveStatic(tw *trackingWriter, req *http.Request, files http.FileSystem, name string, index bool) error {
	f, err := files.Open(name)
	if err != nil {
		return staticError(name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			tw.resolver.observe(req, fmt.Errorf("%w: closing %q: %w", errCleanup, name, closeErr), problem.Problem{})
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return staticError(name, err)
	}
	const page = "index.html"
	if !index {
		p := req.URL.EscapedPath()
		switch {
		case info.IsDir() && !strings.HasSuffix(p, "/"):
			return redirectStatic(tw, req, "./"+path.Base(p)+"/")
		case info.IsDir():
			return serveStatic(tw, req, files, path.Join(name, page), true)
		case strings.HasSuffix(p, "/"):
			return redirectStatic(tw, req, "../"+path.Base(p))
		case path.Base(name) == page:
			return redirectStatic(tw, req, "./")
		}
	}
	if !info.Mode().IsRegular() {
		return staticError(name, fs.ErrNotExist)
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return staticError(name, err)
	}
	content := &staticContent{file: f}
	http.ServeContent(tw, req, name, info.ModTime(), io.NewSectionReader(content, 0, size))
	if err := cmp.Or(content.finish(), tw.writeErr); err != nil {
		return staticError(name, err)
	}
	return nil
}

// staticContent reads a file for http.ServeContent, which discards read
// failures, sends seek failures to the client, and can leave a goroutine
// reading after it returns. Seeking as part of each read makes every file
// failure a read failure, and the first one is kept.
type staticContent struct {
	file     io.ReadSeeker
	err      error
	mu       sync.Mutex
	finished bool
}

// ReadAt fails with io.ErrUnexpectedEOF when the file became shorter than
// the size it had when serving began.
func (c *staticContent) ReadAt(b []byte, off int64) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return 0, fs.ErrClosed
	}
	n := 0
	_, err := c.file.Seek(off, io.SeekStart)
	if err == nil {
		n, err = io.ReadFull(c.file, b)
	}
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	c.err = cmp.Or(c.err, err)
	return n, err
}

// finish waits for a read in progress, refuses later ones, so the file can
// be closed, and returns the first failure.
func (c *staticContent) finish() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finished = true
	return c.err
}

// redirectStatic sends a relative location, which stays correct when a
// prefix was stripped from the request path.
func redirectStatic(w http.ResponseWriter, req *http.Request, location string) error {
	if req.URL.RawQuery != "" {
		location += "?" + req.URL.RawQuery
	}
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusMovedPermanently)
	return nil
}

func staticError(name string, err error) error {
	err = fmt.Errorf("h: serving %q: %w", name, err)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return requestFault(err, http.StatusNotFound)
	case errors.Is(err, fs.ErrPermission):
		return requestFault(err, http.StatusForbidden)
	default:
		return err
	}
}
