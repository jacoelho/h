# h guide

This guide covers every feature of h in detail. To install h and run a first server, start with the [README](../README.md).

Many examples come from an order service. `svc` is its domain code, and `r` is the router that `h.New` returned. [`example_orders_test.go`](../example_orders_test.go) shows a complete order service, and [`readme_examples_test.go`](../readme_examples_test.go) holds the code around each example.

- [Write endpoints](#write-endpoints)
- [Read path, query and header values](#read-path-query-and-header-values)
- [Translate errors into problems](#translate-errors-into-problems)
- [Read forms, uploads and sequences](#read-forms-uploads-and-sequences)
- [Stream a response](#stream-a-response)
- [Write the response yourself](#write-the-response-yourself)
- [Set limits and media types](#set-limits-and-media-types)
- [Set time limits](#set-time-limits)
- [Accept requests from browsers](#accept-requests-from-browsers)
- [Add middleware](#add-middleware)
- [Annotate and log failures](#annotate-and-log-failures)
- [Mount under a base path](#mount-under-a-base-path)
- [Catch setup mistakes](#catch-setup-mistakes)
- [Test routes and endpoints](#test-routes-and-endpoints)

## Write endpoints

An endpoint has the type `h.Endpoint[In, Out]`. `In` is the request body, and `Out` is the response body. Use `h.Empty` for no body.

You can write an endpoint in three ways:

- A plain function with the full signature. Use it when you need the request or choose the response, such as `req.Link`, a 201 with `Location`, or a `Content-Disposition` field.
- `h.Func(f)`, which lifts `func(ctx, In) (Out, error)` when the input is the whole body.
- `h.Bind(bind, f)`, which lifts a domain function whose input you build from the body and the path, query and header values.

`h.Func` and `h.Bind` always answer 200, or 204 when `Out` is `h.Empty`.

Register endpoints with `Get`, `Delete`, `Post`, `Put` and `Patch`. `Get` and `Delete` take no body, so their `In` is `h.Empty`.

Group routes that share a prefix and options:

<!-- example: group -->

```go
orders := r.Group("/orders", h.Errors(OrderErrors))

orders.Post("/", func(ctx context.Context, req h.Request[NewOrder]) (h.Response[Order], error) {
	o, err := svc.Create(ctx, req.Body())
	if err != nil {
		return h.Response[Order]{}, err
	}
	return h.Created(req.Link("orders", string(o.ID)), o), nil
})
```

To share options without a prefix, use an empty one: `r.Group("", h.Errors(OrderErrors))`.

Responses are values: `h.OK`, `h.Created`, `h.Accepted`, `h.NoContent`, `h.NotModified` and `h.Status`. Add header fields with `WithHeader`.

The router owns `Content-Type`, `Content-Length` and the CORS fields. A response that sets one of them is answered with 500.

## Read path, query and header values

Read every value inside one `Parse` call. The call reports all missing or malformed values together:

<!-- example: parse -->

```go
orders.Get("/", func(ctx context.Context, req h.Request[h.Empty]) (h.Response[[]Order], error) {
	var q Query
	if err := req.Parse(func(p *h.Params) {
		q.Term = p.Query("q", h.String)                        // required
		q.Limit = p.QueryOr("limit", 20, h.Int64)              // default when absent
		q.After, _ = p.QueryOpt("after", h.Time(time.RFC3339)) // optional
	}); err != nil {
		return h.Response[[]Order]{}, err
	}
	found, err := svc.Search(ctx, q)
	return h.OK(found), err
})
```

The router answers that error with a 400 problem that lists each value under `invalid_params`. A path value that fails is answered with 404 instead, because the path then names no resource.

A parser is any `func(string) (T, error)`. The package provides `h.String`, `h.Int64`, `h.Time(layout)` and `h.OneOf(values...)`. Standard library functions with that signature, such as `time.ParseDuration`, `strconv.ParseBool` and `netip.ParseAddr`, work directly. `h.Optional(parse)` wraps any parser, as the next section describes.

### Read an empty value as absent

An empty value, as in `?after=`, is present and is passed to the parser. The parser decides what it means. An HTML form submitted with GET sends its blank fields this way.

To read an empty value as absent, wrap the parser with `h.Optional`. Use it with `QueryOr`, `HeaderOr` or `ValueOr` and a nil default:

<!-- example: optional-use -->

```go
after := p.QueryOr("after", nil, h.Optional(h.Time(time.RFC3339))) // nil when absent or empty
```

The result is a pointer, so nil differs from a value such as `0`. A non-nil default applies only when the value is absent.

The other methods still treat an empty value as present:

- `Query`, `Header` and `Value` accept an empty required value as nil.
- `QueryOpt`, `HeaderOpt` and `ValueOpt` report it as present.
- `QueryAll` and `Values` return a nil element for it.

Text needs no pointer, because `h.String` accepts an empty value. Use `cmp.Or` to give an absent or empty value a default:

<!-- example: text-default -->

```go
order := cmp.Or(p.QueryOr("sort", "", h.String), "name")
```

## Translate errors into problems

### Map domain errors

Give each business capability one `problem.Mapper`, and attach it to that capability's group:

<!-- example: order-errors -->

```go
var OrderErrors = problem.Map(
	problem.Is(ErrOrderNotFound, problem.Problem{
		Status: http.StatusNotFound,
		Type:   "https://example.com/probs/order-not-found",
		Title:  "Order not found",
	}),
	problem.Is(ErrOutOfStock, problem.Problem{
		Status: http.StatusConflict,
		Type:   "https://example.com/probs/out-of-stock",
		Title:  "Out of stock",
	}),
	problem.As(func(e *LimitError) problem.Problem {
		p := problem.Problem{Status: http.StatusTooManyRequests, Header: http.Header{}}
		p.Header.Set("Retry-After", "60")
		return p
	}),
)
```

Build mappers with these constructors:

- `problem.Is(target, p)` matches like `errors.Is`.
- `problem.As(f)` matches a typed error and builds the problem from it.
- `problem.Func(f)` wraps a hand-written `func(error) (Problem, bool)`.
- `problem.Map(...)` tries mappers in order.

The router tries the route's mappers first, then its groups' mappers, then `Config.Errors`.

A mapper with a fixed problem is checked when it is built. Assert that in the capability's own tests:

<!-- example: order-errors-test -->

```go
func TestOrderErrorsAreValid(t *testing.T) {
	if err := OrderErrors.Err(); err != nil {
		t.Fatal(err)
	}
}
```

A problem that `problem.As` or `problem.Func` computes is checked only at request time. If it is invalid, the router answers 500 and reports `h.ErrInvalidProblem`.

### Return a one-off problem

For an answer that no mapper needs to know, return `problem.Error(p)`:

<!-- example: out-of-stock -->

```go
if stock == 0 {
	return h.Response[Order]{}, problem.Error(problem.Problem{Status: http.StatusConflict, Title: "Out of stock"})
}
```

The router checks that the problem is valid, then sends it as it is. It does not consult mappers, even when the error is wrapped.

Wrap only problems your own code made. A problem built from another service's response is sent verbatim.

Inside a refusal, such as an error from a custom unmarshaler, the problem is sent only when its status is 4xx or the refusal's own. Otherwise the router's status stands, and `ErrInvalidProblem` is reported.

`problem.FromError` gets the problem back, for tests or middleware.

### Know what no mapper answers

- An error no mapper knows is answered with 500, unless the request's context has ended. Its text goes only to `Config.OnError`, never to the client.
- A panic in an endpoint or registered middleware is answered with 500 and reported as `h.ErrPanic`. Mappers never see it.
- An error that wraps the request's own context error is answered by the router, without mappers. An unmapped error is answered the same way once the context has ended.
- That answer is 503 when the request's deadline passed. It is 499, with no body, when the context was canceled. That usually means the client went away. Over HTTP/2, the server's `WriteTimeout` also cancels the context, so a 499 can hide a server timeout.

### Describe requests the router refuses

The router refuses some requests itself, with a `*h.RequestError`:

- 400, 408 or 413 for a malformed, slow or oversized body
- 415 for a `Content-Type` the route does not read
- 406 for an `Accept` it cannot satisfy
- 403 for a refused cross-origin request (`h.ErrCrossOrigin`)
- with `Fallback`, 404 (`h.ErrNoRoute`) and 405 (`h.ErrMethodNotAllowed`)
- with `Static`, 404 (`fs.ErrNotExist`) and 403 (`fs.ErrPermission`)

A path, query or header value that fails `Parse` is a `*h.ParamsError`. It is answered with 400, or with 404 for a path value. It wraps each parser's error, so a `RequestErrors` mapper can match one.

A parser that returns `problem.Error(p)` answers with `p`, such as a 404 naming the missing resource. When several parameters carry a problem, the first one asked for wins. A carried problem that is neither 4xx nor the router's own status is reported as `h.ErrInvalidProblem`, and the router's answer stands.

Refusals never reach `Errors` mappers, so a catch-all mapper cannot turn a 404 into a 500. Describe them with `Config.RequestErrors`, or with the `h.RequestErrors` option on a group or route. Both work like `Errors`.

A `RequestErrors` mapper may keep the refusal's status or answer any 4xx. For example, it may answer 422 for a body your clients consider invalid, or 400 for a malformed path value. Any other status is reported as `h.ErrInvalidProblem`, and the router's status stands.

The mapper is offered the refusal and what it wraps. So it can also match an error your own unmarshaler returned. Match these causes with `problem.As` or `problem.Is`:

| Refused body | Status | Wraps |
|---|---|---|
| malformed, read by a codec, including a `Seq` element | 400 | `*codec.DecodeError` |
| malformed form | 400 | the `net/url` or `mime/multipart` error |
| multipart `Content-Type` with malformed parameters | 400 | `mime.ErrInvalidMediaParameter` for a dangling parameter; a duplicate parameter or a missing boundary has no exported cause |
| over `MaxBody` | 413 | `*http.MaxBytesError` |
| multipart form too large to parse | 413 | `multipart.ErrMessageTooLarge` |
| arrives too slowly | 408 | `os.ErrDeadlineExceeded` |
| any other read failure | 400 | the server's error, which only `Status` tells apart |

For JSON values, the `*codec.DecodeError` wraps json/v2's `*json.SemanticError`, whose `JSONPointer` names the field, or a `*jsontext.SyntacticError`.

For a body that is too large or too slow, the mapper is offered the `*h.RequestError` and the cause inside it. It is never offered the decoder error around it.

List a `*codec.DecodeError` mapper before a `*h.RequestError` mapper, because a malformed body matches both:

<!-- example: refusal-problems -->

```go
var RefusalProblems = problem.Map(
	problem.As(func(e *codec.DecodeError) problem.Problem {
		p := problem.Problem{Status: http.StatusBadRequest, Title: "Malformed body"}
		if se, ok := errors.AsType[*json.SemanticError](e); ok && se.JSONPointer != "" {
			p.Extra = map[string]any{"pointer": string(se.JSONPointer)}
		}
		return p
	}),
	problem.As(func(e *h.RequestError) problem.Problem {
		p := problem.Problem{Status: e.Status}
		switch {
		case errors.Is(e, h.ErrNoRoute):
			p.Extra = map[string]any{"code": "no_route"}
		case e.Status == http.StatusRequestEntityTooLarge:
			p.Extra = map[string]any{"code": "body_too_large"}
		}
		return p
	}),
)
```

Pass the mapper as `Config.RequestErrors`:

<!-- example: refusal-config -->

```go
r, err := h.New(h.Config{RequestErrors: RefusalProblems})
```

### Choose the problem format

Problems are written as `application/problem+json` by default. The default list of formats is `problem.RFC9457`, then `problem.Text`.

To keep an error shape your clients already read, set `Config.ProblemFormats`, or use the `h.ProblemFormats` option on a group. Build the format with `problem.JSON(mediaType, shape)`.

A list you set replaces the default. The last format listed answers a client whose `Accept` matches none, as RFC 9110 allows. So `[]problem.Format{problem.RFC9457}` answers every client with JSON.

An `about:blank` problem without a title gets the status's reason phrase as its title. `Annotate`, the format and `OnError` receive that title.

`problem.Read` decodes a problem body, for clients and tests.

## Read forms, uploads and sequences

The type of `In` selects how the body is read:

| `In` | Body | Notes |
|---|---|---|
| a struct or other value | decoded by a codec chosen from `Content-Type` | JSON and `text/plain` by default |
| `h.Form` | `application/x-www-form-urlencoded` or `multipart/form-data` | read values with `req.Body().Parse`; temporary files are removed after the request |
| `h.RawBody` | the bytes as sent | the route must set `h.Consumes`; `"*/*"` accepts any valid `Content-Type`, or none |
| `h.Seq[T]` | a JSON array or NDJSON, read one element at a time | range over `req.Body().All()` |

This route stores an uploaded image of up to 10 MiB:

<!-- example: photos -->

```go
r.Post("/photos", func(ctx context.Context, req h.Request[h.RawBody]) (h.Response[h.Empty], error) {
	f, err := os.CreateTemp("", "photo-*")
	if err != nil {
		return h.Response[h.Empty]{}, err
	}
	_, err = io.Copy(f, req.Body().Reader())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return h.NoContent[h.Empty](), err
}, h.Consumes("image/*"), h.MaxBody(10<<20))
```

An endpoint taking `h.RawBody` or `h.Seq[T]` may keep reading the body after its response has started. For example, it may stream one output element per input element.

`MaxBody` bounds reading the body. A body that is malformed, too large or too slow is answered with 400, 413 or 408. The endpoint reads `h.RawBody` and `h.Seq[T]` itself, so for those that answer comes when the endpoint returns the read error.

A body sent without `Content-Type` is matched as `application/octet-stream`, as RFC 9110 allows. `RawBody.ContentType` still returns the empty string, so the endpoint can tell that the client named no type.

## Stream a response

Return `h.Seq[T]` to write a JSON array or NDJSON element by element. The router ranges over the source after the endpoint returns, so the source must honour its context:

<!-- example: export -->

```go
orders.Get("/export", func(ctx context.Context, _ h.Request[h.Empty]) (h.Response[h.Seq[Order]], error) {
	return h.OK(h.Items(svc.All(ctx))), nil
})
```

NDJSON is not in the default codec set. Register it with `codec.Set.Encodes` and `Decodes`.

Every route offers the codecs in `Config.Codecs`. To offer a media type on only some routes, give them their own set with `h.Codecs`.

This download is JSON-LD with object members in a fixed order. No other route answers JSON-LD:

<!-- example: jsonld -->

```go
ld := codec.NewSet()
if err := ld.Encodes(codec.JSON{Options: []json.Options{json.Deterministic(true)}}, "application/ld+json"); err != nil {
	log.Fatal(err)
}

r.Get("/orders.jsonld", func(ctx context.Context, _ h.Request[h.Empty]) (h.Response[h.Seq[Order]], error) {
	return h.OK(h.Items(svc.All(ctx))).
		WithHeader("Content-Disposition", `attachment; filename="orders.jsonld"`), nil
}, h.Codecs(ld))
```

Like any route whose body a codec writes, it answers 406 to an `Accept` its codecs cannot meet, such as `application/json`.

The file name here is fixed. For a name that comes from data, build the field with `mime.FormatMediaType("attachment", map[string]string{"filename": name})`. It quotes the name when needed. It writes a non-ASCII name percent-encoded, as `filename*` only.

Return `h.Stream` to write bytes in a content type of your own:

<!-- example: csv -->

```go
r.Get("/report.csv", func(ctx context.Context, _ h.Request[h.Empty]) (h.Response[h.Stream], error) {
	return h.OK(h.NewStream("text/csv", func(w *h.StreamWriter) error {
		_, err := io.WriteString(w, "id,item\n")
		return err
	})).WithHeader("Content-Disposition", `attachment; filename="report.csv"`), nil
})
```

Responses up to `SpillAt` bytes are buffered and sent with `Content-Length`. A write that crosses the threshold goes directly to the client after the buffered prefix. This bounds the payload the router buffers. A codec can allocate its own output. While the response is still buffered, an encoding error becomes a problem.

Once the response has started, an error aborts the connection. The client then sees a failed response, rather than a truncated one that looks complete.

## Serve static files

<!-- example: static -->

```go
r.Static("/assets", os.DirFS("public"))
```

`Static` registers a GET route with implicit HEAD. The prefix is relative to the router or group, including groups with wildcards. Use `/` for the whole subtree. Route options apply as they do for `Handle`, including `h.Use(mw.Gzip)`.

Pass an `fs.FS` with seekable files, such as an embedded directory selected with `fs.Sub`. Publish only a dedicated tree. Dotfiles are accessible and `os.DirFS` follows symlinks outside the tree. The caller owns the filesystem and must keep it open while serving.

Directory URLs end in a slash and serve `index.html`. A direct request for the index redirects to the directory. Missing files and directories without an index return 404. There are no directory listings. Encoded slashes anywhere in the request path return 404. Access denied by the filesystem gives 403. `http.ServeContent` handles ranges and conditional requests. It answers a range it cannot satisfy with a plain-text 416.

Files from `embed.FS` have no modification time, so their responses carry no `Last-Modified`. Set an `ETag` in middleware if clients should revalidate them without downloading them again.

A `Cache-Control` field that middleware sets before calling the next handler also goes out with 404 and other problems. Do not set a long `Cache-Control` lifetime for paths that may be missing, because caches can then keep the 404.

`Static` at `/` cannot be combined with `Fallback` on a group below it, because their patterns conflict and `Handler` returns a setup error. Serve the files under their own prefix instead. When a group has both `Static` at `/` and `Fallback`, the group's prefix without a final slash gets the fallback's 404. Without `Fallback`, it redirects to the directory.

## Write the response yourself

Use `Handle` when a handler writes the response itself. An error it returns before writing is answered as a problem. For example, to allow directory listings, mount the standard file server directly:

<!-- example: handle -->

```go
files := http.StripPrefix("/static", http.FileServerFS(os.DirFS("static")))
r.Handle("GET", "/static/{file...}", h.Raw(files.ServeHTTP))
```

`h.Raw` adapts a handler that returns no error. Pass it a plain function, or an `http.Handler`'s method value:

<!-- example: raw -->

```go
r.Handle("GET", "/healthz", h.Raw(func(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}))
r.Handle("PROPFIND", "/dav/{path...}", h.Raw(davHandler.ServeHTTP))
```

`http.FileServer` looks up the whole request path, base path included. Wrap it in `http.StripPrefix` with the mounted prefix before passing it.

## Set limits and media types

Options apply to a group or a single route. The closest setting wins:

| Option | Default | Effect |
|---|---|---|
| `h.MaxBody(n)` | `Config.MaxBody`, 1 MiB | request bodies larger than `n` bytes are answered with 413 |
| `h.MaxMemory(n)` | `Config.MaxMemory`, 1 MiB | multipart data held in memory; the rest goes to temporary files |
| `h.SpillAt(n)` | `Config.SpillAt`, 64 KiB | response bytes buffered before streaming |
| `h.Codecs(set)` | `Config.Codecs` | the codecs the scope negotiates between; sets are not merged |
| `h.Consumes(ranges...)` | every registered decoder | narrows the accepted `Content-Type`; others get 415 |
| `h.Produces(ranges...)` | every registered encoder | narrows what the route writes; an unmet `Accept` gets 406 |
| `h.Errors(m)` | none | adds a mapper for the errors endpoints return |
| `h.RequestErrors(m)` | none | adds a mapper for the requests the router refuses |
| `h.ProblemFormats(fs...)` | `Config.ProblemFormats` | formats for this scope's problems |
| `h.Use(mw...)` | none | middleware for this scope |

Routes negotiate between the codecs in `Config.Codecs`, unless `h.Codecs` gives a group or route its own. When `Config.Codecs` is nil, it is `codec.Default(codec.JSON{})`.

`codec.Default` reads `application/json` and every `application/*+json` type. So a JSON route also accepts an `application/ld+json` body. `h.Consumes("application/json")` narrows it.

To refuse JSON objects with members no field matches, pass `codec.Default(codec.JSON{RejectUnknownFields: true})`. The same codec writes responses, so its `Options` apply in both directions.

## Set time limits

h sets no time limits of its own. Your server and middleware decide them:

- `http.Server.ReadHeaderTimeout` bounds clients that send headers slowly.
- `mw.Timeout(d)` gives each request a context deadline. The endpoint sees it, and an error caused by it is answered with 503. When the server has no `ReadTimeout`, the deadline also bounds body reads, and a stalled body is answered with 408.
- `http.Server.ReadTimeout` caps reading the whole request. When it is set, it governs body reads instead of the request deadline. The router never lifts it.

For example, take a 30 s `ReadTimeout` and `mw.Timeout(5 * time.Second)`. A stalled upload is cut off at 30 s, while the endpoint's context still ends at 5 s.

To bound uploads by the per-request deadline, leave `ReadTimeout` unset. Rely on `ReadHeaderTimeout` for slow headers.

## Accept requests from browsers

`http.CrossOriginProtection` protects every route against cross-site request forgery. Non-browser clients are unaffected. A refused request is answered with a 403 problem through the route's own mappers.

To let a frontend on another origin call the API, list its origin. The same list drives CORS:

<!-- example: cors -->

```go
r, err := h.New(h.Config{
	TrustedOrigins: []string{"https://app.example.com"},
	CORS:           h.CORS{AllowCredentials: true},
})
```

The router never answers with `Access-Control-Allow-Origin: *`. It never names an origin you did not trust.

Some routes must be reachable from other sites, such as a single sign-on callback. Pass `h.InsecureAllowCrossOrigin()` to each such route. Passing it to a group is a setup mistake.

## Add middleware

Register middleware with `r.Use`, or with the `h.Use` option on a group or route. The first middleware passed to `Use` runs outermost. Registering middleware on a group also affects its previously registered routes.

There are two kinds:

- `h.Middleware` wraps an `http.Handler` and returns a function that can return an error, the shape `Handle` takes.
- Standard `net/http` middleware is `func(http.Handler) http.Handler`. Adapt it with `h.Std`.

Requests pass through the layers in this order. `Config.OnRequest` measures around all of them:

1. When `Config.TrustedOrigins` is set, CORS answers preflights.
2. Root middleware sees all other requests, including those that match no route.
3. After a match, cross-origin protection runs.
4. Group and route middleware run.

Middleware receives the router's writer. It supports `http.ResponseController`, but not `io.ReaderFrom` or `http.Pusher`, so a file served from middleware is copied without `sendfile`.

### Fail from middleware

Return the error:

<!-- example: middleware-error -->

```go
func RequireToken(next http.Handler) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, req *http.Request) error {
		if req.Header.Get("Authorization") == "" {
			return ErrNoToken
		}
		next.ServeHTTP(w, req)
		return nil
	}
}
```

The router answers it like an endpoint's error. It uses the mappers and problem formats of the scope the middleware is registered on. `Annotate` and `OnError` see the failure.

Choose the error by who decides the status:

- Return a domain error for an `Errors` mapper to translate.
- Return `&h.RequestError{Status: status, Err: err}` to refuse the request with a fixed status, which `RequestErrors` mappers can describe.

Middleware only returns its own errors. A failure inside `next` is answered before `next.ServeHTTP` returns, so outer middleware such as access logging sees the final status.

If the response has started, the router reports the error and aborts the response with `http.ErrAbortHandler`.

A problem drops these fields when the failing middleware set them itself: `Cache-Control`, `Content-Encoding`, `Content-Range` and `Content-Disposition`. It keeps the middleware's other fields, except `ETag` and `Last-Modified`.

A problem also drops an `ETag` or `Last-Modified` that outer middleware set with `Header().Set` or `Header().Add`. They identify a version of the resource, so a cache could keep serving the problem after the resource is available. The router cannot drop them when middleware in between gives the route a separate header map, as `http.TimeoutHandler` does. Set them inside such middleware.

To send `Cache-Control`, `ETag` or `Last-Modified` with the problem, set them in the problem's `Header`.

### Limit bodies that middleware reads

`Config.MaxBody` and `h.MaxBody` apply when the endpoint reads the body. To also limit what middleware reads, wrap the built handler with `http.MaxBytesHandler(handler, n)`.

When that read fails with an `*http.MaxBytesError`, return `&h.RequestError{Status: http.StatusRequestEntityTooLarge, Err: err}`. The bare error is answered with 500.

Do not register `http.MaxBytesHandler` with `Use`. net/http then cannot tell that the limit was hit, and may read up to 256 KB more before it answers.

### Choose access log fields

Select the fields to log, then build the middleware:

<!-- example: middleware -->

```go
access, err := mw.AccessLog(logger).Status().Bytes().Duration().Abnormal().Build()
if err != nil {
	log.Fatal(err)
}
r.Use(h.Std(access), h.Std(mw.Timeout(10*time.Second)))
```

`Build()` returns standard HTTP middleware, or an error when the logger is nil. An empty builder logs only the event and the logger's own attributes. Choose the minimum fields you need:

| Method | Logs |
|---|---|
| `Status()`, `Bytes()`, `Duration()` | the response's status, size and time |
| `Method()`, `Pattern()`, `Path()` | the request's method, registered pattern and path |
| `Query("page", "sort")` | all decoded values of the named parameters, under `query`; names match exactly |
| `RequestID()` | the ID stored by `mw.RequestID`, which must be installed before access logging |
| `Abnormal()` | `abnormal=true` when a panic unwinds through the logger, such as one after the response started; a panic that h answers with a 500 is logged as a normal 500 |
| `Hijacked()` | whether the connection was hijacked |

The middleware never adds a raw query string, headers or body.

Each selection returns a new builder and leaves the one it was called on unchanged. So you can extend a shared selection for one group.

The default level is info. Set another with `.Level(slog.LevelDebug)`, or pass a `*slog.LevelVar` to change it while serving.

#### Protect personal data

Paths, query values and client-supplied request IDs can contain personal data or secrets. Prefer a registered pattern for grouping requests. Check how other handlers set `req.Pattern` and what your logger adds from context.

#### Add request IDs

`mw.RequestID("X-Request-Id")` accepts an incoming ID of up to 128 bytes or generates one. It stores the ID in context and echoes it.

#### Know what the log can miss

- **Patterns at entry:** root middleware sees the matched pattern, including a fallback, before calling the next handler. A redirect or miss has no matched route at entry.
- **Patterns of redirects:** access logging reads the pattern at exit, after the mux may have updated it. It misses the pattern of a redirect when middleware inside it replaces the request, as `mw.Timeout`, `mw.RequestID` and `mw.Limit` do.
- **CONNECT:** only method-qualified patterns are logged, because the mux can put a literal redirect path in that field.
- **CORS preflights:** when `Config.TrustedOrigins` is set, they do not reach `r.Use`. To log them, wrap the built handler with `access(handler)` instead. A preflight has no route match. Keep authentication inside the router.
- **Status:** when a panic unwinds before a final status was visible, the log reports status zero. On a normal return with no writes it reports 200, except after hijack or a failed transport flush.

### Record custom metrics

Set `Config.OnRequest` to a `func(h.RequestStats)` to receive one measurement per request, including preflights and aborts. The callback runs synchronously on the serving goroutine. It must support concurrent calls, return promptly and never panic. The [runnable example](../example_metrics_test.go) uses atomic counters and fixed latency buckets. The application owns aggregation and export.

- `Route` is the explicit registration matched before root middleware, even if middleware rejects or rewrites the request. Implicit HEAD shares GET. Misses, fallbacks, automatic redirects and preflights answered by CORS share the zero route. Use `Routes()` and this extra bucket to bound the number of counters.
- `Status` includes the implicit 200 on normal return. It is zero if no final status is known after an abort, hijack or failed transport flush.
- `Bytes` counts body bytes accepted by the outer writer after compression. It does not measure delivery to the client. For HEAD it includes the body that net/http discards.
- `Duration` includes middleware and excludes the callback. `Abnormal` means the handler did not return normally. A recovered panic answered with a 500 counts as a normal return. `Hijacked` records successful connection takeover.

For measurements at a particular middleware boundary, use the recorder.

Wrap the writer with `rec := mw.Record(w)` and pass it to `next.ServeHTTP(rec, req)`. Then read `rec.Status()`, `rec.Bytes()` and `rec.Hijacked()`.

An unsupported flush leaves the status unchanged. A transport failure can occur after headers have been committed. If the final status was unknown then, it stays unknown, including for access logging. The router aborts if asked to answer an error after such a flush. Use `http.ResponseController` to check flush and hijack support. The recorder always implements both interfaces.

A recorder sees only writes through it. Place it outside compression to count compressed bytes. It cannot observe a status sent directly on a hijacked socket.

### Recover panics

Do not add recovery middleware: the router already recovers. It covers endpoints, `Handle` and registered middleware running on the request goroutine.

- Before a final response, a panic produces a 500 problem.
- After a final status, write, flush that may have committed headers, or hijack, the router reports the panic and aborts the response.
- A deliberate `http.ErrAbortHandler` passes through unchanged.

`OnError` receives the panic and stack through `*h.PanicError`. The router recovers around each middleware and each handler. So `OnError` gets the request that middleware or handler received, including context added by outer middleware. The problem formats are those of its scope.

An abort the router started continues even when middleware recovers it, provided writers wrapped by middleware implement `Unwrap`. Wrappers outside the built handler own their own recovery.

A panic in `OnError` itself reaches the server with its original value. Middleware that recovers it on the way sees an internal wrapper type.

### Limit concurrent work

Create a limiter and attach it to the routes that share its capacity:

<!-- example: limit -->

```go
limit, err := mw.Limit(32)
if err != nil {
	log.Fatal(err)
}
reports := r.Group("/reports", h.Use(limit))
```

At capacity, the limiter refuses a request immediately with 503. There is no queue or retry. A nonpositive limit is an error.

Every use of the same limiter shares capacity, including across routes. Use separate limiters for independent budgets.

A request takes one slot, even when the limiter is on both a group and its route. Requests that its handler serves in process with the same context share that slot. The slot stays occupied until the handler exits, including during streaming or after cancellation.

The refusal is a `*h.RequestError` that wraps `mw.ErrLimit`. A `RequestErrors` mapper can describe it, for example with `Retry-After`. A mapper that answers every refusal with one 4xx status replaces this 503 too.

`OnError` sees every refusal, so an overload can flood the error log. To leave refusals to the access log, return early from `OnError` when `errors.Is(f.Err, mw.ErrLimit) && !f.Hidden()`. The second check keeps a broken mapper visible.

### Compress selected responses

Use `h.Use(mw.Gzip)` on routes that benefit from compression. It compresses text, JSON, NDJSON, XML and JavaScript when the client's `Accept-Encoding` prefers gzip. A higher identity weight wins, whether it is named or comes from `*`.

Do not use it on these responses:

- Responses that mix secrets with client-controlled text.
- Downloads that clients resume by `Last-Modified`. A range is served uncompressed, so it does not continue a compressed download.

There is no minimum size, so very small bodies can grow.

Set the content type before the first status or write. A response without one is not compressed. Flushing before a status or body selects identity, which means no compression. Later flushes drain the compressor first.

The middleware changes and skips responses as follows:

- It adds `Vary: Accept-Encoding`, and removes the original length and digests when compressing.
- It skips existing encodings, strong ETags, ranges, upgrades and no-transform responses.
- A HEAD response carries the same gzip headers as GET, without a length.
- Hijacking fails once compression has started.

Normal completion closes the gzip stream. A panic leaves it incomplete. A failed close, or a body that does not match the handler's `Content-Length`, aborts the response.

## Annotate and log failures

Every problem the router answers is described by an `h.Failure`. It holds the `Request`, the `Err` that caused the problem, and the `Problem` the client is sent. Two hooks receive it: `Config.Annotate` and `Config.OnError`. `OnError` is the place to log errors. The access log records requests, and a request ID connects the two.

`Config.Annotate` adds request data to every problem. That includes the problems the router raises itself, such as a 404 or a malformed body. It runs after the mappers, so the mappers stay functions of the error alone. It must keep the status.

`Problem.With` adds a member without changing a map another problem shares:

<!-- example: annotate -->

```go
Annotate: func(f h.Failure) problem.Problem {
	if id, ok := mw.RequestIDFrom(f.Request.Context()); ok {
		return f.Problem.With("request_id", id)
	}
	return f.Problem
},
```

`Config.OnError` observes every failure and gets its own copy of the problem. An error found after the response was sent arrives with the zero `Problem`. Failing to remove multipart temporary files or to close a static file is one such error.

Most failures are refusals and mapped domain errors that need no log entry. Log the ones answered with a 5xx status. Also log the ones `f.Hidden()` reports, whose status does not show them, such as a panic or a stream that failed after it started:

<!-- example: onerror -->

```go
OnError: func(f h.Failure) {
	if f.Problem.Status < http.StatusInternalServerError && !f.Hidden() {
		return
	}
	logger.ErrorContext(f.Request.Context(), "request failed", "status", f.Problem.Status, "err", f.Err)
},
```

`OnError` must not write to the response or panic.

## Mount under a base path

Set `Config.BasePath` to serve under a prefix. Routes, groups and `req.Link` are relative to it. Mount the handler in an outer mux with `r.Mount()`:

<!-- example: mount -->

```go
mux := http.NewServeMux()
mux.Handle(r.Mount(), handler) // "/shop/" for BasePath "/shop"
```

Call `r.Fallback()` to answer unmatched paths under the router with problems. A path that has routes for other methods gets 405 with `Allow`. Any other path gets 404. Without `Fallback`, those requests get net/http's plain-text answers.

### Serve a single-page app

To serve a single-page app under the same base path as the API, register it as a catch-all route. The mux picks the most specific pattern, so API routes still win:

<!-- example: single-page-app -->

```go
r.Get("/api/orders", listOrders)
r.Handle("GET", "/{path...}", h.Raw(app.ServeHTTP)) // every other GET, such as /shop/recipes/42
```

The catch-all also answers unknown API paths. A GET gets the app, and other methods get 405. To answer those with 404, serve the app under its own prefix, such as `/app/{path...}`.

## Catch setup mistakes

Registration never panics. The router collects every mistake, and `r.Handler()` returns them all at once, each wrapping `h.ErrSetup`.

Mistakes include a duplicate pattern, a type no codec can read or write, an invalid option, and a change made after `Handler` or `Routes`. `h.New` returns configuration errors directly.

Build the handler once at startup, and stop when it returns an error:

<!-- example: handler -->

```go
handler, err := r.Handler()
if err != nil {
	log.Fatal(err) // lists every mistake with its route
}
```

### Inspect routes

Call `routes, err := r.Routes()` after registration. The first call to either `Routes` or `Handler` builds and freezes the router. Both return the same setup errors. Failed builds expose no partial inventory.

`Routes` returns a copy in registration order for the whole router, even when called on a group. Each `h.Route` contains the explicit `Method` and the full `Pattern`, including the base, group prefix and any exact trailing slash marker `{$}`. Fallbacks and implicit HEAD matches are omitted. Explicit HEAD registrations are included.

## Test routes and endpoints

Package `htest` sends requests to a router in process. `htest.New` fails the test when the router has setup mistakes. Paths are relative to the base path:

<!-- example: create-order-test -->

```go
func TestCreateOrder(t *testing.T) {
	var errs htest.Errors
	r, err := h.New(h.Config{BasePath: "/shop", OnError: errs.OnError})
	if err != nil {
		t.Fatal(err)
	}
	RegisterOrders(r, svc)
	c := htest.New(t, r)

	o := c.Do("POST", "/orders", NewOrder{Item: "tea"}).Expect(t, http.StatusCreated).JSON[Order](t)
	if o.Item != "tea" {
		t.Fatalf("created %+v", o)
	}

	p := c.Do("GET", "/orders?limit=x", nil).Expect(t, http.StatusBadRequest).Problem(t)
	if p.Title != "Bad Request" {
		t.Fatalf("problem %+v", p)
	}
	if len(errs.All()) != 1 {
		t.Fatalf("OnError calls: %+v", errs.All())
	}
}
```

- `Do` sends a struct as JSON, and a string, `[]byte` or `io.Reader` as is.
- `Response.JSON[T]` decodes strictly.
- `Response.Problem` fails unless the body is an `application/problem+json` problem. For a custom problem format, decode the body with `Response.JSON[T]` and your error type.
- `htest.Errors` records each `h.Failure` passed to `OnError`.
- `Response.Aborted` is set when the router aborts a response that failed after it started.
- `Send` sends a request you built yourself. Use `httptest.NewServer` when you need a real connection.

To call an endpoint without a router, build its request with `h.NewRequest`, `h.NewFormRequest` or `h.NewRawBody`. Run a `Stream` with `Stream.WriteTo`.
