package h

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/jacoelho/h/codec"
	"github.com/jacoelho/h/internal/httpresponse"
	"github.com/jacoelho/h/problem"
)

// Middleware wraps next with behaviour of its own. An error it returns is
// answered like one from Handle, through the mappers, problem formats,
// Annotate and OnError of the scope it is registered on. Std adapts standard
// net/http middleware.
type Middleware func(next http.Handler) func(http.ResponseWriter, *http.Request) error

// Std adapts net/http middleware, which reports no errors, for Use. A nil m
// gives nil, which registration reports.
func Std(m func(http.Handler) http.Handler) Middleware {
	if m == nil {
		return nil
	}
	return func(next http.Handler) func(http.ResponseWriter, *http.Request) error {
		handler := m(next)
		if handler == nil {
			return nil
		}
		return Raw(handler.ServeHTTP)
	}
}

func chain(ms []Middleware, h http.Handler, rs *resolver) (http.Handler, error) {
	for _, m := range slices.Backward(ms) {
		fn := m(h)
		if fn == nil {
			return nil, errors.New("middleware returned a nil handler")
		}
		h = contained(fn, rs)
	}
	return h, nil
}

// contained gives one middleware a recovery boundary of its own, so its
// failure is answered with the request and writer it saw, and middleware
// outside it sees the answer.
func contained(fn func(http.ResponseWriter, *http.Request) error, rs *resolver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tw := track(w, rs)
		tw.run(req, func() error { return fn(tw, req) })
	})
}

// Config holds the settings of a router. The zero Config is usable.
type Config struct {
	// BasePath is where the router lives, such as "/sous-chef". Every route,
	// group, Fallback and Request.Link is relative to it. Empty means "/".
	BasePath string
	// Errors translates errors no route or group mapper knows. The zero
	// Mapper knows none.
	Errors problem.Mapper
	// RequestErrors describes the requests the router or middleware refuses
	// with a *RequestError when no route or group mapper does; see the RequestErrors option.
	RequestErrors problem.Mapper
	// Codecs are the codecs routes negotiate between unless the Codecs
	// option sets others for them; nil means
	// codec.Default(codec.JSON{}). Use codec.Default(codec.JSON{
	// RejectUnknownFields: true}) to refuse unknown object members.
	Codecs *codec.Set
	// ProblemFormats are the formats problems are written in, negotiated by
	// Accept in the order given; the last one answers an Accept that
	// matches none. nil means problem.RFC9457 then problem.Text. A
	// non-nil list must not be empty.
	ProblemFormats []problem.Format
	// Annotate adds request data, such as a request ID, to every problem
	// the router answers with, including the ones it raises itself. It
	// runs after mapping and before OnError, and must keep the status; an
	// answer that changes it or is invalid is reported as
	// ErrInvalidProblem and the problem stands. Annotate gets copies of the
	// problem's maps.
	Annotate func(Failure) problem.Problem
	// OnError observes every error answered as a problem, with a copy of
	// the problem. It runs before the problem is written and must not write
	// to the response or panic: a panic is not recovered, since OnError is
	// where it would be reported, and reaches the http.Server, which logs it
	// and closes the connection.
	OnError func(Failure)
	// OnRequest runs synchronously once as each request exits, including
	// preflights and aborts. It must be concurrency-safe and must not panic.
	OnRequest func(RequestStats)
	// MaxBody bounds request bodies in bytes; 0 means 1 MiB.
	MaxBody int64
	// MaxMemory bounds multipart form data held in memory; 0 means 1 MiB.
	MaxMemory int64
	// SpillAt is how many response bytes are buffered before streaming;
	// 0 means 64 KiB.
	SpillAt int
	// TrustedOrigins are the browser origins, "scheme://host[:port]", that
	// may send unsafe cross-origin requests and are allowed by CORS.
	TrustedOrigins []string
	// CORS configures responses to the trusted origins.
	CORS CORS
}

// ErrSetup reports a mistake in registering routes, groups, middleware or
// options. Router.Handler returns every such mistake joined, each wrapping
// ErrSetup.
var ErrSetup = errors.New("h: invalid setup")

// Router collects routes, groups and middleware, and builds the handler
// that serves them with Handler. Registration records mistakes for
// Handler or Routes to report. A Router is not safe for
// concurrent use.
type Router struct {
	core   *core
	parent *Router
	prefix string
	level  level
	broken bool
}

type core struct {
	csrf   *http.CrossOriginProtection
	served *served
	root   *resolver
	cors   corsPolicy
	base   string
	use    []Middleware
	routes []pending
	errs   []error
	cfg    Config
}

// served is what Handler built from the registrations. A core is
// registering while it is nil and built once it is set; nothing changes it
// afterwards.
type served struct {
	handler http.Handler
	mux     *http.ServeMux
	routes  []Route
	methods []string // registered methods, HEAD with GET, for Allow fields
}

// pending is a registration waiting for Handler, which resolves its
// settings from every level once all middleware and options are known.
type pending struct {
	r        *Router
	build    func(res resolved, pattern string) (http.Handler, error)
	method   string
	path     string
	own      level
	fallback bool
}

// New returns a Router for cfg, or an error naming a setting that is invalid.
func New(cfg Config) (*Router, error) {
	base, err := basePath(cfg.BasePath)
	if err != nil {
		return nil, err
	}
	if err = cfg.Errors.Err(); err != nil {
		return nil, fmt.Errorf("h: Config.Errors: %w", err)
	}
	if err = cfg.RequestErrors.Err(); err != nil {
		return nil, fmt.Errorf("h: Config.RequestErrors: %w", err)
	}
	if cfg.Codecs == nil {
		cfg.Codecs = codec.Default(codec.JSON{})
	}
	if cfg.ProblemFormats == nil {
		cfg.ProblemFormats = []problem.Format{problem.RFC9457, problem.Text}
	}
	for name, v := range map[string]int64{"MaxBody": cfg.MaxBody, "MaxMemory": cfg.MaxMemory, "SpillAt": int64(cfg.SpillAt)} {
		if v < 0 {
			return nil, fmt.Errorf("h: %s is %d; it must not be negative", name, v)
		}
	}
	if cfg.MaxBody == 0 {
		cfg.MaxBody = 1 << 20
	}
	if cfg.MaxMemory == 0 {
		cfg.MaxMemory = 1 << 20
	}
	if cfg.SpillAt == 0 {
		cfg.SpillAt = 64 << 10
	}
	c := &core{
		base: base,
		cfg:  cfg,
		csrf: http.NewCrossOriginProtection(),
	}
	for _, o := range cfg.TrustedOrigins {
		if err = c.csrf.AddTrustedOrigin(o); err != nil {
			return nil, fmt.Errorf("h: trusted origin %q: %w", o, err)
		}
	}
	if c.cors, err = newCORSPolicy(cfg.TrustedOrigins, cfg.CORS); err != nil {
		return nil, err
	}
	if c.root, err = newResolver(mapping{domain: []problem.Mapper{cfg.Errors}, refusals: []problem.Mapper{cfg.RequestErrors}}, cfg.ProblemFormats, cfg.Annotate, cfg.OnError); err != nil {
		return nil, fmt.Errorf("h: Config.ProblemFormats: %w", err)
	}
	return &Router{core: c}, nil
}

func basePath(p string) (string, error) {
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "{}") || path.Clean(p) != p {
		return "", fmt.Errorf("h: base path %q must start with /, be clean and hold no wildcards", p)
	}
	return p, nil
}

// validPrefix reports whether p is empty, or starts with /, does not end
// with / and is clean.
func validPrefix(p string) bool {
	return p == "" || strings.HasPrefix(p, "/") && !strings.HasSuffix(p, "/") && path.Clean(p) == p
}

func (c *core) failf(format string, args ...any) {
	c.errs = append(c.errs, fmt.Errorf("%w: "+format, append([]any{ErrSetup}, args...)...))
}

// Group returns a router for the routes under prefix, such as "/orders",
// with opts applied to all of them. A prefix may hold wildcards. An empty
// prefix gives a group that only applies opts. An invalid prefix or option
// is reported by Handler, and the group's routes are not registered.
func (r *Router) Group(prefix string, opts ...Option) *Router {
	g := &Router{core: r.core, parent: r, prefix: r.prefix + prefix, broken: true}
	if !r.mutable(fmt.Sprintf("Group %q created", g.prefix)) {
		return g
	}
	if !validPrefix(prefix) {
		r.core.failf("group prefix %q must be empty, or start with /, not end with /, and be clean", prefix)
		return g
	}
	l, err := levelOf(opts, false)
	if err != nil {
		r.core.failf("group %q: %v", g.prefix, err)
		return g
	}
	g.level, g.broken = l, false
	return g
}

// Use wraps handlers with ms, the first outermost. On the root router it
// wraps requests after CORS handles preflights, including unmatched ones.
// On a group it wraps all the group's routes, whether registered before
// or after. A middleware error or panic is handled like an endpoint's.
func (r *Router) Use(ms ...Middleware) {
	if !r.mutable("Use") {
		return
	}
	if slices.ContainsFunc(ms, func(m Middleware) bool { return m == nil }) {
		r.core.failf("Use with a nil middleware")
		return
	}
	if r.parent == nil {
		r.core.use = append(r.core.use, ms...)
		return
	}
	r.level.use = append(r.level.use, ms...)
}

// mutable reports whether r may still change. A change after Handler or
// Routes is recorded as a mistake; a change to a broken group is dropped, its mistake
// being recorded already. Every exported mutator asks first.
func (r *Router) mutable(change string) bool {
	if r.broken {
		return false
	}
	if r.core.served != nil {
		r.core.failf("%s after Handler or Routes", change)
		return false
	}
	return true
}

// Mount returns the pattern an outer ServeMux mounts the router at, such as
// "/sous-chef/".
func (r *Router) Mount() string { return r.core.base + "/" }

// RequestStats describes a single request at the router boundary.
type RequestStats struct {
	// Route is the initial explicit match, before middleware rewrites.
	// Implicit HEAD uses GET. Preflights answered by CORS, redirects,
	// fallbacks and misses have the zero Route.
	Route Route
	// Status is the final status, or zero when unknown.
	Status int
	// Bytes counts body bytes accepted by the outer writer after compression,
	// including those net/http discards when it answers HEAD.
	Bytes int64
	// Duration excludes OnRequest itself.
	Duration time.Duration
	// Abnormal reports that the handler did not return normally.
	Abnormal bool
	// Hijacked reports a successful connection takeover.
	Hijacked bool
}

// Route describes one explicit registration.
type Route struct {
	Method string
	// Pattern includes the base and group prefixes and any exact trailing
	// slash marker ({$}), without the method.
	Pattern string
}

// Routes builds the handler like Handler, freezing registration. It returns
// a copy of all explicit routes in registration order, including those from
// other groups. Implicit HEAD matches and fallbacks are omitted.
func (r *Router) Routes() ([]Route, error) {
	if _, err := r.Handler(); err != nil {
		return nil, err
	}
	return slices.Clone(r.core.served.routes), nil
}

// Handler builds the handler serving every registered route, or returns
// every setup mistake, joined and each wrapping ErrSetup. The handler
// measures the request for OnRequest, answers CORS, then runs the root
// middleware, then matches the
// route, which checks cross-site request forgery before its group
// middleware and endpoint; it is safe for concurrent use. Handler builds once: later calls return the same result, and
// any change made after the first call to Handler or Routes (a route, group, middleware or
// fallback) is not applied and is reported as a mistake by later calls.
func (r *Router) Handler() (http.Handler, error) {
	c := r.core
	if c.served == nil {
		c.served = c.build()
	}
	if len(c.errs) > 0 {
		return nil, errors.Join(c.errs...)
	}
	return c.served.handler, nil
}

func (c *core) build() *served {
	s := &served{mux: http.NewServeMux()}
	for _, p := range c.routes {
		c.install(s, p)
	}
	c.routes = nil
	s.methods = registeredMethods(s.routes)
	s.handler = c.wrap(s.mux)
	if c.cfg.OnError != nil {
		s.handler = propagateObserverPanic(s.handler)
	}
	return s
}

// registeredMethods lists the methods routes were registered for, the
// common ones in their usual order and any others after them, sorted. GET
// brings HEAD, which ServeMux answers with the GET route.
func registeredMethods(routes []Route) []string {
	seen := map[string]bool{}
	for _, p := range routes {
		seen[p.Method] = true
	}
	if seen[http.MethodGet] {
		seen[http.MethodHead] = true
	}
	var out []string
	for _, m := range routeMethods {
		if seen[m] {
			out = append(out, m)
			delete(seen, m)
		}
	}
	return append(out, slices.Sorted(maps.Keys(seen))...)
}

// wrap puts the router-wide handlers around mux: the OnRequest
// measurement, then CORS, then the root middleware.
func (c *core) wrap(mux *http.ServeMux) http.Handler {
	inner, err := chain(c.use, mux, c.root)
	if err != nil {
		c.failf("Use: %v", err)
		return mux
	}
	observe := c.cfg.OnRequest
	if observe == nil && len(c.use) == 0 && len(c.cors.origins) == 0 {
		return inner
	}
	serve := func(w http.ResponseWriter, req *http.Request, stats *RequestStats) {
		if c.cors.apply(w, req, c) {
			return
		}
		if stats != nil {
			stats.Route = match(mux, req)
		} else if len(c.use) > 0 {
			match(mux, req)
		}
		inner.ServeHTTP(w, req)
	}
	if observe == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { serve(w, req, nil) })
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		rw := httpresponse.Record(w)
		stats := RequestStats{Abnormal: true}
		defer func() {
			stats.Duration = time.Since(start)
			stats.Status = httpresponse.CompletionStatus(rw, stats.Abnormal)
			stats.Bytes = rw.Bytes()
			stats.Hijacked = rw.Hijacked()
			observe(stats)
		}()
		serve(rw, req, &stats)
		stats.Abnormal = false
	})
}

func match(mux *http.ServeMux, req *http.Request) Route {
	h, p := mux.Handler(req)
	if rt, ok := h.(route); ok {
		req.Pattern = p
		return rt.registration
	}
	return Route{}
}

func (c *core) install(s *served, p pending) {
	res, err := p.r.resolve(p.own)
	if err != nil {
		c.failf("%s %s: %v", p.method, p.path, err)
		return
	}
	var patterns []string
	var registration Route
	if p.fallback {
		patterns = append(patterns, c.base+p.r.prefix+"/")
		if exact := c.base + p.r.prefix; exact != "" {
			patterns = append(patterns, exact)
		}
	} else {
		var full string
		if full, err = p.r.full(p.path); err != nil {
			c.failf("%s %q: %v", p.method, p.path, err)
			return
		}
		registration = Route{Method: p.method, Pattern: full}
		patterns = append(patterns, p.method+" "+full)
	}
	h, err := p.build(res, patterns[0])
	if err != nil {
		c.failf("route %q: %v", patterns[0], err)
		return
	}
	if h, err = chain(res.use, h, res.resolver); err != nil {
		c.failf("route %q: %v", patterns[0], err)
		return
	}
	if !res.bypass {
		h = c.protect(h, res.resolver)
	}
	h = route{Handler: h, registration: registration}
	for _, pattern := range patterns {
		if err := handle(s.mux, pattern, h); err != nil {
			c.failf("%v", err)
			return
		}
	}
	if !p.fallback {
		s.routes = append(s.routes, registration)
	}
}

// protect refuses an unsafe cross-site request before h runs, answering
// through the route's own resolver. Deciding per matched route, rather than
// by bypass patterns, keeps a route's exemption from covering other routes
// its pattern overlaps.
func (c *core) protect(h http.Handler, rs *resolver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := c.csrf.Check(req); err != nil {
			track(w, rs).answer(req, &RequestError{Status: http.StatusForbidden, Err: fmt.Errorf("%w: %w", ErrCrossOrigin, err)})
			return
		}
		h.ServeHTTP(w, req)
	})
}

// handle registers pattern on mux. ServeMux.Handle reports an invalid or
// conflicting pattern only by panicking (net/http documentation of
// ServeMux.Handle); this turns that into an error.
func handle(mux *http.ServeMux, pattern string, h http.Handler) error {
	return catch(func() { mux.Handle(pattern, h) })
}

func catch(f func()) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%v", v)
		}
	}()
	f()
	return nil
}

// hasRoute reports whether req's path has a route for method, ignoring
// fallbacks.
func (c *core) hasRoute(req *http.Request, method string) bool {
	probe := *req
	probe.Method = method
	h, _ := c.served.mux.Handler(&probe)
	rt, ok := h.(route)
	return ok && rt.registration.Method != ""
}

// route marks the handlers the router registers, so a lookup can tell a
// matched route from ServeMux's own redirects and errors, which also report
// a pattern, and a route from a fallback.
type route struct {
	http.Handler
	registration Route
}

var routeMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

func (c *core) allowed(req *http.Request) []string {
	var out []string
	for _, m := range c.served.methods {
		if c.hasRoute(req, m) {
			out = append(out, m)
		}
	}
	return out
}

type resolved struct {
	resolver  *resolver
	codecs    *codec.Set
	produces  []string
	consumes  []string
	use       []Middleware
	maxBody   int64
	maxMemory int64
	spillAt   int
	bypass    bool
}

func (r *Router) resolve(own level) (resolved, error) {
	cfg := r.core.cfg
	res := resolved{codecs: cfg.Codecs, maxBody: cfg.MaxBody, maxMemory: cfg.MaxMemory, spillAt: cfg.SpillAt}
	var levels []level
	for x := r; x != nil; x = x.parent {
		levels = append(levels, x.level)
	}
	slices.Reverse(levels)
	levels = append(levels, own)
	m := r.core.root.mapping
	formats := cfg.ProblemFormats
	for _, l := range levels {
		m.domain = append(slices.Clone(l.mappers), m.domain...)
		m.refusals = append(slices.Clone(l.refusals), m.refusals...)
		if l.formats != nil {
			formats = l.formats
		}
		if l.codecs != nil {
			res.codecs = l.codecs
		}
		if l.produces != nil {
			res.produces = l.produces
		}
		if l.consumes != nil {
			res.consumes = l.consumes
		}
		if l.maxBody != 0 {
			res.maxBody = l.maxBody
		}
		if l.maxMemory != 0 {
			res.maxMemory = l.maxMemory
		}
		if l.spillAt != 0 {
			res.spillAt = l.spillAt
		}
		res.use = append(res.use, l.use...)
		res.bypass = l.bypass
	}
	rs, err := newResolver(m, formats, cfg.Annotate, cfg.OnError)
	if err != nil {
		return resolved{}, err
	}
	res.resolver = rs
	return res, nil
}

func (r *Router) full(p string) (string, error) {
	if (p == "" || p == "/") && r.prefix != "" {
		return r.core.base + r.prefix, nil
	}
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("route path %q must start with /", p)
	}
	full := r.core.base + r.prefix + p
	if strings.HasSuffix(full, "/") {
		full += "{$}"
	}
	return full, nil
}

// register records a route; callers have asked mutable first.
func (r *Router) register(method, p string, opts []Option, build func(res resolved, pattern string) (http.Handler, error)) {
	c := r.core
	if method == "" || strings.ContainsAny(method, " \t") {
		c.failf("invalid method %q", method)
		return
	}
	own, err := levelOf(opts, true)
	if err != nil {
		c.failf("%s %q: %v", method, p, err)
		return
	}
	c.routes = append(c.routes, pending{r: r, method: method, path: p, own: own, build: build})
}

// Get registers a GET (and HEAD) route. GET has no request body.
func (r *Router) Get[Out any](path string, e Endpoint[Empty, Out], opts ...Option) {
	registerEndpoint(r, http.MethodGet, path, e, opts)
}

// Delete registers a DELETE route. DELETE has no request body.
func (r *Router) Delete[Out any](path string, e Endpoint[Empty, Out], opts ...Option) {
	registerEndpoint(r, http.MethodDelete, path, e, opts)
}

// Post registers a POST route.
func (r *Router) Post[In, Out any](path string, e Endpoint[In, Out], opts ...Option) {
	registerEndpoint(r, http.MethodPost, path, e, opts)
}

// Put registers a PUT route.
func (r *Router) Put[In, Out any](path string, e Endpoint[In, Out], opts ...Option) {
	registerEndpoint(r, http.MethodPut, path, e, opts)
}

// Patch registers a PATCH route.
func (r *Router) Patch[In, Out any](path string, e Endpoint[In, Out], opts ...Option) {
	registerEndpoint(r, http.MethodPatch, path, e, opts)
}

// Handle registers a route served by a handler that writes the response
// itself, such as one calling http.ServeFile. An error it returns before
// writing is answered as a problem through the route's mappers; after
// writing, the connection is aborted. A panic is answered like an
// endpoint's. The writer it receives implements http.Flusher and
// http.Hijacker, and supports http.ResponseController; an error returned
// after a flush or hijack is reported to OnError as ErrEncodeAfterCommit
// and nothing more is written.
func (r *Router) Handle(method, path string, fn func(http.ResponseWriter, *http.Request) error, opts ...Option) {
	if !r.mutable(fmt.Sprintf("%s %q registered", method, path)) {
		return
	}
	if fn == nil {
		r.core.failf("%s %q: nil handler", method, path)
		return
	}
	r.handle(method, path, func(tw *trackingWriter, req *http.Request) error { return fn(tw, req) }, opts)
}

func (r *Router) handle(method, path string, fn func(*trackingWriter, *http.Request) error, opts []Option) {
	r.register(method, path, opts, func(res resolved, _ string) (http.Handler, error) {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			tw, body := requestStorage[trackingWriter](req)
			tw.begin(w, res.resolver)
			if body != nil {
				body.bind(w, req, res.maxBody)
			}
			tw.run(req, func() error { return fn(tw, req) })
		}), nil
	})
}

// Raw adapts a handler function that reports no errors for Handle. Pass an
// http.Handler as its method value, such as files.ServeHTTP. A nil fn gives
// nil, which registration reports.
func Raw(fn func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) error {
	if fn == nil {
		return nil
	}
	return func(w http.ResponseWriter, req *http.Request) error {
		fn(w, req)
		return nil
	}
}

var (
	// ErrNoRoute is the cause of the 404 that Fallback answers for a path
	// no route matches. RequestErrors mappers can match it to describe
	// that problem.
	ErrNoRoute = errors.New("h: no route")
	// ErrMethodNotAllowed is the cause of the 405 that Fallback answers for
	// a path whose routes serve other methods. RequestErrors mappers can
	// match it to describe that problem; Allow is sent while the status
	// stays 405.
	ErrMethodNotAllowed = errors.New("h: method not allowed")
)

// Fallback answers every request under the router's prefix that no route
// matches: 405 with Allow when the path has routes for other methods,
// otherwise 404, both as problems caused by ErrMethodNotAllowed and
// ErrNoRoute. Without Fallback, such requests get net/http's plain-text
// answers.
func (r *Router) Fallback() {
	c := r.core
	if !r.mutable("Fallback registered") {
		return
	}
	c.routes = append(c.routes, pending{r: r, method: "*", path: r.prefix + "/", fallback: true,
		build: func(res resolved, _ string) (http.Handler, error) {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if methods := c.allowed(req); len(methods) > 0 {
					track(w, res.resolver).answer(req, &RequestError{Status: http.StatusMethodNotAllowed, Err: ErrMethodNotAllowed}, methods...)
					return
				}
				track(w, res.resolver).answer(req, &RequestError{Status: http.StatusNotFound, Err: ErrNoRoute})
			}), nil
		}})
}

// trackingWriter owns whether the response has started through one recovery
// boundary. Boundaries nest, and middleware between them can write to an
// outer one, so httpresponse.Started decides for the whole response.
type trackingWriter struct {
	http.ResponseWriter
	// resolver answers a failure within the boundary.
	resolver *resolver
	// writeErr is the first error a write or flush to the client returned,
	// kept so a failure after the response started is told apart from the
	// connection's, whatever order the server cancels the request's
	// context in.
	writeErr error
	// inherited holds the representation fields (representationFields)
	// already set when the route was entered, by middleware outside it: a
	// problem restores those, since that middleware also shapes the problem's
	// body, as a compressing writer does.
	inherited []field
	httpresponse.State
}

type field struct {
	name   string
	values []string
}

func track(w http.ResponseWriter, rs *resolver) *trackingWriter {
	t := &trackingWriter{}
	t.begin(w, rs)
	return t
}

func (t *trackingWriter) begin(w http.ResponseWriter, rs *resolver) {
	t.ResponseWriter, t.resolver = w, rs
	h := t.Header()
	for _, k := range representationFields {
		if v, ok := h[k]; ok {
			t.inherited = append(t.inherited, field{k, slices.Clone(v)})
		}
	}
}

// WriteHeader sends the status. An informational status (1xx other than
// 101) leaves the response unstarted, since a final status may follow.
func (t *trackingWriter) WriteHeader(code int) {
	if httpresponse.Final(code) {
		t.Started = true
	}
	t.ResponseWriter.WriteHeader(code)
}

// answer reports err: as a problem while nothing was sent, otherwise by
// aborting the connection.
func (t *trackingWriter) answer(req *http.Request, err error, allowed ...string) {
	if httpresponse.Started(t) {
		t.abort(req, err)
	}
	rs := t.resolver
	p, canceled, report := rs.resolve(req, err)
	if len(allowed) > 0 && p.Status == http.StatusMethodNotAllowed {
		p.Header = p.Header.Clone()
		if p.Header == nil {
			p.Header = http.Header{}
		}
		p.Header.Set("Allow", strings.Join(allowed, ", "))
	}
	rs.observe(req, report, p)
	rs.write(t, req, p, canceled)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.Started = true
	n, err := t.ResponseWriter.Write(b)
	if err != nil && t.writeErr == nil {
		t.writeErr = err
	}
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// Flush sends buffered data, ignoring an error as http.Flusher requires;
// use http.ResponseController to see it.
func (t *trackingWriter) Flush() { _ = t.FlushError() } //nolint:errcheck // http.Flusher has no error result; FlushError reports it.

// FlushError treats transport failures as potentially committed.
func (t *trackingWriter) FlushError() error {
	err := http.NewResponseController(t.ResponseWriter).Flush()
	if httpresponse.FlushStarted(err) {
		t.Started = true
		if err != nil && t.writeErr == nil {
			t.writeErr = err
		}
	}
	return err
}

// Hijack takes over the connection; the response is then the handler's, so
// an error it returns afterwards is reported, never written.
func (t *trackingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(t.ResponseWriter).Hijack()
	if err == nil {
		t.Started = true
	}
	return conn, brw, err
}

// connectionLost reports whether err, a failure after the response
// started, is the connection's: the client went away. It is when err is the
// failed write or flush to the client, unless the server raised that error
// itself, or when err is the request's canceled context and the connection
// does not then report the server's write deadline, which over HTTP/2 resets
// the stream and cancels the context before any write fails. Any other
// failure, such as a panic, is not the connection's even if the context was
// canceled meanwhile.
func (t *trackingWriter) connectionLost(req *http.Request, err error) bool {
	if t.writeErr != nil && errors.Is(err, t.writeErr) {
		return !serverWriteError(t.writeErr)
	}
	if !errors.Is(err, context.Canceled) || !errors.Is(req.Context().Err(), context.Canceled) {
		return false
	}
	ferr := http.NewResponseController(t.ResponseWriter).Flush()
	return ferr == nil || !serverWriteError(ferr)
}

// serverWriteError reports whether a write to the client failed for a
// reason the server owns, not the client: its write deadline
// (http.Server.WriteTimeout), http.TimeoutHandler's deadline, a body longer
// than its Content-Length or not allowed for its status, or a write after
// a hijack.
func serverWriteError(err error) bool {
	for _, server := range []error{os.ErrDeadlineExceeded, http.ErrHandlerTimeout, http.ErrContentLength, http.ErrBodyNotAllowed, http.ErrHijacked} {
		if errors.Is(err, server) {
			return true
		}
	}
	return false
}

// abort reports a failure after the response started and cuts the
// connection, so the client sees a failed response rather than a short one
// that ends cleanly.
func (t *trackingWriter) abort(req *http.Request, err error) {
	if t.connectionLost(req, err) {
		err = fmt.Errorf("%w: %w", errConnectionLost, err)
	}
	t.resolver.observe(req, fmt.Errorf("%w: %w", ErrEncodeAfterCommit, err), problem.Problem{})
	httpresponse.Abort(t)
}

// run is a recovery boundary: it calls f and answers its error or panic.
func (t *trackingWriter) run(req *http.Request, f func() error) {
	if err := t.contain(f); err != nil {
		t.answer(req, err)
	}
}

// contain runs f and returns a panic it raises as a *PanicError, so run
// answers it outside the recovery and a panic while answering, such as one
// in OnError, reaches net/http. An abort that middleware recovered is
// raised again: the response is cut short and must not end cleanly.
func (t *trackingWriter) contain(f func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = panicError(v)
		}
		if err == nil && t.Aborted {
			panic(http.ErrAbortHandler)
		}
	}()
	return f()
}

// panicError turns a recovered value into a *PanicError, re-raising
// http.ErrAbortHandler, which net/http handles itself.
func panicError(v any) error {
	if _, ok := v.(observerPanic); ok {
		panic(v)
	}
	if v == http.ErrAbortHandler { //nolint:errorlint // net/http matches the recovered value by identity, not by wrapping.
		panic(v)
	}
	return &PanicError{Value: v, Stack: debug.Stack()}
}
