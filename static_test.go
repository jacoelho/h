package h_test

import (
	"compress/gzip"
	"embed"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/htest"
	"github.com/jacoelho/h/mw"
)

//go:embed go.mod
var embeddedFiles embed.FS

func TestStaticEmbedded(t *testing.T) {
	r := newRouter(t, h.Config{BasePath: "/app"})
	g := r.Group("/{file}", h.Use(addHeader("X-Group", "yes")))
	g.Static("/assets/", embeddedFiles, h.Use(addHeader("X-Static", "yes")))
	want, err := embeddedFiles.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	resp := send(t, r, call{method: "GET", target: "/app/a%20b/assets/go.mod"}).Expect(t, 200)
	if resp.Body.String() != string(want) || resp.Header().Get("X-Group") != "yes" || resp.Header().Get("X-Static") != "yes" {
		t.Fatalf("headers %v, body %q", resp.Header(), resp.Body)
	}
	send(t, r, call{method: "POST", target: "/app/a/assets/go.mod"}).Expect(t, 405)
	send(t, r, call{method: "GET", target: "/assets/go.mod"}).Expect(t, 404)
}

func TestStaticDirectories(t *testing.T) {
	files := fstest.MapFS{
		"index.html":             {Data: []byte("home")},
		"a b/index.html":         {Data: []byte("page")},
		"plain/file.txt":         {Data: []byte("content")},
		"nested/index.html/file": {},
	}
	r := newRouter(t, h.Config{})
	r.Static("/", files)
	for target, want := range map[string]string{"/": "home", "/a%20b/": "page", "/plain/file.txt": "content"} {
		resp := send(t, r, call{method: "GET", target: target}).Expect(t, 200)
		if resp.Body.String() != want {
			t.Errorf("%s: body %q, want %q", target, resp.Body, want)
		}
	}
	stripped := http.StripPrefix("/app", handlerOf(t, r))
	for target, location := range map[string]string{
		"/index.html":       "/app/",
		"/a%20b?q=1":        "/app/a%20b/?q=1",
		"/a%20b/index.html": "/app/a%20b/",
		"/plain/file.txt/":  "/app/plain/file.txt",
	} {
		resp := send(t, stripped, call{method: "GET", target: "/app" + target}).Expect(t, 301)
		requested, err := url.Parse("/app" + target)
		if err != nil {
			t.Fatal(err)
		}
		got, err := requested.Parse(resp.Header().Get("Location"))
		if err != nil || got.String() != location {
			t.Errorf("%s: redirects to %v, want %q, error %v", target, got, location, err)
		}
	}
	for _, target := range []string{"/plain/", "/nested/", "/missing", "/%2e/", "/plain/%2E%2e/index.html", "/plain%2ffile.txt", "/%2Fevil/index.html"} {
		send(t, r, call{method: "GET", target: target}).Expect(t, 404).Problem(t)
	}
}

func TestStaticContent(t *testing.T) {
	mod := time.Unix(1700000000, 0).UTC()
	r := newRouter(t, h.Config{})
	r.Static("/assets", fstest.MapFS{"test.txt": {Data: []byte("hello"), ModTime: mod}}, h.Use(mw.Gzip))
	const target = "/assets/test.txt"
	head := send(t, r, call{method: "HEAD", target: target}).Expect(t, 200)
	if head.Body.Len() != 0 || head.Header().Get("Content-Length") != "5" {
		t.Fatalf("HEAD headers %v, body %q", head.Header(), head.Body)
	}
	send(t, r, call{method: "GET", target: target, header: http.Header{"If-Modified-Since": {mod.Format(http.TimeFormat)}}}).Expect(t, 304)
	partial := send(t, r, call{method: "GET", target: target, header: http.Header{"Range": {"bytes=1-3"}, "Accept-Encoding": {"gzip"}}}).Expect(t, 206)
	if partial.Body.String() != "ell" || partial.Header().Get("Content-Range") != "bytes 1-3/5" {
		t.Fatalf("range headers %v, body %q", partial.Header(), partial.Body)
	}
	resp := send(t, r, call{method: "GET", target: target, header: http.Header{"Accept-Encoding": {"gzip"}}}).Expect(t, 200)
	reader, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil || string(body) != "hello" || resp.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip headers %v, body %q, error %v", resp.Header(), body, err)
	}
}

type wrappedFS struct {
	fstest.MapFS
	wrap func(fs.File) fs.File
}

func (w wrappedFS) Open(name string) (fs.File, error) {
	f, err := w.MapFS.Open(name)
	if err != nil {
		return nil, err
	}
	return w.wrap(f), nil
}

type faultyFile struct {
	fs.File
	limit    int
	readErr  error
	seekErr  error
	closeErr error
}

func (f *faultyFile) Read(b []byte) (int, error) {
	if f.readErr != nil && f.limit <= 0 {
		return 0, f.readErr
	}
	n, err := f.File.Read(b)
	f.limit -= n
	return n, err
}

func (f *faultyFile) Seek(offset int64, whence int) (int64, error) {
	if f.seekErr != nil && whence == io.SeekStart && offset > 0 {
		return 0, f.seekErr
	}
	s, ok := f.File.(io.Seeker)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	return s.Seek(offset, whence)
}

func (f *faultyFile) Close() error { return errors.Join(f.File.Close(), f.closeErr) }

func TestStaticFileFailures(t *testing.T) {
	errDisk := errors.New("disk failed")
	faulty := func(fault faultyFile) func(fs.File) fs.File {
		return func(f fs.File) fs.File {
			fault := fault
			fault.File, fault.limit = f, 64<<10
			return &fault
		}
	}
	for _, tc := range []struct {
		name    string
		wrap    func(fs.File) fs.File
		ranges  string
		status  int
		aborted bool
		cause   error
	}{
		{"unseekable file is a problem", func(f fs.File) fs.File { return struct{ fs.File }{f} }, "", 500, false, nil},
		{"read failure aborts", faulty(faultyFile{readErr: errDisk}), "", 200, true, errDisk},
		{"shortened file aborts", faulty(faultyFile{readErr: io.EOF}), "", 200, true, io.ErrUnexpectedEOF},
		{"seek failure aborts", faulty(faultyFile{seekErr: errDisk}), "bytes=5-9", 206, true, errDisk},
		{"close failure keeps the response", faulty(faultyFile{closeErr: errDisk}), "", 200, false, errDisk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failures []h.Failure
			r := newRouter(t, h.Config{OnError: func(f h.Failure) { failures = append(failures, f) }})
			files := fstest.MapFS{"a.txt": {Data: make([]byte, 1<<20)}}
			r.Static("/", wrappedFS{files, tc.wrap})
			resp := send(t, r, call{method: "GET", target: "/a.txt", header: http.Header{"Range": {tc.ranges}}})
			if resp.Code != tc.status || resp.Aborted != tc.aborted {
				t.Fatalf("status %d, aborted %v", resp.Code, resp.Aborted)
			}
			if strings.Contains(resp.Body.String(), errDisk.Error()) {
				t.Errorf("client sees %v", errDisk)
			}
			if len(failures) != 1 {
				t.Fatalf("failures %v, want one", failures)
			}
			if tc.cause != nil && !errors.Is(failures[0].Err, tc.cause) {
				t.Errorf("reported %v, want %v", failures[0].Err, tc.cause)
			}
			if tc.status == 500 {
				resp.Problem(t)
			} else if !failures[0].Hidden() {
				t.Error("failure behind a sent response is not hidden")
			}
		})
	}
}

type slowFile struct {
	faultyFile
	reading  atomic.Int32
	overlaps *atomic.Int32
}

func (f *slowFile) Read(b []byte) (int, error) {
	f.reading.Add(1)
	defer f.reading.Add(-1)
	time.Sleep(5 * time.Millisecond)
	return f.faultyFile.Read(b)
}

func (f *slowFile) Close() error {
	f.overlaps.Add(f.reading.Load())
	return f.faultyFile.Close()
}

func TestStaticWriteFailure(t *testing.T) {
	for _, ranges := range []string{"bytes=0-", "bytes=0-400000,500000-900000"} {
		t.Run(ranges, func(t *testing.T) {
			var log htest.Errors
			var stats h.RequestStats
			var overlaps atomic.Int32
			r := newRouter(t, h.Config{
				OnError:   log.OnError,
				OnRequest: func(s h.RequestStats) { stats = s },
			})
			files := fstest.MapFS{"a.txt": {Data: make([]byte, 1<<20)}}
			r.Static("/", wrappedFS{files, func(f fs.File) fs.File {
				return &slowFile{File: f, overlaps: &overlaps}
			}})
			r.Use(h.Std(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					next.ServeHTTP(cutConn{w, func() {}, "write", os.ErrDeadlineExceeded}, req)
				})
			}))
			resp := send(t, r, call{method: "GET", target: "/a.txt", header: http.Header{"Range": {ranges}}})
			if !resp.Aborted || !stats.Abnormal {
				t.Errorf("aborted %v, stats %+v", resp.Aborted, stats)
			}
			if failures := log.All(); len(failures) != 1 || !errors.Is(failures[0].Err, os.ErrDeadlineExceeded) || !failures[0].Hidden() {
				t.Errorf("failures %v", failures)
			}
			if overlaps.Load() != 0 {
				t.Error("file closed during a read")
			}
		})
	}
}

func TestStaticRegistration(t *testing.T) {
	for _, prefix := range []string{"", "assets", "//", "/a//", "/a/../b"} {
		r := newRouter(t, h.Config{})
		r.Static(prefix, embeddedFiles)
		wantSetupError(t, r, "prefix")
	}
	r := newRouter(t, h.Config{})
	r.Static("/", nil)
	wantSetupError(t, r, "nil filesystem")
	r = newRouter(t, h.Config{})
	r.Static("/assets", embeddedFiles)
	r.Handle("GET", "/assets/{path...}", h.Raw(http.NotFound))
	wantSetupError(t, r, "/assets")
	r = newRouter(t, h.Config{})
	handlerOf(t, r)
	r.Static("/", embeddedFiles)
	wantSetupError(t, r, "after Handler")
}

func TestStaticChildOfFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRouter(t, h.Config{})
	r.Static("/assets", os.DirFS(dir))
	send(t, r, call{method: "GET", target: "/assets/file/missing"}).Expect(t, 404).Problem(t)
}
