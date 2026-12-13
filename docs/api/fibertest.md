---
id: fibertest
title: 🧪 Fibertest
description: The fibertest package measures a request through a Fiber app in a Go benchmark.
sidebar_position: 11
---

The `fibertest` package helps measure a Fiber app in Go's tests, as `net/http/httptest` helps test a `net/http` handler. It is a package of its own, so an app built with Fiber does not link Go's `testing` package.

```go
import "github.com/gofiber/fiber/v3/fibertest"
```

## Benchmark

`Benchmark` measures a request through an app in a Go benchmark. Call it once in a benchmark function, with a request built as for [`app.Test`](./app.md#test): it runs the iterations, keeps its own setup and teardown off the timer and reports allocations. It returns the response to the last iteration, as `app.Test` returns one, so the benchmark can check that it measured the response it meant to.

```go title="Signature"
func Benchmark(b *testing.B, app *fiber.App, req *http.Request, config ...BenchmarkConfig) *http.Response
```

```go title="hello_test.go"
package main

import (
    "net/http/httptest"
    "testing"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/fibertest"
)

func BenchmarkHello(b *testing.B) {
    app := fiber.New()
    app.Get("/hello", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    resp := fibertest.Benchmark(b, app, httptest.NewRequest(fiber.MethodGet, "/hello", nil))
    if resp.StatusCode != fiber.StatusOK {
        b.Fatalf("status = %d", resp.StatusCode)
    }
}
```

Run it with `go test -bench Hello`. By default every iteration sends the request over a kept-alive in-memory connection, which the app serves with [`ServeConn`](./app.md#serveconn), so it takes the path a request takes through a running server: fasthttp parses the request, the app routes it and runs its handlers, and the response is written and read back. Set `HandlerOnly` to measure the app alone: a copy of the parsed request is passed straight to the app's [`Handler`](./app.md#handler) on a reused request context, which leaves out parsing the request, the server's limits such as `BodyLimit`, and writing the response.

| Property    | Type   | Description                                                                                                                                              | Default |
|:------------|:-------|:---------------------------------------------------------------------------------------------------------------------------------------------------------|:--------|
| HandlerOnly | `bool` | Pass a copy of the parsed request straight to the app's handler on a reused request context instead of sending it over an in-memory connection.         | `false` |
| Parallel    | `bool` | Run the iterations with `b.RunParallel`, each goroutine on its own connection, or on its own request context with `HandlerOnly`.                         | `false` |

```go title="Handler only, in parallel"
fibertest.Benchmark(b, app, req, fibertest.BenchmarkConfig{HandlerOnly: true, Parallel: true})
```

- The request is prepared as `app.Test` prepares it: a body of unknown length is read once and sent with its measured `Content-Length` on every iteration, a chunked request is sent chunked, and an `https://` target is served as a TLS connection.
- `Benchmark` serves the app with `ServeConn`, which prepares it the way `app.Test` does. It runs neither the [`OnListen`](./hooks.md#onlisten) hooks nor the startup message, it can run while the app serves on a listener, and once it returns the app can serve, be tested and shut down as before.
- A response that closes the connection, such as the response to a `Connection: close` request or any response of an app with `DisableKeepalive`, makes the next iteration dial again, on the timer, and a connection the server closes after [`IdleTimeout`](./fiber.md#idletimeout) is replaced. `ServeConn` prepares the app for each new connection, as `app.Test` does for each request, so such an iteration also measures that preparation: about a microsecond or two for a hello-world app, and no more for an app with many routes, which are built once, before the first iteration.
- `Benchmark` runs `b.Loop` or `b.RunParallel` itself, so call it once per benchmark function and use `b.Run` to measure several requests. With `Parallel`, it returns the last response of one of the goroutines.
- With `Parallel`, the connections, or with `HandlerOnly` the request contexts, of GOMAXPROCS goroutines are set up before the timer starts. When `b.SetParallelism` starts more goroutines than that, each extra one sets up its own on the timer, once.
- An iteration fails, and stops the benchmark with `b.Fatal`, in two cases. In the first, the app closes the connection without a response, as [`Drop`](./ctx.md#drop) does, or sends a response that cannot be read, such as one whose header is larger than 64 KiB; a request the server did not read, because it closed the kept-alive connection between iterations, is tried once more on a new connection first. In the second, the handler leaves its goroutine, as `b.Fatal` or a failed `require` in a handler does, which reports `fiber.ErrHandlerExited`. With `HandlerOnly` no connection is involved, so `Drop` does not fail the benchmark.
- Go's `-timeout` flag does not apply to benchmarks, so a handler that never answers blocks the benchmark until the run is interrupted.
- With `HandlerOnly`, every iteration starts a new request on the reused context, with its own ID and start time and the response defaults, the `Server` header among them, as the server starts one for every request it reads. Reading the clock for the start time costs each iteration a few tens of nanoseconds, as it costs the server each request; fasthttp draws the ID from a counter all goroutines share, which slows `Parallel` on many cores.
- With `HandlerOnly`, a body the handler streams, for example with `SendStreamWriter`, is not read during the iterations, so producing it is not measured.
- With `HandlerOnly`, a handler that answers with fasthttp's timeout response, as the [timeout middleware](../middleware/timeout.md) does, returns that response, and the next iteration gets a new request context, as the server gives the next request one, because the handler it gave up on may still use the old one. A route that wraps the request context in `fasthttp.TimeoutHandler` itself is the exception: fasthttp releases such a context, closing an `io.Closer` stored in its locals, only from its own server, so a handler-only run leaves it to the garbage collector with the closer open.
