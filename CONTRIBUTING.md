# Contributing to h

This document is for contributors and coding agents changing the library.

## Check a change

Run the checks CI runs, from the repository root:

```sh
make check
```

It checks formatting and the module's dependencies, runs golangci-lint and nilaway, runs the tests with and without the race detector, then runs `go vet` and builds every package. The Makefile installs pinned versions of golangci-lint and nilaway into `bin/`.

The linter refuses `encoding/json`. Use `encoding/json/v2` and `encoding/json/jsontext` instead.

For performance changes, compare at least ten runs with `benchstat`. Measure the old and new code one after the other, on the same machine:

```sh
go test -run '^$' -bench . -count=10 . > new.txt
benchstat old.txt new.txt
```

`bench_test.go` compares the router with a hand-written handler doing the same work (`BenchmarkB1Adapter`).

## Find the code

| Package | Owns |
|---|---|
| `h` | router, endpoints, requests and responses, body reading, error resolution, CSRF and CORS; its production code imports neither `htest` nor `mw` |
| `problem` | the `Problem` value, mappers, wire formats, `Read` |
| `codec` | encoders, decoders and the negotiated `Set` |
| `mw` | request ID, access logging, response recording, timeout, admission and gzip middleware |
| `htest` | in-process test client; imports `testing`, so production code never imports it |
| `internal/media` | media type parsing and `Accept` negotiation (RFC 9110) |
| `internal/serverfield` | router-owned fields and merging Vary |
| `internal/httpresponse` | final status classification, and started and aborted state across response writers |

Within `h`, each file owns one capability:

- `router.go`: registration, building, `Handle`, `Fallback`
- `adapter.go`: one endpoint request
- `resolve.go`: errors to problems
- `body.go`: body limits and deadlines
- `spill.go`: buffered responses
- `stream.go`: `Seq`, `Stream`, `RawBody`
- `params.go` and `form.go`: path, query, header and form values
- `cors.go`: cross-origin resource sharing

Tests sit next to the capability they check. `contracts_test.go` holds regression tests from code review. `example_orders_test.go` is a complete worked example. `readme_examples_test.go` and `internal/examples/greet` hold the code shown in the README and the guide.

## Keep these rules

The library does not panic on a caller mistake. Registration records a setup error, and request-time mistakes become problems reported to `OnError`. The panics left are `http.ErrAbortHandler`, re-panics of it, and a panic in `OnError`, which crosses the recovery boundaries as `observerPanic` and leaves the handler with its original value. `http.ErrAbortHandler` is net/http's documented way to abort a started response.

Errors keep their context. Wrap with `%w`, and never swallow an error. A failure that cannot be answered goes to `OnError`.

Every router change goes through `Router.mutable`, so a change after `Handler` or `Routes` is reported, not lost.

`trackingWriter` owns whether a response has started. Each recovery boundary tracks writes through its own writer because middleware can replace the downstream writer. Spill and stream writers read that state directly. Middleware that forwards writes through a wrapper must implement `Unwrap() http.ResponseWriter` so inner recovery can detect outer writes. `trackingWriter.answer` decides between writing a problem and aborting. It is the only path for failures: endpoints, middleware errors and panics all end there.

The code shown in `README.md` and `docs/guide.md` lives in Go files. Each Go block follows an `<!-- example: NAME -->` marker. The block equals the region between `// README begin NAME` and `// README end` in a `.go` file, mostly `readme_examples_test.go`.

`TestREADMEGoBlocksMatchTheirRegions` fails on a difference, a missing region, or an unmarked block. To change a block, change the region, then copy it into each document that shows it. Mark a block that cannot compile, such as a signature, with `<!-- example: none -->`.

## Know the lifecycles

Each stateful value has one owner. Update this table when you add a state or a transition:

| Value | States | Owner |
|---|---|---|
| Router | registering, then built by the first `Handler` or `Routes` call | `core.served`, nil while registering |
| Group | usable, or broken by a bad prefix or option | `Router.broken` |
| Response | not started, then started by a final status, a body byte, a successful flush or a hijack; 1xx except 101 leaves it not started; a failure after that aborts it | `trackingWriter.Started` and `Aborted` |
| Connection | carrying the response, then failed by the first write or flush error | `trackingWriter.writeErr`, decided by `trackingWriter.connectionLost` |
| Route inventory | derived at installation, frozen with the mux | `served.routes` |
| Access recorder | no status, then first final status, with hijack tracked separately | `mw.Recorder` |
| Admission slot | available, occupied until handler exit, released on return or panic | each `mw.Limit` instance |
| Gzip writer | undecided, then identity or compressing, closed on normal completion | `mw.Gzip` reuses detached compressors only after successful close |
| Spill writer | buffering, then streaming past `SpillAt` or on flush | derived from the response's state |
| Stream writer | open while the stream's function runs, then closed | `StreamWriter.w`, nil when closed |
| Body reader | absent for `http.NoBody`, otherwise no deadline, or pending, armed on first read, cleared at EOF; a read error is kept | `bodyReader` |
| `Seq` | unconsumed, then consumed; a second range yields `ErrConsumed` | `seqState.used` |
| Query values | unparsed, then parsed once per request | `requestState.query`, nil until parsed |

A route with `h.Empty` input can still read `req.HTTP().Body`. Only `http.NoBody` skips the size limiter. A replacement stream from middleware is limited even if the request still has a zero content length. Body readers share the lifetime of the request. Outer middleware can read the body after the inner chain returns, so the writer used to set read deadlines must remain valid until those reads finish.

A failure after the response started is the connection's, and not `Failure.Hidden`, in two cases. Either it is the failed write or flush error and the server did not raise it, or it is the canceled request context with no write deadline behind it.
