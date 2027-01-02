---
id: handler-types
title: Handler types
---

Fiber's adapter converts a variety of handler shapes into native `func(fiber.Ctx) error` callbacks. The 17 supported shapes are grouped below; any other signature, and a `nil` handler, makes registering the route panic. This lets you mix Fiber-style handlers with Express-style callbacks and even reuse `net/http` or `fasthttp` functions.

### Fiber-native handlers (cases 1-2)

- Case 1: `fiber.Handler`, the canonical `func(fiber.Ctx) error` form.
- Case 2: `func(fiber.Ctx)`. Fiber runs the function and treats it as if it returned `nil`.

### Express-style request handlers (cases 3-12)

- Case 3: `func(fiber.Req, fiber.Res) error`
- Case 4: `func(fiber.Req, fiber.Res)`
- Case 5: `func(fiber.Req, fiber.Res, func() error) error`
- Case 6: `func(fiber.Req, fiber.Res, func() error)`
- Case 7: `func(fiber.Req, fiber.Res, func()) error`
- Case 8: `func(fiber.Req, fiber.Res, func())`
- Case 9: `func(fiber.Req, fiber.Res, func(error))`
- Case 10: `func(fiber.Req, fiber.Res, func(error)) error`
- Case 11: `func(fiber.Req, fiber.Res, func(error) error)`
- Case 12: `func(fiber.Req, fiber.Res, func(error) error) error`

The adapter injects a `next` callback when your signature accepts one. Fiber propagates downstream errors from `c.Next()` back through the wrapper, so returning those errors remains optional. If you never call the injected `next` function, the handler chain stops, matching Express semantics.

When you accept `next` callbacks that take an `error`, calling `next(nil)` continues the chain and passing a non-nil error short-circuits with that error. If the handler itself returns an error, Fiber prioritizes that value over any recorded `next` error.

Fiber has no Express-style four-argument error handler (`func(err, req, res, next)`); a non-nil error propagates to the app's central `ErrorHandler` instead.

### net/http handlers (cases 13-15)

- Case 13: `http.HandlerFunc`
- Case 14: `http.Handler`
- Case 15: `func(http.ResponseWriter, *http.Request)`

:::caution Compatibility overhead
Fiber adapts these handlers through `fasthttpadaptor`. They do not receive `fiber.Ctx`, cannot call `c.Next()`, and therefore always terminate the handler chain. The compatibility layer also adds more overhead than running a native Fiber handler, so prefer the other forms when possible.
:::

These handlers get the same routed-path handling as `adaptor.HTTPHandler`: they are given the path the router matched, `c.Path()`, followed by the query, not the request line as it arrived, so `/a/../admin/x` reaches them as `/admin/x`, after the middleware on `/admin` has run. A routed path that `net/http` would read as another one, such as `/admin%2Fx`, `//admin/x` or `/public/..%2Fadmin/x`, is answered with `404 Not Found`, and so is a path spelled other than `net/http` would write it back, such as `/R%26D/x` for `/R&D/x`. A path whose `%` begins no escape, such as `/100%/x`, is answered with `400 Bad Request`, as `net/http`'s own server answers it (see [the adaptor notes](../../middleware/adaptor.md#notes-and-limitations)).

They read the params of their route with `r.PathValue`, decoded once as `net/http` decodes them, and its path as `r.Pattern`. `r.Context()` answers with `c.Locals` as they were when the handler started, then with the values of `c.Context()`, and ends when the handler returns, or before that when Fiber's own server shuts down, not with `c.Context()`. A panic is recovered, as `net/http`'s server recovers one, and answered by the error handler, with `500 Internal Server Error` by default or the status of a `*fiber.Error` the handler panicked with (see [the adaptor notes](../../middleware/adaptor.md#notes-and-limitations)).

### fasthttp handlers (cases 16-17)

- Case 16: `fasthttp.RequestHandler`, the named fasthttp type; a plain `func(*fasthttp.RequestCtx)` has to be converted to it first.
- Case 17: `func(*fasthttp.RequestCtx) error`

fasthttp handlers run with full access to the underlying `fasthttp.RequestCtx`. They are expected to manage the response directly. Fiber will propagate any error returned by the `func(*fasthttp.RequestCtx) error` variant but otherwise does not inspect the context state.

The one exception is a handler that answered with a timeout response of its own (`fasthttp.TimeoutHandler`, `ctx.TimeoutError`) and may still run on the request: as the [timeout middleware](../../middleware/timeout.md) does, Fiber abandons the context, and `c.Next()` returns a `*fiber.Error` with the status of that response (`408 Request Timeout` for `fasthttp.TimeoutHandler`) to the middleware before the handler, so they neither use the response the handler still writes nor recycle what they handed it, such as its session. The client receives the timeout response, with `Connection: close` over HTTP/1.1, as the handler may still write to the connection. Nothing tells when such a handler is done, so its context is not pooled again, as fasthttp does not reuse the `RequestCtx` either: each such request allocates both anew. A handler that is done when it answers should call `ctx.Error(msg, fasthttp.StatusRequestTimeout)` instead, since `ctx.TimeoutError` is for one that leaves goroutines using the request. It also holds for another app whose `Handler()` a Fiber handler calls on `c.RequestCtx()`, when the timeout middleware of that app gives up on the request; if the calling handler returns an error, `c.Next()` returns that one. The calling app also notices a `fasthttp.TimeoutHandler` registered in that app, but only in a process that uses the timeout middleware; in any other one, the middleware of the calling app, such as the session or `encryptcookie`, takes the handler for done while it may still use the request and the response, so do not call such an app there. A `fasthttp.TimeoutHandler` that a Fiber handler calls itself is not noticed, so register it as a handler of the route instead. `c.Abandon()` and an error do not replace that: they keep only the context of the calling handler from being reused, while a middleware such as `encryptcookie` or the session of an app in front still takes the handler for done.

Under [`StreamRequestBody`](../../api/fiber.md#streamrequestbody) they get the body stream unread, and Fiber does not hold it to [`BodyLimit`](../../api/fiber.md#bodylimit): `ctx.PostBody()`, `ctx.PostArgs()`, `ctx.FormValue()` and `ctx.MultipartForm()` read it whatever its size, as they do without Fiber. Read `ctx.RequestBodyStream()` within a limit of your own, use `ctx.Request.MultipartFormWithLimit`, or register a Fiber handler, which `BodyLimit` covers.

They get the same routed-path handling as the `net/http` handlers: `ctx.Path()` is the path the router matched, `c.Path()`, not fasthttp's own reading of the request line, so `/admin%2Fx`, `//admin/x` and `/public/..%2Fadmin/x` do not reach them as `/admin/x`. A routed path that is not handed on in this way is answered with `404 Not Found`, as for the `net/http` types, and so is a path spelled other than `net/http` would write it back, such as `/R%26D/x` for `/R&D/x` (see [the adaptor notes](../../middleware/adaptor.md#notes-and-limitations)). A `%` that begins no escape is handed on as `%25`, not refused: fasthttp decodes `/100%` and `/100%25` into one path for the handler, as it does without Fiber. The original request line is put back once the handler returned, so `c.OriginalURL()` in a middleware that runs afterwards is unchanged. It is left as the handler read it when the response is a body stream or hijacked, since a `net/http` handler adapted with `fasthttpadaptor` keeps reading the request from its own goroutine then, and when `fasthttp.TimeoutHandler` or the [timeout middleware](../../middleware/timeout.md) gave up on the handler, which may still read the request. The target of an `OPTIONS *` request and of a `CONNECT host:port` request holds no path, and reaches them as sent.

```go title="Examples"
// Align with Express-style handlers using fiber.Req and fiber.Res helpers (works
// for middleware and routes alike). Register middleware before the routes it
// should run for: handlers run in order
app.Use(func(req fiber.Req, res fiber.Res, next func() error) error {
    if req.IP() == "192.168.1.254" {
        return res.SendStatus(fiber.StatusForbidden)
    }
    return next()
})

// Reuse an existing net/http handler without manual adaptation
httpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
    w.WriteHeader(http.StatusNoContent)
})

app.Get("/foo", httpHandler)

app.Get("/express", func(req fiber.Req, res fiber.Res) error {
    return res.SendString("Hello from Express-style handlers!")
})

// Mount a fasthttp.RequestHandler directly (case 16). A bare function
// literal is not a fasthttp.RequestHandler, so Fiber rejects it: declare the
// variable with that type, or convert the literal.
var bar fasthttp.RequestHandler = func(ctx *fasthttp.RequestCtx) {
    ctx.SetStatusCode(fiber.StatusAccepted)
}
app.Get("/bar", bar)

// ...or the error-returning variant (case 17)
app.Get("/baz", func(ctx *fasthttp.RequestCtx) error {
    ctx.SetStatusCode(fiber.StatusAccepted)
    return nil
})
```
