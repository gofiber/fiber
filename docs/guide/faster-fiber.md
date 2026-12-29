---
id: faster-fiber
title: ⚡ Make Fiber Faster
sidebar_position: 11
---

## Custom JSON Encoder/Decoder

Fiber defaults to the standard `encoding/json` for stability and reliability. If you need more speed, consider these libraries:

- [goccy/go-json](https://github.com/goccy/go-json)
- [bytedance/sonic](https://github.com/bytedance/sonic)
- [segmentio/encoding](https://github.com/segmentio/encoding)
- [minio/simdjson-go](https://github.com/minio/simdjson-go)

```go title="Example"
package main

import "github.com/gofiber/fiber/v3"
import "github.com/goccy/go-json"

func main() {
    app := fiber.New(fiber.Config{
        JSONEncoder: json.Marshal,
        JSONDecoder: json.Unmarshal,
    })

    // ...
}
```

### References

- [Set custom JSON encoder for client](../client/rest.md#setjsonmarshal)
- [Set custom JSON decoder for client](../client/rest.md#setjsonunmarshal)
- [Set custom JSON encoder for application](../api/fiber.md#jsonencoder)
- [Set custom JSON decoder for application](../api/fiber.md#jsondecoder)

## Alternative Regex Engines for `regex()` Constraints

Fiber route patterns still do not support general regex routes, but you can swap
the compiler used by `regex()` parameter constraints through
[`Config.RegexHandler`](../api/fiber.md#regexhandler). This lets you try
high-performance engines such as
[coregex](https://github.com/coregx/coregex) on the matching path.

### Configure `RegexHandler`

Set `RegexHandler` to the compile function you want Fiber to use for `regex()`
constraints.

```go title="Example"
package main

import (
    "github.com/coregx/coregex"
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New(fiber.Config{
        RegexHandler: coregex.MustCompile,
    })

    app.Get("/api/:id<regex(^\\d+$)>", func(c fiber.Ctx) error {
        return c.SendString("ID: " + c.Params("id"))
    })
}
```

You can also set it explicitly to the standard library default:

```go title="Example"
package main

import (
    "regexp"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New(fiber.Config{
        RegexHandler: regexp.MustCompile,
    })

    _ = app
}
```

### Notes

- `RegexHandler` only affects `regex()` parameter constraints
- `RegexHandler` must be a non-nil function of the form `func(string) T`, where
  `T` has a `MatchString(string) bool` method; `fiber.New` panics for any other
  shape, so `regexp.Compile`, which also returns an error, does not fit, and
  registering a route panics when the handler returns a nil matcher
- invalid patterns still panic during route registration because Fiber uses
  `MustCompile`-style semantics
- Fiber may invoke `RegexHandler` more than once per route while parsing raw and
  normalized route patterns during registration
- compiled matchers are reused across requests, so custom matchers must be safe
  for concurrent use

## Many Idle Keep-Alive Connections

Every open connection holds memory, even while it waits for its next request.
With a large number of mostly idle keep-alive connections, for example many
clients behind long-lived connection pools, that memory can outweigh the cost
of serving the requests themselves. [`ReduceMemoryUsage`](../api/fiber.md#reducememoryusage)
trades CPU for that memory.

```go title="Example"
package main

import (
    "time"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New(fiber.Config{
        ReduceMemoryUsage: true,
        ReadTimeout:       10 * time.Second,
        IdleTimeout:       60 * time.Second,
    })

    // ...
}
```

### What it changes

- While a connection waits for its next request, fasthttp returns the request
  context and the read buffer to their pools instead of keeping them on the
  connection, so an idle connection costs little more than the goroutine
  fasthttp runs for every connection.
  A connection over TLS, and any on Windows, does keep them once it has served a
  request, about 10 KB with the default `ReadBufferSize`. After one with many
  query parameters, cookies or header fields it is more, up to about 300 KB,
  since the lists they were read into are kept as well. fasthttp could free all
  of it only if it read request bodies itself, for which it reserves the length a
  client declares before any of the body has arrived. A shorter `IdleTimeout`
  closes such connections sooner.
- After each response, the write buffer goes back to its pool as well, and the
  request and response body buffers are not kept for the next request.

### What it costs

- One request at a time per connection: each request takes its read, write
  and body buffers from the pools again, so the extra CPU per request is small.
- Pipelined requests: each response is flushed on its own instead of several
  responses being written in one go, so the CPU per request grows a lot and the
  throughput drops. Leave it off for clients that pipeline.

### Notes

- With [`StreamRequestBody`](../api/fiber.md#streamrequestbody) enabled,
  fasthttp keeps the read buffer and the request context on the connection
  between requests, so an idle connection saves only part of the memory.
- A request keeps the memory of a body until it ends, also after a handler
  replaced or reset it, since a handler may still use what `c.Body()` returned.
  A large upload that is still the request's body can be freed before that, for
  example ahead of a long [SSE stream](../middleware/sse.md), with
  `c.Request().ReleaseBody(0)` followed by `c.Request().ResetBody()`, which frees
  a parsed multipart form.
- The goroutine per connection stays. To bound how long a keep-alive connection
  waits for its next request, set [`IdleTimeout`](../api/fiber.md#idletimeout).
  A new connection waits for its first request under
  [`ReadTimeout`](../api/fiber.md#readtimeout) instead, so set both to bound
  every idle connection; when both are zero, which is the default, idle
  connections are never closed by the server.
- The effect depends on the workload, so compare the memory and CPU usage of your
  application with the option on and off before keeping it.

## Related Performance Reading

- [Zero Allocation](../intro.md#zero-allocation): why `Ctx` values are reused across requests and how to copy them safely
- [Benchmarks](../extra/benchmarks.md): how Fiber compares to other frameworks
- [`fibertest.Benchmark`](../api/fibertest.md#benchmark): measure a request through your own app with `go test -bench`
