---
id: adaptor
---

# Adaptor

The `adaptor` package converts between Fiber and `net/http`, letting you reuse handlers, middleware, and requests across both frameworks.

:::tip
Fiber can register plain `net/http` handlers directly: pass an `http.Handler`,
`http.HandlerFunc`, or `func(http.ResponseWriter, *http.Request)` to any router
method and it will be adapted automatically, with the same routed-path handling,
path values and request context as `HTTPHandler` (see [notes and limitations](#notes-and-limitations)).
The adaptor helpers are still useful
when you need to convert middleware, swap handler directions, or transform
requests explicitly.
:::

:::caution Fiber features are unavailable
Even when you register them directly, adapted `net/http` handlers still run with standard
library semantics. They don't have access to `fiber.Ctx`, and the compatibility layer comes
with additional overhead compared to native Fiber handlers. Use them for interop and legacy
scenarios, but prefer Fiber handlers when performance or Fiber-specific APIs matter.
:::

## Features

- Convert `net/http` handlers and middleware to Fiber handlers
- Hand adapted handlers the route's params (`r.PathValue`), its path (`r.Pattern`) and a request context that carries `c.Locals` and `c.Context()`
- Convert Fiber handlers to `net/http` handlers
- Convert a Fiber context (`fiber.Ctx`) into an `http.Request`
- Copy values stored in a `context.Context` onto a `fasthttp.RequestCtx`

:::note Body size limits when running Fiber from net/http
When Fiber is executed from a `net/http` server through `FiberHandler`, `FiberHandlerFunc`,
or `FiberApp`, the adaptor enforces the app's configured `BodyLimit`. The app's `BodyLimit` defaults to **4 MiB** if a non-positive value is provided during configuration. `FiberHandler` and `FiberHandlerFunc` run the handler on a fresh app with the default configuration, so they always apply the 4 MiB default; pass your own app to `FiberApp` to use a different `BodyLimit`. Requests exceeding the active limit receive `413 Request Entity Too Large`.
:::

:::note Streamed request bodies
`HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext`, `HTTPMiddleware` and `ConvertRequest` buffer the request body to build the `http.Request`. With [`StreamRequestBody`](../api/fiber.md#streamrequestbody) they read it within the app's `BodyLimit` and answer a larger one with `413 Request Entity Too Large`, one that stalls until the `ReadTimeout` with `408 Request Timeout`, and one that fails to read, such as a malformed chunk, with `400 Bad Request` (`ConvertRequest` returns `fiber.ErrRequestEntityTooLarge`, `fiber.ErrRequestTimeout` or `fiber.ErrBadRequest`). A read error that already carries a `*fiber.Error` keeps its status.
:::

## API Reference

| Name                          | Signature                                                                     | Description                                                                   |
|-------------------------------|-------------------------------------------------------------------------------|-------------------------------------------------------------------------------|
| `HTTPHandler`                 | `HTTPHandler(h http.Handler) fiber.Handler`                                   | Converts `http.Handler` to `fiber.Handler`                                    |
| `HTTPHandlerWithContext`      | `HTTPHandlerWithContext(h http.Handler) fiber.Handler`                        | Converts `http.Handler` to `fiber.Handler`, propagating Fiber's local context |
| `HTTPHandlerFunc`             | `HTTPHandlerFunc(h http.HandlerFunc) fiber.Handler`                           | Converts `http.HandlerFunc` to `fiber.Handler`                                |
| `HTTPMiddleware`              | `HTTPMiddleware(mw func(http.Handler) http.Handler) fiber.Handler`            | Converts `http.Handler` middleware to `fiber.Handler` middleware              |
| `FiberHandler`                | `FiberHandler(h fiber.Handler) http.Handler`                                  | Converts `fiber.Handler` to `http.Handler`                                    |
| `FiberHandlerFunc`            | `FiberHandlerFunc(h fiber.Handler) http.HandlerFunc`                          | Converts `fiber.Handler` to `http.HandlerFunc`                                |
| `FiberApp`                    | `FiberApp(app *fiber.App) http.HandlerFunc`                                   | Converts an entire Fiber app to a `http.HandlerFunc`                          |
| `ConvertRequest`              | `ConvertRequest(c fiber.Ctx, forServer bool) (*http.Request, error)`          | Converts `fiber.Ctx` into a `http.Request`                                    |
| `LocalContextFromHTTPRequest` | `LocalContextFromHTTPRequest(r *http.Request) (context.Context, bool)`        | Extracts the propagated `context.Context` from an adapted `http.Request`      |
| `CopyContextToFiberContext`   | `CopyContextToFiberContext(src any, requestContext *fasthttp.RequestCtx)`     | Copies `context.Context` to `fasthttp.RequestCtx`                             |

---

## Examples

### 1. Using `net/http` handlers in Fiber (`HTTPHandler`, `HTTPHandlerFunc`)

Run standard `net/http` handlers inside Fiber. Fiber can auto-adapt them, or you can
explicitly convert them when you want to cache or share the converted handler.

```go
package main

import (
    "fmt"
    "net/http"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

func main() {
    app := fiber.New()

    // Fiber adapts net/http handlers for you during registration.
    app.Get("/", http.HandlerFunc(helloHandler))

    // You can also convert and reuse the handler manually.
    cached := adaptor.HTTPHandler(http.HandlerFunc(helloHandler))
    app.Get("/cached", cached)

    // When you already have an http.HandlerFunc, convert it directly.
    app.Get("/func", adaptor.HTTPHandlerFunc(helloHandler))

    app.Listen(":3000")
}

func helloHandler(w http.ResponseWriter, r *http.Request) {
    fmt.Fprint(w, "Hello from net/http!")
}
```

### 2. Using `net/http` middleware with Fiber (`HTTPMiddleware`)

Middleware written for `net/http` can run inside Fiber:

```go
package main

import (
    "log"
    "net/http"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

func main() {
    app := fiber.New()

    // Apply an http middleware in Fiber
    app.Use(adaptor.HTTPMiddleware(loggingMiddleware))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello Fiber!")
    })

    app.Listen(":3000")
}

func loggingMiddleware(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        log.Println("Request received")
        next.ServeHTTP(w, r)
    })
}
```

:::caution The Fiber handlers run after the middleware has returned
`HTTPMiddleware` does not run the rest of the Fiber chain inside `next.ServeHTTP`. `next` copies the request back onto the Fiber request and returns; the Fiber handlers run once the middleware has returned, or sooner if it flushes or hijacks the response. They read the body Fiber received and write to Fiber's response. What a middleware does before `next`, or instead of calling it, works as under `net/http`. What it does around `next` does not reach the Fiber handlers: a deferred `recover()`, `http.MaxBytesHandler` or any other replaced `r.Body`, `http.TimeoutHandler`, a lock or an in-flight limit held during the call, a wrapped `http.ResponseWriter`. Nor does a context that it cancels itself, with a deferred `cancel()`. An `r.RemoteAddr` that it sets, as a "real IP" middleware does, reaches neither the Fiber handlers nor the `net/http` code that is adapted separately behind it: set [`TrustProxy` and `ProxyHeader`](../api/fiber.md#trustproxy) and read `c.IP()`, or wrap that code with the middleware and convert the result. Its own `r.Context()` lasts until the Fiber handlers have returned, and with it what was started with it, such as a database transaction. The values added with `context.WithValue` are in `c.Locals`. Fiber does not close them with the request, as it does an `io.Closer` that a Fiber handler stores there.

The middleware is built once, by the call of `HTTPMiddleware`, so what it keeps outside of its handler, such as the counters of a rate limiter, holds for all requests. It has to give `next` the `http.ResponseWriter` or the context it was given, or one made of it; a request without either is answered with `500`.

Use the Fiber equivalent instead ([recover](./recover.md), [timeout](./timeout.md), the app-wide [`BodyLimit`](../api/fiber.md#bodylimit)), or wrap a `net/http` handler and convert the result: `adaptor.HTTPHandler(mw(handler))`.
:::

:::caution A guard that compares `r.URL.Path` has to fold what the router folds
The middleware's `r.URL.Path` is built from [`c.Path()`](../api/ctx.md#path), which keeps the letter case and the trailing slash the client sent, while the router ignores both by default. A middleware that protects `/admin/settings` by comparing `r.URL.Path` with it therefore lets `/ADMIN/settings` and `/admin/settings/` through to the handler, as a Fiber middleware that compares `c.Path()` does, and a check such as `strings.HasPrefix(r.URL.Path, "/admin/")` lets `/ADMIN/settings` through. The same goes for a guard that reads the path of a `ConvertRequest` request.

Let the router choose the requests instead: mounted on a prefix, as in `app.Use("/admin", adaptor.HTTPMiddleware(auth))`, the middleware runs whatever the letter case and the trailing slash of the request. A guard that has to compare the path itself can lower-case it and trim its trailing slashes first, or the app can set [`CaseSensitive`](../api/fiber.md#casesensitive) and [`StrictRouting`](../api/fiber.md#strictrouting), so that the router tells these spellings apart as the guard does. A guard that lets through only the paths it knows to be public and protects every other one needs none of this: a spelling it does not recognize is protected.
:::

### 3. Using Fiber handlers in `net/http` (`FiberHandler`)

You can use Fiber handlers from `net/http`:

```go
package main

import (
    "net/http"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

func main() {
    // Convert a Fiber handler to an http.Handler
    http.Handle("/", adaptor.FiberHandler(helloFiber))
    
    // Convert a Fiber handler to an http.HandlerFunc
    http.HandleFunc("/func", adaptor.FiberHandlerFunc(helloFiber))
    
    http.ListenAndServe(":3000", nil)
}

func helloFiber(c fiber.Ctx) error {
    return c.SendString("Hello from Fiber!")
}
```

### 4. Converting Fiber handlers to `http.HandlerFunc` (`FiberHandlerFunc`)

When you specifically need an `http.HandlerFunc`, wrap the Fiber handler directly:

```go
package main

import (
    "net/http"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

func main() {
    http.HandleFunc("/func-only", adaptor.FiberHandlerFunc(helloFiber))
    http.ListenAndServe(":3000", nil)
}

func helloFiber(c fiber.Ctx) error {
    return c.SendString("Hello from Fiber!")
}
```

### 5. Running a full Fiber app inside `net/http` (`FiberApp`)

You can wrap a full Fiber app inside `net/http`:

```go
package main

import (
    "net/http"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

func main() {
    app := fiber.New()
    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello from Fiber!")
    })

    // Run Fiber inside an http server
    http.ListenAndServe(":3000", adaptor.FiberApp(app))
}
```

:::caution Two parsers read one request
The `net/http` server and the Fiber app behind it each parse the request's headers, and they do not read a repeated header alike. `Header.Get` returns the first field line even when it is empty, while `c.Get` returns the first line that holds a value. A request carrying `X-Internal:` on one line and `X-Internal: true` on the next therefore reads as empty in a `net/http` guard and as `true` in the Fiber handler behind it. A guard that must keep clients from setting a header should strip it with `r.Header.Del(name)` or test `len(r.Header.Values(name)) > 0`, never compare `r.Header.Get(name)` with the empty string. Fiber's `basicauth` and `csrf` middleware refuse a request that repeats the single-value fields they read, and so does `keyauth` with its default `Authorization` extractor, so a credential split across two `Authorization` lines is rejected rather than authenticated; a custom `extractors.FromHeader` extractor combines repeated lines into one value, which the validator then judges.
:::

### 6. Converting `fiber.Ctx` to `*http.Request` (`ConvertRequest`)

Create an `*http.Request` from a `fiber.Ctx`. The `forServer` parameter decides whether
the request carries a `RequestURI`; `RemoteAddr` and `TLS` are filled in either way:

- Use `forServer = true` when the converted request will be passed into a `net/http` handler
  (sets `RequestURI`, which a server-side request carries)
- Use `forServer = false` when creating a request for client-side use (e.g., making an
  outbound HTTP request with `http.Client`, which refuses a request that has `RequestURI` set)

The request reads the params of the route with `r.PathValue` and its path with `r.Pattern`, and its
context answers with `c.Locals` and the values of `c.Context()`, as for an adapted handler (see the
[notes and limitations](#notes-and-limitations)). Its body is a copy, which stays valid after the
handler has returned.

Nothing removes the temporary files of a multipart form that is parsed on the request, as `net/http`'s
server and the adapted handlers do: call `RemoveAll` on its `MultipartForm` once you are done with it.

```go
package main

import (
    "net/http"
    "net/http/httptest"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

func main() {
    app := fiber.New()
    app.Get("/request", handleRequest)
    app.Listen(":3000")
}

func handleRequest(c fiber.Ctx) error {
    // Use forServer = true when passing to a net/http handler
    httpReq, err := adaptor.ConvertRequest(c, true)
    if err != nil {
        return err
    }

    // Pass the request to a net/http handler.
    recorder := httptest.NewRecorder()
    http.DefaultServeMux.ServeHTTP(recorder, httpReq)
    if httpReq.MultipartForm != nil {
        _ = httpReq.MultipartForm.RemoveAll()
    }

    return c.SendString("Converted Request URL: " + httpReq.URL.String())
}
```

### 7. Passing Fiber user context into `net/http`

An adapted `net/http` handler reads the values of `c.Context()` and `c.Locals` through `r.Context()`, and the params of its route through `r.PathValue`, whichever adaptor wraps it and when it is registered directly. In the example below, a Fiber middleware sets a request-scoped `context.Context` (with a `request_id`) on the Fiber context, and a `net/http` handler then reads it from its request. `HTTPHandlerWithContext` also lets `LocalContextFromHTTPRequest` return `c.Context()` itself.

```go
package main

import (
    "context"
    "fmt"
    "net/http"
    "strings"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

type ctxKey string
const requestIDKey ctxKey = "request_id"

func main() {
    app := fiber.New()

    // Create a request-scoped context in Fiber (e.g., request id, auth claims, trace span).
    app.Use(func(c fiber.Ctx) error {
        // Copy the header: the context can outlive the request, and the value
        // c.Get returns points into a buffer the next request reuses
        reqID := strings.Clone(c.Get("X-Request-ID"))

        ctx := context.WithValue(context.Background(), requestIDKey, reqID)

        // Fiber stores request-scoped context as "user context".
        c.SetContext(ctx)
        return c.Next()
    })

    // Run a standard net/http handler; its request context carries Fiber's user context.
    app.Get("/hello/:name", handleRequest)

    // HTTPHandlerWithContext also hands over c.Context() itself.
    app.Get("/hello-context", adaptor.HTTPHandlerWithContext(http.HandlerFunc(handleWithContext)))

    app.Listen(":3000")
}

func handleRequest(w http.ResponseWriter, r *http.Request) {
    reqID, _ := r.Context().Value(requestIDKey).(string)
    fmt.Fprintf(w, "Hello %s from net/http (request_id=%s)\n", r.PathValue("name"), reqID)
}

func handleWithContext(w http.ResponseWriter, r *http.Request) {
    ctx, ok := adaptor.LocalContextFromHTTPRequest(r)
    if !ok || ctx == nil {
        http.Error(w, "missing propagated context", http.StatusInternalServerError)
        return
    }

    reqID, _ := ctx.Value(requestIDKey).(string)
    fmt.Fprintf(w, "Hello from net/http (request_id=%s)\n", reqID)
}
```

### 8. Copying context values onto `fasthttp.RequestCtx` (`CopyContextToFiberContext`)

`CopyContextToFiberContext` copies values stored in a `context.Context` onto a
`fasthttp.RequestCtx`. The function is marked deprecated in code because it uses
reflection and unsafe operations; prefer explicit parameter passing when possible.
When you do need it, call it immediately after you add values to the `net/http`
context so Fiber can read them via `c.Locals()`. Values are copied from the
chain of derived contexts (`WithValue`, `WithCancel`, `WithTimeout`,
`WithDeadline`, `WithoutCancel`), the most recently derived context winning for
a key set twice, as `Value` reports it. The walk follows the chain to its end
and stops only where it would repeat itself, so a deep middleware stack keeps
its outermost values and a context pointing back at itself still terminates:

```go
package main

import (
    "context"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
)

type contextKey string

func main() {
    app := fiber.New()

    app.Use(func(c fiber.Ctx) error {
        // Convert the Fiber context to an http.Request so we can attach context values.
        httpReq, err := adaptor.ConvertRequest(c, true)
        if err != nil {
            return err
        }

        // Add context data and push it back to the Fiber context.
        enriched := httpReq.WithContext(context.WithValue(httpReq.Context(), contextKey("requestID"), "req-123"))
        adaptor.CopyContextToFiberContext(enriched.Context(), c.RequestCtx())

        return c.Next()
    })

    app.Get("/", func(c fiber.Ctx) error {
        if id, ok := c.Locals(contextKey("requestID")).(string); ok {
            return c.SendString("Request ID: " + id)
        }
        return c.SendStatus(fiber.StatusNotFound)
    })

    app.Listen(":3000")
}
```

### 9. Serving methods beyond the standard ones (WebDAV)

A `net/http` handler for methods beyond the standard ones, such as the WebDAV handler of
`golang.org/x/net/webdav`, works through the adaptor once the app takes those methods: add them to
[`RequestMethods`](../api/fiber.md#requestmethods). An app answers a method it does not take with
`501 Not Implemented` before any handler runs. Mount the handler with `Use`, which runs it for every
method the app takes, and give the WebDAV handler the mount path as its `Prefix`: it is given the full
path, `/dav/notes.txt`. Registering it directly, `app.Use("/dav", davHandler)`, works the same.

```go
package main

import (
    "log"
    "slices"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/adaptor"
    "golang.org/x/net/webdav"
)

func main() {
    app := fiber.New(fiber.Config{
        RequestMethods: append(slices.Clone(fiber.DefaultMethods),
            "PROPFIND", "PROPPATCH", "MKCOL", "COPY", "MOVE", "LOCK", "UNLOCK"),
    })

    app.Use("/dav", adaptor.HTTPHandler(&webdav.Handler{
        Prefix:     "/dav",
        FileSystem: webdav.Dir("./data"),
        LockSystem: webdav.NewMemLS(),
    }))

    log.Fatal(app.Listen(":3000"))
}
```

---

## Notes and limitations

What an adapted `net/http` handler gets, whether it is registered directly or wrapped with `HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext` or `HTTPMiddleware`:

- `r.PathValue` reads the params of its route, and `r.Pattern` is the route's path.
- `r.Context()` carries `c.Locals` and the values of `c.Context()`, and ends when the handler returns. It is no longer the request's `*fasthttp.RequestCtx`.
- A panic is recovered and answered by the error handler. It no longer reaches the [recover middleware](./recover.md).

Behind `FiberHandler`, `FiberHandlerFunc` and `FiberApp`, `c.Context()` carries the values of the `net/http` request's context. A response field that holds a single value, such as `Content-Type` or `Access-Control-Allow-Origin`, replaces the one `net/http` code in front set, and any other goes out next to it. The notes below give the details and the edge cases.

- An adapted `net/http` handler, middleware or `ConvertRequest` request is built from the path the router matched, `c.Path()`, followed by the query as the client sent it, not from the request line as it arrived. The two differ for an escaped or non-canonical request, and `net/http` reads the raw line its own way: `/public/..%2Fadmin/x` decodes into a `URL.Path` that `http.FileServer` cleans to `/admin/x`, although no middleware mounted on `/admin` has run for it. Routed, `/a/../admin/x` reaches the handler as `/admin/x` (after the `/admin` middleware ran), `%41` as `A`, and a byte a path may not carry raw, such as `|` or a byte of UTF-8, as its escape (`HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext` and a directly registered handler answer `404 Not Found` for such a byte instead, unless `UnescapePath` is set, see below), and with `UnescapePath` the decoded path is escaped again segment by segment. A `%` that begins no escape is not handed on at all, see below. The query keeps its bytes unless a Fiber handler changed the arguments through `QueryArgs()`. `c.Path()` keeps the letter case and the trailing slash the client sent, which the router ignores by default when it matches a route, so `/Admin/x/` reaches the handler as `/Admin/x/`: before comparing `r.URL.Path` in a guard, see the caution in the `HTTPMiddleware` section above.
- The adapted request keeps the host Fiber saw. For a request in the absolute form, such as `GET http://public.example/x` with `Host: admin.internal`, that is the host the request line names ([RFC 9112 Section 3.2.2](https://www.rfc-editor.org/rfc/rfc9112#section-3.2.2)): `r.Host` is `public.example`, as are `c.Hostname()` and the host `app.Domain` matches.
- `HTTPHandler`, `HTTPHandlerFunc` and `HTTPHandlerWithContext` answer `404 Not Found` for a routed path with an empty segment (`//admin/x`) or an escaped slash (`/public/..%2Fadmin/x`): `net/http` decodes `%2F` into a separator in `URL.Path` and its handlers clean `//` and `..` away, so the handler would serve a path the router never matched. They answer `404` as well for a backslash, raw or escaped as `%5C`, and for a `.` or `..` segment carrying parameters, such as `..;`, or a segment of parameters alone before another, such as `/;x/admin`, which a handler that passes the request on, such as `httputil.ReverseProxy`, would hand to an upstream that reads them as a separator (WHATWG URL parsers, IIS), as a dot segment or as an empty one (Tomcat, Jetty). With `UnescapePath` the same goes for `..%3B` and `/%3Bx/admin`: the router decodes the `%3B`, and the handler reads a `;` in `URL.Path` for either spelling. They answer `404` too for a path spelled in a way the router keeps apart from the one `net/http` decodes it to: the router matches `/R&D` and `/R%26D`, `/user@corp` and `/user%40corp`, `/%C3%BCber` and a raw `/über` as three different paths, so a middleware mounted on one of them does not run for the other, while `http.FileServer` serves the same directory for both. A path reaches the handler under one spelling, the one a middleware can be mounted on: the sub-delimiters (`!$&'()*+,;=`), `:` and `@` raw, everything a path may not carry raw, such as a space or a byte of UTF-8, as an escape with upper-case hex digits. `/R&D/x`, `/%C3%BCber/x` (what browsers send) and `/my%20dir/x` are handed on; `/R%26D/x`, `/user%40corp/x` and `/über/x` are answered with `404`. So is a raw `[`, `]` or `|`, which browsers send unescaped (`/a[1]/x`, `/a|b/x`), and any other byte a path may not carry raw (`^`, `{`, `}`, `"`, `<`, `>`, `` ` ``), while their escapes (`%5B`, `%5D`, `%7C`, `%5E`) are handed on. The same goes for a path that a middleware set with `c.Path(...)`, as the [rewrite middleware](./rewrite.md) does: write its target escaped (`/My%20Docs/$1`, not `/My Docs/$1`). The target of an `OPTIONS *` request and the authority form of a `CONNECT` request hold no path, so they are not refused for their spelling: `CONNECT [::1]:443` reaches the handler as `/%5B::1%5D:443`. A `CONNECT` target that is no host and port, such as `CONNECT über` or `CONNECT a[1]`, is a path like any other and is answered with `404`. `HTTPMiddleware` and `UnescapePath` hand every spelling on. A client that percent-encodes `&`, `+` or `,` (`encodeURIComponent` does) is therefore refused behind the adapter, as it already is for a native route registered with the raw character, and a middleware that guards such a name has to be mounted on the spelling that is handed on (`app.Use("/%C3%BCber", ...)`). With `UnescapePath` the router decodes every escape and nothing changes. A path parameter on a named segment, such as `/a;b/c`, is handed on, since `net/http` reads it as part of the name. A middleware mounted on `/admin` does not run for `/admin;x/secret`, so put an upstream that strips parameters, such as Tomcat or Jetty, behind the [proxy middleware](./proxy.md#request-target), which refuses it, rather than an adapted `httputil.ReverseProxy`. `HTTPMiddleware` and `ConvertRequest` hand all of these on, with an escaped slash kept in `URL.RawPath`; a Fiber route behind the middleware still receives its `%2F`. To serve names that hold one, such as a GitLab-style `group%2Fproject` id, wrap the handler with `HTTPMiddleware` as a middleware that does not call `next`, and read the name from `r.URL.EscapedPath()`.
- `HTTPMiddleware` answers `400 Bad Request`, and `ConvertRequest` returns `fiber.ErrBadRequest`, for a routed path fasthttp would read as an authority rather than a path: one that begins with `//` and holds `://`, which `..` resolution builds out of `//u:pw@evil.example/a:/x/..//b`, or any path beginning with `//` on a request without a `Host` header. Set as the request line, it would become the host of both the `net/http` request and the Fiber request behind the middleware.
- A routed path holding an escape of an unreserved character, such as `%2e` or `%41`, is answered with `404 Not Found` by `HTTPHandler`, `HTTPHandlerFunc` and `HTTPHandlerWithContext` and with `400 Bad Request` by `HTTPMiddleware` and `ConvertRequest`. The router decodes every such escape when it normalizes a path, so one still in `c.Path()` can only have been forged by a stray `%`, and `URL.Path` would read a forged `%2e%2e` as the `..` segment an `http.FileServer` cleans away.
- A routed path holding a `%` that begins no escape, one that is not followed by two hex digits, such as `/100%/x`, `/a%zz` or `/files/50%`, is answered with `400 Bad Request` by `HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext`, a directly registered `net/http` handler, `HTTPMiddleware` and `ConvertRequest`, which returns `fiber.ErrBadRequest`, as `net/http`'s own server answers it: it reads the request line with `url.ParseRequestURI`, which refuses such a `%`, so no `net/http` handler is ever given one. The router keeps `/100%` and `/100%25` apart, so a middleware mounted on one of them does not run for the other, while `URL.Path` reads both as `/100%` and `http.FileServer` serves the same directory for both. A name holding a `%` therefore reaches the handler under its one valid spelling, `/100%25`, which is the one to mount a middleware on. A `%` in the query is not looked at, and a path whose `%` begins an escape is handed on. With `UnescapePath` the router has decoded every escape, `/100%` and `/100%25` are one path to a middleware as to the handler, and both are handed on as `/100%25`. A `fasthttp` handler registered as a route handler is not refused: fasthttp decodes both spellings into the one `ctx.Path()`, `/100%`, as it does without Fiber, and the request line it is given spells it `/100%25`. A path a middleware sets with `c.Path(...)`, as the [rewrite middleware](./rewrite.md) does, has to spell a literal `%` as `%25`.
- The response body of a `net/http` handler is held in memory until the handler returns only up to 64 KiB if the handler declared its `Content-Length`, as `http.FileServer` does, and up to 1 MiB if it did not or the [compress](./compress.md) middleware is in front. A larger one is sent as the handler writes it, as if the handler had flushed it there, and what is said about such a handler below holds for it: `c.Next()` returns to the Fiber middleware in front while the handler still runs, so a session is saved without what the handler changes in it later.
  - A response sent that way, also by a handler that flushes itself, keeps the length the handler declared. Without one it is sent chunked.
  - A response whose handler returned before it wrote the length it declared breaks off there, as under `net/http`, whether it was held or not.
  - To a `HEAD` request, whatever its size, and to an HTTP/1.0 client, which reads no chunks, if the handler declared no length, it is held as a whole.
  - A handler that panics after that point has its response cut, instead of being answered with a `500`. A middleware of your own that reads `c.Response().Body()` gets the whole body, or the text of the error if the handler panicked, under the status the handler set.
  - Behind middleware that needs the whole response, it is held as a whole: behind [etag](./etag.md) and [idempotency](./idempotency.md) whatever its size, and behind [cache](./cache.md) up to its `MaxBytes` if that is more than the limits above, or whatever its size with `DisableMaxBytes`.
- A `net/http` handler that flushed its response keeps running, and keeps its request, until it returns, as under `net/http`. Fiber does not reuse the request's `fasthttp.RequestCtx` for another request meanwhile. This holds for `HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext`, `HTTPMiddleware` and a directly registered handler.
  - Behind `FiberHandler`, `FiberHandlerFunc` and `FiberApp`, such a context is reset once the handler returns, which closes the request's `io.Closer` values then, as Fiber's own server does. It is never pooled.
  - On Fiber's own server the connection stays tied up until the handler returns. Once the client has left, the handler's next write fails. A handler that ignores that and blocks keeps the connection and its request, and delays `app.Shutdown`. The socket, the connection's worker and its slot in `Concurrency` and `MaxConnsPerIP` stay taken, so a client that opens a stream and drops it ties up a file descriptor each.
  - Over HTTP/1.1, `r.Context()` does not end when the client leaves (see below). A server-sent events loop that leaves only on `<-r.Context().Done()` has to check the error of its writes, or of `http.NewResponseController(w).Flush()`, and return when one fails.
  - A response without a body, to a `HEAD` request or with the status `204` or `304`, is complete once it is flushed. `r.Context()` ends then, and what the handler still writes or flushes fails with `http.ErrBodyNotAllowed`. Over HTTP/1.1, the next request of the connection waits until the handler has returned, as under `net/http`.
- A `net/http` handler that hijacked the connection keeps its request until it returns as well: Fiber does not reuse the request's `fasthttp.RequestCtx` meanwhile. Only the body is gone, as `http.Hijacker` asks: the `r.Body` of a request that has one fails with `http.ErrBodyReadAfterClose` after the hijack. On the hijack, fasthttp's adaptor takes the `c.Locals` that implement `io.Closer` off the request and closes them once the handler returns, rather than when the request is reset.
- `r.Context()` of an adapted handler carries the values of `c.Locals` and `c.Context()`, but is not canceled with them. It is a context of its own, not the request's `fasthttp.RequestCtx`: code that asserted `r.Context()` to be a `*fasthttp.RequestCtx` has to take that from a Fiber middleware in front instead.
  - `r.Context().Value` answers with the `c.Locals` as they were when the handler started, a string among them copied, then with `c.Context()`, and for `http.LocalAddrContextKey` with the address the request arrived at.
  - A local stored after the handler started is not seen, such as one a middleware stores once `c.Next()` returned to it while a handler that flushed still runs: reading the locals as they are would race with that middleware.
  - Derive a context for `c.SetContext` from `c.Context()`, not from `c` or `c.RequestCtx()`. A context such as `context.WithValue(c, key, value)` reads the request's locals as they are when asked, and those of another request once `c` went back to the pool, so none of its values are handed on.
  - The context ends when the handler returns, as a `net/http` server ends it, or before that when Fiber's own server shuts down or the handler flushed a response without a body (see above). Behind `FiberHandler`, `FiberHandlerFunc` and `FiberApp`, no shutdown ends it, nor does one behind the [idempotency](./idempotency.md) middleware, which gives the response to every retry. Work the handler leaves running on it is canceled then: give a goroutine that goes on after the handler has returned `context.WithoutCancel(r.Context())`, which keeps the values. That context never ends, so a goroutine that has to stop when the app shuts down watches [`app.ShutdownSignal()`](../api/fiber.md#shutdownsignal) as well. A handler that stores its context with `c.SetContext` stores `context.WithoutCancel(r.Context())` for the same reason: a Fiber middleware in front that uses `c.Context()` after its `c.Next()` returned would find it canceled otherwise.
  - Shut down with `app.Shutdown()`: a shutdown of the server alone, `app.Server().Shutdown()` or that of a `fasthttp.Server` of your own that runs `app.Handler()`, ends the context only of a handler that started before it, and not of one that started after an earlier shutdown gave up waiting.
  - The context does not end with `c.Context()`, whose deadline and cancellation are not handed on. A handler that flushed keeps running once the Fiber handlers in front of it returned. A middleware that cancels its context as `c.Next()` returns, as the [timeout middleware](./timeout.md) does, would end it there, where a `net/http` server ends the context of a handler that still runs only once the client has left. A handler behind `timeout.New` therefore does not see the deadline either. Over HTTP/2 its context ends once the timeout has answered, because the request is over then.
  - The context ends when the client leaves over [HTTP/2](../api/fiber.md#http2) only: fasthttp tells no handler that, and behind `FiberApp` the cancellation of `r.Context()` is not handed on. It goes on behind the [cache](./cache.md) and [idempotency](./idempotency.md) middleware, which store the response, and behind a [limiter](./limiter.md) with a `Skip` option, which goes by its status.
  - `http.ServerContextKey` holds a value that is no `*http.Server`, as none serves the request, unless one serves the app through `FiberApp` (see below). `httputil.ReverseProxy` looks for a value there before it aborts a response whose upstream broke off. It holds nothing once the response is complete.
- A panic in an adapted handler is recovered and answered by the error handler, as `net/http`'s server recovers one. It no longer reaches the [recover middleware](./recover.md), and no longer takes the process down when that middleware is not installed. The panic is logged with its stack through the [log](../api/log.md) package.
  - The error handler is given an error whose message is `net/http handler panicked`, as the panic said before. `errors.Unwrap` returns what the handler panicked with (that error, or an error made of any other value), and the error has a `Stack() []byte` method.
  - The default error handler answers it with `500 Internal Server Error`, or with the status of a `*fiber.Error` the handler panicked with, as for a panic the recover middleware caught in a Fiber handler. The body is that message either way.
  - An invalid status passed to `WriteHeader` is the exception: as on `net/http`'s server, the panic is logged and the connection is closed without a response, so the error handler does not run.
  - A handler that panics after it flushed has its stream cut instead, and a panic with `http.ErrAbortHandler` ends the exchange without a response, as under `net/http`.
  - A handler that panics after it hijacked the connection has its panic logged, unless it is `http.ErrAbortHandler`, and nothing more: the connection is the handler's, as under `net/http`, and the error handler does not run. A handler that flushed cannot hijack the connection: `Hijack` returns `http.ErrNotSupported` once the response is a stream.
- The `w.Header()` of an adapted handler or middleware starts with the response header the Fiber handlers in front of it set, as it would behind `net/http` middleware. `Set` replaces a field such as the `Access-Control-Allow-Origin` of the [CORS middleware](./cors.md), `Add` appends to one such as `Vary`, and `Del` removes one.
  - `Set-Cookie`, `Content-Type`, `Content-Encoding`, `Content-Length`, `Connection`, `Server`, `Date` and the trailer fields are not in it. A cookie the handler sets is sent next to those set in front of it, and a `Content-Type` it sets replaces the one set in front of it.
  - A field set in front stays as the handler had it when it started its response, with a final `WriteHeader`, the first `Write` or the first `Flush`: later changes to it are ignored, as under `net/http`.
  - A field the handler announces in `Trailer` goes out as under `net/http` too: in the header with the value it had when the response started, if any, and after the body with its last one.
  - A handler that clears the whole header after an interim (`1xx`) response, as `httputil.ReverseProxy` does, is given these fields back unless it called `w.Header()` between the two, where `net/http` leaves them out of the final response. The interim response itself is not sent. A Fiber handler in front can send a `103` with [`c.SendEarlyHints`](../api/ctx.md#sendearlyhints).
  - The error handler that answers a panic of the handler finds the header as it was in front of the handler.
- An adapted handler reads the params of its route with `r.PathValue`, and the route's path as `r.Pattern`. The params go by the names `c.Params` reads them by: `r.PathValue("id")` for `/users/:id`, and the first wildcard and plus parameter as `*` and `+` as well as `*1` and `+1`. `r.Pattern` is the path as registered, with the prefix of its groups, such as `/orgs/:org/repos/:repo`.
  - A value is decoded once, as `net/http`'s `ServeMux` decodes it, whether or not `UnescapePath` is set: `/users/a%20b` reads as `a b`, and `/users/%2570` as `%70`.
  - The names are case-sensitive, as `r.PathValue` reads them, whatever `CaseSensitive` says.
  - `HTTPMiddleware` hands the middleware the params of the route it is mounted on but no `r.Pattern`: the route that serves the request is not chosen yet, as for a middleware in front of a `ServeMux`.
  - `ConvertRequest` sets both, and `r.Pattern` only when it is called from a route's last handler rather than from a middleware. Its request has a context that answers with `c.Locals` as they were when it was called, then with `c.Context()`, and that never ends.
- The request stays intact until the handler returns, not until every goroutine the handler started has: `http.TimeoutHandler` answers `503` at its deadline and returns while the wrapped handler runs on in a goroutine of its own. That handler's `r.Body` fails with `http.ErrBodyReadAfterClose` from then on if the request has a body, as under `net/http`, and its strings, such as `r.URL.Path`, `r.Host` and `r.Header`, are copies, which fasthttp's adaptor makes. A local that is a view of the request, such as a string `c.Get` returned without [`Immutable`](../api/fiber.md#immutable), is no copy and may read as a part of the next request by then: store a copy, as `strings.Clone` makes one. Bound a slow handler with the [timeout middleware](./timeout.md) instead, which leaves the request to the handler, and read what a goroutine of your own needs of the body before the handler returns.
- `HTTPHandler`, `HTTPHandlerFunc` and `HTTPHandlerWithContext` put the original request line back once a buffered handler has returned, or panicked, so `c.OriginalURL()` in a middleware that runs afterwards is unchanged. A handler that flushed or hijacked is still running on the request, so the line is then left as the handler read it; `HTTPMiddleware` and `ConvertRequest` leave it as well.
- A request that `net/http` served over TLS is seen as TLS by Fiber: `c.Scheme()` is `https`, `c.Secure()` is true and `c.RequestCtx().TLSConnectionState()` carries the state from `r.TLS`.
- Behind `FiberHandler`, `FiberHandlerFunc` and `FiberApp`, `c.RequestCtx().LocalAddr()` is the address the `net/http` server took the connection on. The server leaves it in the request's context under `http.LocalAddrContextKey`, and a `net/http` handler the app adapts reads it under the same key. A request no server handed over gets an empty address.
- Behind `FiberHandler`, `FiberHandlerFunc` and `FiberApp`, `c.Context()` carries the values of `r.Context()`, but not its cancellation. Values such as `http.ServerContextKey`, or a trace span or a user a `net/http` middleware in front stored, are there until a handler sets a context of its own with `c.SetContext`. `c.Context()` has no deadline and does not end, as on Fiber's own server, which Fiber's middleware is written for.
  - With the cancellation, the [timeout middleware](./timeout.md) would answer a request whose client left as one that timed out, run its `OnTimeout` and abandon the context, and the storage calls of the [limiter](./limiter.md) and the [cache](./cache.md) would fail halfway.
  - A handler that has to stop when the client leaves can have a `net/http` middleware in front store `r.Context()` itself as a value, and watch that context's `Done()`.
- A request the [timeout middleware](./timeout.md) gave up on behind `FiberHandler`, `FiberHandlerFunc` or `FiberApp` is answered with its timeout response, as on Fiber's own server. Its `fasthttp.RequestCtx` is left to the handler that may still run on it and never goes back to the pool, so no later request shares it and the handler's `c.Context()` keeps reporting the timeout.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` reset the pooled `fasthttp.RequestCtx` as soon as its request is served, as Fiber's own server does, the request before the response. A request value that implements `io.Closer`, such as one `c.Locals` holds, is therefore closed when its own request ends, not when a later request gets the pooled context. A pooled context holds nothing of the request before: not its values, its bodies or its TLS state.
  - What a value still writes to the response as it is closed reaches no response.
  - Fiber's own server has written the response before it closes the values, while the `net/http` server sends what it still buffers once the handler has returned. A `Close` that takes long therefore holds back the response of its own request.
  - When an adapted `net/http` handler outlives the response, as it does once the client has left (see above), its request's context is reset when that handler returns. Its values are closed then and not under the handler, and the context is not pooled. That happens on a goroutine of its own, which the `net/http` server does not wait for, and a `Close` that panics there is recovered and logged with its stack.
  - The context of a request the timeout middleware gave up on, and a hijacked one, are left as they are (see above and below).
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` close the body stream of a response to a `HEAD` request unread, as Fiber's own server does: `net/http` discards a `HEAD` body, so a stream writer or an [SSE](./sse.md) `Handler` would otherwise run with every write succeeding.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` write a streamed response (`c.SendStream`, `c.SendStreamWriter`, `c.SendFile`, the [SSE](./sse.md) middleware) as it is produced. They write at most 32 KiB at a time to whichever `http.ResponseWriter` the `net/http` middleware in front passes on, and close the stream at the first write or flush that fails.
  - They flush after every write through `http.ResponseController`, which reaches the server's `Flush` through a wrapper with a `Flush` or an `Unwrap` method. With `c.Response().ImmediateHeaderFlush` set, they flush the header before the stream has its first byte, as Fiber's own server does.
  - A stream whose read fails, such as an upstream body that breaks off, ends the exchange as a dropped request is ended (`panic(http.ErrAbortHandler)`, see below). Fiber's own server closes the connection without the end of the body then, where `net/http` would end what was written as a whole response, which the client would take for one.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` send the trailer fields of a response after its body, as Fiber's own server does. That covers those a handler announced with `c.Response().Header.SetTrailer` and set on a stream or a body, before or as it ended, and those of a `net/http` handler the app adapts, announced in `Trailer` or added under `http.TrailerPrefix`. They follow a body written to its end, not one that was cut short.
  - `net/http` sends them with a chunked HTTP/1.1 response and over HTTP/2. On HTTP/1.1, a body Fiber holds whole therefore goes out chunked, without the `Content-Length` a handler set for it, as from Fiber's own server.
  - A stream whose length the handler gave, as with `c.SendStream(r, size)`, keeps that length on both servers, and so has no trailer fields on HTTP/1.1. Over HTTP/2 it has both.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` hand `net/http` a `Content-Length` the response stores only as the length of the body they write, as Fiber's own server sends it ([RFC 9110 Section 8.6](https://www.rfc-editor.org/rfc/rfc9110#section-8.6)). A stored length is that of the body the response was given first: the upstream's, when the [compress middleware](./compress.md) encodes a response the [proxy middleware](./proxy.md) read, or a handler's, when a later middleware rewrites the body. `net/http` takes the field at its word, writes none of a body longer than it says and closes the connection on a shorter one, so the adaptor sets it to the length of the body it writes. The stored length stays where no body is sent by rule, for a `HEAD` request answered without one and for a `304 Not Modified`, and with a streamed response, which declares its own. A response that stores no `Content-Length` is framed by `net/http`.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` send a `Date` that a handler set, or that the [cache](./cache.md) middleware stored, as `net/http` does. Fiber's own server puts its own in its place unless [`DisableDefaultDate`](../api/fiber.md#disabledefaultdate) is set.
- `c.Drop` behind `FiberHandler`, `FiberHandlerFunc` or `FiberApp` ends the exchange without a response, as on Fiber's own server, also when the timeout middleware's `OnTimeout` calls it: the adaptor panics with `http.ErrAbortHandler`, for which a `net/http` server closes the connection or resets the HTTP/2 stream without logging. A caller outside a server, such as a test with an `httptest.ResponseRecorder`, sees that panic. `c.End` sends its response at once, as on Fiber's own server, but the exchange ends when the handlers return.
- `c.Hijack` is not available behind `FiberHandler`, `FiberHandlerFunc` or `FiberApp`: the connection belongs to the `net/http` server, so the hijack handler never runs and the request is ended like a dropped one. So is one for which an adapted `net/http` handler hijacked the connection or aborted with `http.ErrAbortHandler`. The connection such a handler was given carries no bytes, and a write to it fails with `net.ErrClosed` once the request has ended. The hijacked `fasthttp.RequestCtx` does not go back to the pool.
- For a request that reaches Fiber through `FiberHandler`, `FiberHandlerFunc` or `FiberApp`, `c.StartTime()` marks the moment the adaptor took the request over, not the moment the `net/http` server began reading it, so `c.Elapsed()` leaves out the time spent before the handler was called.
- Both parsers read the headers: `Header.Get` returns the first field line even when it is empty, `c.Get` the first line that holds a value, or the last line for `User-Agent`. A `net/http` guard should strip a header or check every value rather than compare `Header.Get` with the empty string; see the caution in the `FiberApp` section above.
- `HTTPMiddleware` routes the request the wrapped middleware hands to `next`, including a rewritten `r.URL` such as the one `http.StripPrefix` produces. A path left without its leading slash, as by `http.StripPrefix("/api/", h)`, is routed with the slash. An edit of the query alone leaves `c.Path()` as it is. A rewritten path is routed as the middleware spells it, where a byte the client sent raw is escaped (`/api/über` becomes `/%C3%BCber`), so mount a guard for it behind the middleware. The middleware must call `next` before it flushes or hijacks the response; after that the response has left Fiber's hands and the call is ignored.
- `HTTPMiddleware` copies `r.Method`, `r.Host` and `r.Header`, as the wrapped middleware hands them to `next`, back onto the Fiber request, so a header it replaces or deletes (`r.Header.Set`, `r.Header.Del`) is replaced or gone for the handlers behind it, `c.IPs()` included. An `r.Host` it leaves alone keeps the `Host` header an earlier Fiber handler set. A changed `r.Method` reaches only the raw request (`c.Request().Header.Method()`): `c.Method()` and the route that is running keep the method the request was routed with, so a rewrite does not move it to another method's handlers. `Content-Length` and `Transfer-Encoding` are not copied back, so the body framing stays as received. Fiber drops the trailer section of a chunked request as the request arrives or, with `StreamRequestBody`, once its body has been read, so `r.Trailer` is empty and a trailer cannot stand in for a header the middleware removed or replaced. A `Connection` field written as several entries is joined with commas, and a `close` token anywhere in it closes the connection once the response is sent. On a request with more than 64 header lines, the headers are rebuilt in one pass instead of deleted one by one, so `c.Request().Header.RawHeaders()` is empty for the handlers behind it; `c.IP()` and `c.IPs()` still read a forwarding chain in the order it was received.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` route `r.RequestURI`, the request line as `net/http` received it, so a raw `/über` or `/a|b` is routed and its params are read as a Fiber server would read them. When `r.URL` no longer says what that line says, or there is no such line, they route the request line `net/http` would write for `r.URL` instead: the path an `http.StripPrefix` in front of them rewrote, the URL of a request built in code, which has no `RequestURI` at all, and, for a `CONNECT` request in the authority form, the authority rather than the `/` that `r.URL.RequestURI()` reads for it: `r.URL.Opaque` when set, else `r.Host`, else `r.URL.Host`, the order in which `net/http` itself writes such a request. A path that `http.StripPrefix` left without its leading slash, as `http.StripPrefix("/api/", h)` does, is routed with the slash, so `c.OriginalURL()` begins with `/` for it. A `#` in either line is routed as `%23`: `net/http` reads no fragment in a request line, so `/admin#x` is the path `/admin#x` and `?q=1#x` the query `q=1#x`, where Fiber's own server answers `400 Bad Request`. `c.OriginalURL()` shows the `%23`.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` take the host from `r.Host` alone, as `net/http` does, and do not copy a `Host` entry of `r.Header`, which `net/http`'s HTTP/2 server leaves there for a `host` field sent next to `:authority`.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` give the request the `Content-Length` of the body they read, not the one `r.Header` holds. A `net/http` handler in front that replaces the body, as one that decompresses does, may leave the length of the body it took. `c.Request().Header.ContentLength()` and the `r.ContentLength` of a `net/http` handler the app adapts therefore match `c.BodyRaw()`, the body as it was read; `c.Body()` decodes it by its `Content-Encoding`.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` answer `400 Bad Request`, as Fiber's own server does, for a request line `net/http` reads as an opaque URL, a scheme with neither authority nor path behind it such as `GET http:admin/users`, for a target with a space, which `net/http` lets through over HTTP/2, for a `Host` fasthttp cannot parse, such as `example.com:x` or `a:b:c`, for two `Content-Type` lines that differ, and over HTTP/2 for a method that is no token, which `net/http` lets through as well. A request without a `Host` is handed on.
- The app's `Use` middleware and its `ErrorHandler` run for a request that is refused, as on Fiber's own server: with `400`, with `413` for a body over `BodyLimit` or over the limit of an `http.MaxBytesHandler` in front, with `400` or `408` for a body that breaks off or stalls, and with `431` for too many trailers.
- An adapted `net/http` handler or middleware mounted with `Use` also runs for a request the server refused while it read the body (see [Errors Before a Handler Runs](../guide/error-handling.md#errors-before-a-handler-runs)). Unless the method is `GET` or `HEAD`, a read of `r.Body` then fails with `io.ErrUnexpectedEOF`, also for the request `ConvertRequest` returns, and `r.ContentLength` is `-1`, as for an upload that breaks off, so a handler that forwards or stores the body does not take it for an empty one.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` answer `400 Bad Request` as well for a path whose dot segments `net/http` may resolve to another path than Fiber does, so that a `net/http` handler in front that picks requests by their path sees the one Fiber routes:
  - A `.` or `..` segment spelled with an escape, as in `/a/%2e%2e/b` or `/a%2F..`: `http.ServeMux` takes it for a name, where Fiber decodes it.
  - A `..` segment behind an empty segment or an escaped slash, as in `/a//../b` or `/a%2Fb/../c`: `path.Clean(r.URL.Path)` merges the empty segment and counts the escaped slash as a slash, where Fiber keeps both.
  - Any dot segment of a `CONNECT` request, whose path `http.ServeMux` does not clean.

  Every other dot segment, as in `/a/../b`, is resolved as on Fiber's own server. A handler in front therefore has to compare the cleaned path, as `http.ServeMux` does, and to allow for the letter case and the trailing slash, which the router ignores by default. Fiber also keeps an empty segment that `path.Clean` drops, so `/b//c` is not `/b/c` to it: if the app has a route for such a path, the handler in front has to look for `//` as well. With [`UnescapePath`](../api/fiber.md#unescapepath) the router reads `%2F` as a slash too, which `http.ServeMux` takes for part of a name: compare `path.Clean(r.URL.Path)` then.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` pass repeated lines of a header such as `X-Forwarded-For` on as repeated lines, which `c.IP()`, `c.Scheme()` and the proxy middleware read in the order `net/http` received them even after a header line was removed (a line a handler adds follows the received ones, whether `net/http` received one line or several), and `c.Protocol()` reports the version the request arrived with (`HTTP/1.0`, `HTTP/1.1`, `HTTP/2` or `HTTP/3`). The client address comes from `r.RemoteAddr`: a host without a port gets port `80`, and behind a Unix socket listener it is the listener's own address, which holds no client IP. An address that is empty or no IP address does not fail the request; `c.IP()` is then an empty string. A name is not looked up. `c.SendEarlyHints` does not panic, but its `103` interim response is discarded because there is no client connection to write it to; the `Link` headers still reach the final response.
- `HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext`, `HTTPMiddleware`, `ConvertRequest` and a `net/http` handler registered as a route hand on the lines of a repeated header in `r.Header` in the order they were received, as `c.IP()` reads them, also after a header line was removed. A line your application added follows the received ones.
- `FiberApp` applies the app's [`GETOnly`](../api/fiber.md#getonly), which `net/http`'s server knows nothing of: any method other than `GET` and `HEAD` is answered `405 Method Not Allowed` with `Allow: GET, HEAD` by the error handler, as on Fiber's own server. Its body is not read, and no middleware or route handler runs for it.
- `FiberApp` applies [`ServerHeader`](../api/fiber.md#serverheader), [`DisableDefaultDate`](../api/fiber.md#disabledefaultdate), [`DisableDefaultContentType`](../api/fiber.md#disabledefaultcontenttype) and [`DisableHeaderNormalizing`](../api/fiber.md#disableheadernormalizing) to its responses. [`StreamRequestBody`](../api/fiber.md#streamrequestbody) has no effect: the request body is read whole, within `BodyLimit`, before the handlers run. Settings of the connection, such as `DisableKeepalive`, `ReadBufferSize` and the timeouts, are up to the `net/http` server. A write deadline that a handler sets, for example with `http.ResponseController`, takes the place of that server's `WriteTimeout`.
- `FiberHandler`, `FiberHandlerFunc` and `FiberApp` answer `431 Request Header Fields Too Large` for a request whose `Trailer` field announces more than 16 fields, as Fiber's own server does. `net/http` keeps that field in `r.Header` for a request that is not chunked. A field within that limit is dropped, as Fiber's own server drops it: no trailer section follows the body, and a header it names, such as `CF-Connecting-IP`, stays a header that `c.Get` and `c.IP()` read.

## Summary

The `adaptor` package lets Fiber and `net/http` interoperate so you can:

- Convert handlers and middleware in both directions
- Run Fiber apps inside `net/http`
- Convert `fiber.Ctx` to `http.Request`
- Propagate Fiber's user context into adapted `net/http` handlers
