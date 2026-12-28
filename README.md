# h

h is an HTTP router for Go. You write each handler as a typed function, and h does the HTTP work around it:

<!-- example: none -->

```go
func(ctx context.Context, req h.Request[In]) (h.Response[Out], error)
```

`In` is the request body and `Out` is the response body. h decodes the request, calls your function and encodes the result. When your function returns an error, h answers with a problem. By default, that is a JSON error body in the standard format of RFC 9457, or plain text for a client whose `Accept` header does not allow it.

## What it can do

| Task | What h provides |
|---|---|
| [Read bodies](docs/guide.md#read-forms-uploads-and-sequences) | JSON, plain text, forms, file uploads, raw bytes, and long sequences read one element at a time |
| [Read parameters](docs/guide.md#read-path-query-and-header-values) | typed path, query and header values, with all missing or malformed values reported together |
| [Write responses](docs/guide.md#stream-a-response) | [the media type the client accepts](docs/guide.md#set-limits-and-media-types), streamed JSON arrays, NDJSON (one JSON value per line) after you register its codec, and content types of your own |
| [Serve static files](docs/guide.md#serve-static-files) | directory indexes, byte ranges and conditional requests from an `fs.FS` |
| [Record request metrics](docs/guide.md#record-custom-metrics) | one callback per request with route, status, bytes, duration, abort and hijack information |
| [Answer errors](docs/guide.md#translate-errors-into-problems) | mappings from your Go errors to HTTP problems |
| [Protect routes](docs/guide.md#accept-requests-from-browsers) | protection against cross-site request forgery, on by default for every route, and CORS for the origins you trust |
| [Limit requests](docs/guide.md#set-limits-and-media-types) | limits on body size, form memory and response buffering |
| [Add middleware](docs/guide.md#add-middleware) | [access logs](docs/guide.md#choose-access-log-fields), [request IDs](docs/guide.md#add-request-ids), [timeouts](docs/guide.md#set-time-limits), [concurrency limits](docs/guide.md#limit-concurrent-work) and [gzip](docs/guide.md#compress-selected-responses), plus an adapter for standard `net/http` middleware |
| [Recover panics](docs/guide.md#recover-panics) | a 500 problem when an endpoint or registered middleware panics before the response starts |
| [Test](docs/guide.md#test-routes-and-endpoints) | an in-process test client in package `htest` |

## Install

h requires Go 1.27 or later, because its API uses generic methods. If you do not have a module yet, create one in an empty directory:

```sh
go mod init example.com/greet
```

Then add h to it:

```sh
go get github.com/jacoelho/h
```

## Run your first server

Save this program as `main.go`. It answers `GET /greet/{name}` with JSON:

<!-- example: greet -->

```go
// Command greet answers GET /greet/{name} with a JSON greeting.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jacoelho/h"
	"github.com/jacoelho/h/problem"
)

// Greeting is the body GET /greet/{name} answers with.
type Greeting struct {
	Message string `json:"message"`
}

// ErrUnknownName reports a name greet has no greeting for.
var ErrUnknownName = errors.New("unknown name")

func greet(_ context.Context, name string) (Greeting, error) {
	if name == "nobody" {
		return Greeting{}, ErrUnknownName
	}
	return Greeting{Message: "hello, " + name}, nil
}

func main() {
	r, err := h.New(h.Config{
		Errors: problem.Is(ErrUnknownName, problem.Problem{Status: http.StatusNotFound, Title: "Unknown name"}),
	})
	if err != nil {
		log.Fatal(err)
	}
	r.Get("/greet/{name}", h.Bind(func(p *h.Params, _ h.Empty) string {
		return p.Path("name", h.String)
	}, greet))

	handler, err := r.Handler()
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: "localhost:8080", Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
```

Start it with `go run .`, then call it from another terminal:

```console
$ curl -i localhost:8080/greet/ana
HTTP/1.1 200 OK
Content-Length: 24
Content-Type: application/json

{"message":"hello, ana"}

$ curl -i localhost:8080/greet/nobody
HTTP/1.1 404 Not Found
Content-Type: application/problem+json
Vary: Accept
Content-Length: 59

{"type":"about:blank","title":"Unknown name","status":404}
```

The program has three parts:

1. `greet` is a plain Go function. It does not depend on HTTP.
2. `h.Bind` connects `greet` to the route. Its first argument is a function that builds the input of `greet`. There, `p.Path` reads `name` from the path, and `h.Empty` means that the route reads no request body.
3. `problem.Is` tells h to answer `ErrUnknownName` with a 404.

`r.Handler()` returns a standard `http.Handler`. It also reports every mistake in your routes at once, such as a duplicate pattern, so stop the program when it returns an error.

## Build an API

The examples in this section come from an order service. `svc` is its domain code, and `Order`, `NewOrder` and `Query` are its own types. [`example_orders_test.go`](example_orders_test.go) shows a complete order service, and [`readme_examples_test.go`](readme_examples_test.go) holds the code around each example.

### Receive and return JSON

Use the full handler signature when you need the request or want to choose the response. This route reads a `NewOrder` and answers 201 with a `Location` header:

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

`h.Errors(OrderErrors)` sets how the group's errors become HTTP answers. [Turn errors into HTTP answers](#turn-errors-into-http-answers) defines `OrderErrors`. `req.Link` builds the new order's path for the `Location` header.

`r.Group` gives routes a shared prefix and shared options. Register routes with `Get`, `Post`, `Put`, `Patch` and `Delete`. Use `h.Empty` as `In` or `Out` when there is no body.

You often do not need the full signature:

- `h.Func(f)` turns `func(ctx, In) (Out, error)` into a handler when the input is the whole body.
- `h.Bind(bind, f)` does the same when the input also comes from path, query or header values.

### Read query parameters

Read all values inside one `Parse` call:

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

When a value is missing or malformed, return the error from `Parse`. h answers with a 400 problem that lists each value. A malformed path value gets a 404 instead.

### Turn errors into HTTP answers

A mapper is a value that turns your Go errors into problems. Write one mapper for each part of your application:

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

Attach the mapper to a group with `h.Errors(OrderErrors)`, as in the first example. To cover the whole router, set `Config.Errors`.

An error that no mapper knows is answered with 500, unless the request was cancelled or timed out. The client never sees the error's text. It goes to `Config.OnError`, so set that hook to log failures.

### Test your routes

Package `htest` sends requests to a router without opening a network port. See [Test routes and endpoints](docs/guide.md#test-routes-and-endpoints) for a complete test.

## Before you go to production

- **Set time limits.** h sets none of its own. Set `ReadHeaderTimeout` on your `http.Server`, and add `mw.Timeout` to give each request a deadline. See [Set time limits](docs/guide.md#set-time-limits).
- **Log failures.** Set `Config.OnError`. See [Annotate and log failures](docs/guide.md#annotate-and-log-failures).
- **Check the body limit.** Request bodies over 1 MiB are answered with 413 by default. Change this with `Config.MaxBody`, or with `h.MaxBody` on a group or route. See [Set limits and media types](docs/guide.md#set-limits-and-media-types).
- **Answer unknown paths with problems.** Call `r.Fallback()`. Without it, unmatched requests get net/http's plain-text answers. See [Mount under a base path](docs/guide.md#mount-under-a-base-path).
- **List your frontend's origin.** If a browser frontend on another origin calls your API, add that origin to `Config.TrustedOrigins`. See [Accept requests from browsers](docs/guide.md#accept-requests-from-browsers).

## Learn more

- [Guide](docs/guide.md): every feature, option and default in detail.
- [API reference](https://pkg.go.dev/github.com/jacoelho/h): every exported type and function.
- [Contributing](CONTRIBUTING.md): how to check a change and find your way in the code.
