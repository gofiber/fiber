---
id: error-handling
title: 🐛 Error Handling
description: >-
  Fiber supports centralized error handling: handlers return errors so you can
  log them or send a custom HTTP response to the client.
sidebar_position: 4
---

import Tabs from '@theme/Tabs';
import TabItem from '@theme/TabItem';

## Catching Errors

Return errors from route handlers and middleware so Fiber can handle them centrally.

<Tabs>
<TabItem value="example" label="Example">

```go
app.Get("/", func(c fiber.Ctx) error {
    // Pass error to Fiber
    return c.SendFile("file-does-not-exist")
})
```

</TabItem>
</Tabs>

Fiber does not recover from [panics](https://go.dev/blog/defer-panic-and-recover) by default. Add the `Recover` middleware to catch panics in any handler:

```go title="Example"
package main

import (
    "log"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/recover"
)

func main() {
    app := fiber.New()

    app.Use(recover.New())

    app.Get("/", func(c fiber.Ctx) error {
        panic("This panic is caught by fiber")
    })

    log.Fatal(app.Listen(":3000"))
}
```

A recovered panic reaches the error handler as an ordinary error, so the default handler answers 500 with the panic message as the response body, unless the panic value is itself a `*fiber.Error`, which keeps its status. Set the middleware's `PanicHandler` to return a generic error such as `fiber.ErrInternalServerError` instead; see [Recover](../middleware/recover.md).

Use `fiber.NewError()` to create an error with a status code. If you omit the message, Fiber uses the standard status text (for example, `404` becomes `Not Found`). [`fiber.NewErrorf()`](../api/fiber.md#newerrorf) formats the message for you.

```go title="Example"
app.Get("/", func(c fiber.Ctx) error {
    // 503 Service Unavailable
    return fiber.ErrServiceUnavailable

    // 503 On vacation!
    return fiber.NewError(fiber.StatusServiceUnavailable, "On vacation!")
})
```

:::note
The status code has to fit a three-digit status line. When Fiber writes a response with a code outside 100-999, it logs an error and sends 500 instead.
:::

## Default Error Handler

Fiber ships with a default error handler that sends 500 Internal Server Error for generic errors. If the error is a [fiber.Error](https://pkg.go.dev/github.com/gofiber/fiber/v3#Error), the response uses the embedded status code and message.

```go title="Example"
// Default error handler (fiber.DefaultErrorHandler); utils is github.com/gofiber/utils/v2
func DefaultErrorHandler(c fiber.Ctx, err error) error {
    // Status code defaults to 500
    code := fiber.StatusInternalServerError
    var e *fiber.Error
    matched := errors.As(err, &e)
    if matched && e != nil {
        code = e.Code
    }
    message := utils.StatusMessage(code)
    if err != nil && (!matched || e != nil) {
        message = err.Error()
    }

    // Set Content-Type: text/plain; charset=utf-8
    c.Set(fiber.HeaderContentType, fiber.MIMETextPlainCharsetUTF8)

    // The message is not encoded, whatever the failed handler set
    c.Response().Header.Del(fiber.HeaderContentEncoding)

    // Return status code with error message
    return c.Status(code).SendString(message)
}
```

## Custom Error Handler

Set a custom error handler in [`fiber.Config`](../api/fiber.md#errorhandler) when creating a new app.

The default handler covers most cases, but a custom handler lets you react to specific error types, for example by logging to a service or sending a tailored JSON or HTML response.

The following example shows how to display error pages for different types of errors.

```go title="Example"
// Create a new fiber instance with custom config
app := fiber.New(fiber.Config{
    // Override default error handler
    ErrorHandler: func(ctx fiber.Ctx, err error) error {
        // Status code defaults to 500
        code := fiber.StatusInternalServerError

        // Retrieve the custom status code if it's a *fiber.Error
        var e *fiber.Error
        if errors.As(err, &e) && e != nil {
            code = e.Code
        }

        // Send custom error page
        err = ctx.Status(code).SendFile(fmt.Sprintf("./%d.html", code))
        if err != nil {
            // In case the SendFile fails
            return ctx.Status(fiber.StatusInternalServerError).SendString("Internal Server Error")
        }

        // Return from handler
        return nil
    },
})

// ...
```

Call `fiber.DefaultErrorHandler(c, err)` from your handler to fall back to the default response for the errors you do not handle yourself.

The chain of handlers has ended when the error handler runs, so `c.Next()` returns `fiber.ErrNotFound` there and does not go on with the handlers behind the one that returned the error. The same holds for a middleware the error handler calls, such as [`static`](../middleware/static.md) for a file that does not exist. To answer with another route, set its path with [`c.Path`](../api/ctx.md#path) and call [`c.RestartRouting`](../api/ctx.md#restartrouting), which runs the middleware again as well.

:::caution
The restart can fail too: it keeps the request method, so after a failed `POST` it finds no page registered with `app.Get`. A middleware that calls the error handler itself, such as [`logger`](../middleware/logger.md), then runs it again for the new error. Check the path first, so that the handler does not restart to the page that has just failed:

```go
app := fiber.New(fiber.Config{
    ErrorHandler: func(c fiber.Ctx, err error) error {
        if c.Path() == "/error" {
            return fiber.DefaultErrorHandler(c, err)
        }
        c.Path("/error")
        return c.RestartRouting()
    },
})
```

After ten such runs for one error, Fiber does not call the handler again and hands the error back to the middleware. `logger` answers it with `500 Internal Server Error`.
:::

A sub-app mounted with `app.Use` can set its own `ErrorHandler`. It answers every error raised under the mount path, including the 404 for a path that matches none of the sub-app's routes. An app mounted inside it without a handler of its own uses it too, and any other request falls back to the parent's handler. When several sub-apps are mounted on the [same path](../api/app.md#mounting) this way, each handles the errors of its own routes and middleware. The one mounted last handles the 404. This needs a literal mount path, taken from the top-level app down: the lookup compares the request path with the mount path as text, so under a parameter, as in `app.Use("/t/:tenant", tenantApp)`, the sub-app's routes still match and run but its handler is not found, and neither is the handler of an app mounted inside it. The handler of the nearest enclosing mount with a literal path answers instead, or the top-level app's handler when there is none. A sub-app mounted through [`Domain`](../api/app.md#domain) matches a parameterized mount path as a pattern and keeps its own handler.

## Refusals and Shared Caches

A `Cache-Control: public, max-age=300` that middleware sets ahead of a guard would let a cache in front of the app store the guard's refusal and send it to every client of the URL, although it answers the address, the credential, the rate or the `Range` of one. The refusals of [basicauth](../middleware/basicauth.md), [keyauth](../middleware/keyauth.md), [ipfilter](../middleware/ipfilter.md) and [limiter](../middleware/limiter.md), and the errors of [`c.Range`](../api/ctx.md#range) a handler returns, therefore go out without it when their status is `400`, `401`, `403`, `407`, `416`, `429`, `431` or `503`. An `Expires`, `CDN-Cache-Control`, `Surrogate-Control` and `X-Accel-Expires` that let a cache store the response are removed too; what keeps it from storing the response stays. An error your own handlers answer keeps the fields that were set, with one exception for `Range`, since no cache tells requests apart by it. An error of `c.Range` your handler returns, or a `fiber.ErrRequestedRangeNotSatisfiable` of its own, goes out without them, and once `c.Range` has returned an error, a `416` goes out without them whoever writes it. A handler that answers such an error with the whole content, or with a `400` or `404` of its own, keeps them.

## Errors Before a Handler Runs

The error handler also answers requests that never reach a route handler. A request that matches no route reaches it as `fiber.ErrNotFound` (404), or as `fiber.ErrMethodNotAllowed` (405, with an `Allow` header) when the path exists for other methods.

The HTTP server rejects some requests while it reads them. Fiber maps those errors to a `*fiber.Error` before it calls the error handler:

| Cause                                                                    | Status                                               |
| ------------------------------------------------------------------------ | ---------------------------------------------------- |
| Headers larger than [`ReadBufferSize`](../api/fiber.md#readbuffersize)   | `431 Request Header Fields Too Large`                |
| Body larger than [`BodyLimit`](../api/fiber.md#bodylimit)                | `413 Request Entity Too Large`                       |
| A method other than `GET` or `HEAD` while [`GETOnly`](../api/fiber.md#getonly) is enabled | `405 Method Not Allowed`, with `Allow: GET, HEAD`    |
| A method that is not a token, such as `GE(T`                             | `400 Bad Request`                                    |
| A `Transfer-Encoding` naming a coding the server cannot decode           | `501 Not Implemented`                                |
| A timeout while reading the request, or another network error            | `408 Request Timeout`, or `502 Bad Gateway`; a connection that sent nothing is closed without a response |
| Any other malformed request                                              | `400 Bad Request`                                    |

A client is often still sending the body when the `413` goes out, and closing the connection right away would reset it, so that the client reports a network error instead of the response. The server therefore closes its own side of the connection first, where the connection supports it, and drops the rest of the body, for up to 30 seconds, or [`ReadTimeout`](../api/fiber.md#readtimeout) if that is shorter. It does the same if it can tell that a handler has responded and left more than 256 KiB of a body streamed with [`StreamRequestBody`](../api/fiber.md#streamrequestbody) unread. Up to that size, it reads the rest and keeps the connection open. It cannot tell this for a streamed response that closes the connection (`Connection: close`, HTTP/1.0 or `DisableKeepalive`), which may still be reading the body, so that early answer can be lost.

The error handler receives the mapped error only, such as `fiber.ErrBadRequest`, never the parser's message: that message quotes the bytes the server had read, which behind a reverse proxy include the header fields the proxy added.

When the request method is a known one, and not one that `GETOnly` rejects, middleware registered with `Use` runs first and already sees the mapped status on the response, while route handlers are skipped, a guard registered as a route among them. The body the chain produced, such as the answer of a catch-all `Use` handler, is dropped before the error handler writes the response, and the headers the chain set, such as the ones `cors` adds, are kept. The request's trailer section is dropped first, as for a request that is served; for one that names more than 16 trailer fields no middleware runs. Nor does any run for a request of a [trusted proxy](./reverse-proxy.md) whose header section cannot be read: the fields that name the client are lost with it, so `ipfilter` or `limiter` would judge the proxy instead. In both cases `c.RestartRouting()` in the error handler runs no middleware either and returns `fiber.ErrNotFound`, whatever the handler has set on the request before: write the error page there instead of routing to it. An access log registered as middleware does not see such a request, and its answer carries no headers of `cors` or `requestid`. The cache and idempotency middleware neither serve nor store such a request, the proxy forwarders do not send it upstream, and `static` serves no file for it. A guard that has to hold for your own `Use` handlers as well belongs in `Use`. Route handlers do not run for any refused request, one `GETOnly` rejects included, also not when the error handler calls `c.RestartRouting()`, and not those of another app that a `Use` handler hands the request to. Middleware that restarts the routing for a route gets there again instead: after ten restarts, `c.RestartRouting()` returns `fiber.ErrNotFound`. [`c.Refusal()`](../api/ctx.md#refusal) tells such a request from others, in middleware and in the error handler: it returns the mapped error.

When the app has middleware registered with `Use`, or it or an app mounted on it configures an `ErrorHandler`, the chain and the error handler run on a `fasthttp.RequestCtx` of their own, whose answer is then copied to the one of the connection, so `c.RequestCtx()` reports another `ConnID` and `ConnTime` there. When a handler in the chain or one the error handler calls times the request out, as a handler wrapped in `timeout.New` can, the client receives the timeout response, and the timed-out handler keeps that context. That context belongs to no server, so its `Done` channel does not close when the app shuts down: a handler in the chain that waits on `c.RequestCtx().Done()`, or an adapted `net/http` handler that waits on `r.Context().Done()`, keeps `Shutdown` waiting until it returns, and `ShutdownWithTimeout` or `ShutdownWithContext` bounds that wait (see [Server Shutdown](../api/fiber.md#server-shutdown)).

A TLS connection whose handshake failed is no such request: a client without the certificate that [`CertClientFile`](../api/fiber.md#certclientfile) requires, or plain HTTP sent to the TLS port. No request arrived on it, so neither middleware nor the error handler runs, and the connection is closed.

A well-formed method that is not in [`RequestMethods`](../api/fiber.md#requestmethods), such as `FOO`, or a known one in another letter case, such as `get`, does not get that far: Fiber answers `501 Not Implemented` itself, and neither middleware nor the error handler runs. Only when the server refuses such a request for one of the causes above does the error handler answer it, still without the middleware; no route can match the method, so [`RestartRouting`](../api/ctx.md#restartrouting) returns `fiber.ErrNotImplemented` there.

It also answers `400 Bad Request` itself when the `Host` header holds a byte [RFC 3986 §3.2.2](https://www.rfc-editor.org/rfc/rfc3986#section-3.2.2) does not allow in a host, such as `<`, `"` or one outside ASCII, or an IPv6 address with a zone, and when a `CONNECT` request names a host without a port from 1 to 65535 ([RFC 9110 §9.3.6](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.6)). The `Host` header of an absolute-form request (`GET http://example.com/ HTTP/1.1`) is ignored and not checked.

> Special thanks to the [Echo](https://echo.labstack.com/) and [Express](https://expressjs.com/) frameworks for inspiring parts of this error-handling approach.
