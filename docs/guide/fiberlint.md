---
id: fiberlint
title: 🔍 Find Request Data That Outlives Its Handler
sidebar_position: 13
---

Fiber reuses the context of a request, and the buffers behind the values it returns, as soon as the handler returns (see [Zero Allocation](../intro.md#zero-allocation)). A value kept past that point silently becomes another request's. `fiberlint` finds those values before they reach production: it is a `go vet` tool built on the [`requestlife`](https://pkg.go.dev/github.com/gofiber/fiber/v3/analyzer/requestlife) analyzer.

## Usage

Install it and run it through `go vet`, which also checks test files:

```bash
go install github.com/gofiber/fiber/v3/cmd/fiberlint@latest
go vet -vettool=$(which fiberlint) ./...
```

It also runs on its own; `-test=false` leaves test files out:

```bash
fiberlint ./...
fiberlint -test=false ./...
```

The analyzer is exported as `requestlife.Analyzer`, so it plugs into any driver built on [`golang.org/x/tools/go/analysis`](https://pkg.go.dev/golang.org/x/tools/go/analysis), such as a `multichecker` of your own.

## What it reports

A handler is any function with a parameter of type `fiber.Ctx`, `fiber.Req`, `fiber.Res`, `*fasthttp.RequestCtx` or a context made for [`NewWithCustomCtx`](../api/app.md#newwithcustomctx), so every handler shape Fiber accepts is covered. In a handler and the closures it declares, the analyzer follows the values that view the request: the results of `c.Get`, `c.Params`, `c.Query`, `c.Body`, `c.Cookies`, `c.Path` and their kin, of `fiber.Params`, `fiber.Query` and `fiber.GetReqHeader` with `string` or `[]byte`, and the request context itself. It follows them through slicing, indexing, ranging, fields, conversions that do not copy, local variables and structs, captured variables and the functions that return a view of their argument, such as `strings.TrimSpace` and `strings.Split`.

It reports where such a value escapes:

- a goroutine that captures it or receives it as an argument;
- a package-level variable, or a field, element or map entry reachable from one;
- a variable shared across requests, such as a map a middleware constructor created;
- a send on a channel the handler did not create;
- a closure passed to `time.AfterFunc`;
- a call to a function that always keeps its parameter in one of these ways, in your package or another.

```go
var seen = map[string]int{}

func handler(c fiber.Ctx) error {
    seen[c.Get("X-Request-Id")]++ // request data from c.Get escapes the handler through a package-level variable
    return nil
}
```

The diagnostic sits where the value escapes, and its related information points at the call that read it. Copy the value first, with `utils.CopyString`, `strings.Clone`, `bytes.Clone` or a `string([]byte)` conversion, and the report goes away.

## Silencing an intentional escape

A handler that passes its context to `Abandon` or `ScheduleReclaim`, directly or through a function of its package, may start goroutines with it, as the [timeout](../middleware/timeout.md) middleware does. For any other escape you made safe on purpose, put a comment on the line of the diagnostic or the line above it. The reason is required: a marker without one is reported and silences nothing.

```go
//fiberlint:ignore requestlife: the goroutine is joined before the handler returns
go func() { process(c.Params("id")); wg.Done() }()
```

## Limitations

The analyzer reports only what it can prove, so it misses some escapes:

- A call it knows nothing about stops the trail. Forwarding a header into a gRPC client's metadata, the case in the [FAQ](../extra/faq.md#panic-id-evictcount-hpack-grpc), goes through such calls and is not reported.
- It does not follow values through interface method calls, function values, or a function that returns its parameter.
- A function's parameter counts as kept only when every call of the function that returns keeps it: a function that keeps its parameter on one branch, or in a closure it returns, is not reported.
- It does not track values stored into memory a parameter points to.
- It cannot see [`Immutable`](../api/fiber.md#immutable). With it set, the values are copies and the reports about them do not apply; the request context itself is reused either way.
- IP and IPs are not tracked: they view a header only when `ProxyHeader` is configured.

It can also report an escape that does not happen: a goroutine the handler waits for before it returns is still reported, because proving that the wait runs on every path is beyond it. Silence that case with the comment above.
