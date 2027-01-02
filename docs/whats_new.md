---
id: whats_new
title: 🆕 What's New in v3
sidebar_position: 1.5
toc_max_heading_level: 4
---

## 🎉 Welcome

This guide covers the most important changes in Fiber `v3` and how to migrate your existing Fiber `v2` applications to Fiber `v3`.

### 🛠️ Migration tool

Fiber v3 introduces a migration helper in the Fiber CLI. Install the CLI and let
it update your project automatically:

```bash
go install github.com/gofiber/cli/fiber@latest
fiber migrate --to v3
```

See the [migration guide](#-migration-guide) for more details and options.

The changes in Fiber `v3` fall into these areas:

- [🚀 App](#-app)
- [🎣 Hooks](#-hooks)
- [🚀 Listen](#-listen)
- [🗺️ Router](#-router)
- [🧠 Context](#-context)
- [📎 Binding](#-binding)
- [🔬 Extractors Package](#-extractors-package)
- [🧪 Fibertest package](#-fibertest-package)
- [🔄️ Redirect](#-redirect)
- [🌎 Client package](#-client-package)
- [🧰 Generic functions](#-generic-functions)
- [🛠️ Utils](#utils)
- [🧩 Services](#-services)
- [📃 Log](#-log)
- [📦 Storage Interface](#-storage-interface)
- [🧬 Middlewares](#-middlewares)
  - [Important Change for Accessing Middleware Data](#important-change-for-accessing-middleware-data)
  - [Adaptor](#adaptor)
  - [BasicAuth](#basicauth)
  - [Cache](#cache)
  - [CORS](#cors)
  - [CSRF](#csrf)
  - [Compression](#compression)
  - [EarlyData](#earlydata)
  - [EncryptCookie](#encryptcookie)
  - [Favicon](#favicon)
  - [Filesystem](#filesystem)
  - [Healthcheck](#healthcheck)
  - [IPFilter](#ipfilter)
  - [KeyAuth](#keyauth)
  - [Logger](#logger)
  - [Monitor](#monitor)
  - [OpenAPI [Beta]](#openapi)
  - [Proxy](#proxy)
  - [Recover](#recover)
  - [Session](#session)
  - [SSE](#sse)
- [🔌 Addons](#-addons)
- [📋 Migration guide](#-migration-guide)

## Dropping support for old Go versions

Fiber `v3` requires Go `1.26` or later. Update your toolchain to `1.26+` before upgrading, so that the module `go` directive and the standard library features match the new minimum version.

## 🚀 App

Changes to the Fiber app include:

- **Listen**: The `Listen` method has been unified with the configuration.
- **Static**: The `Static` method has been removed and its functionality has been moved to the [static middleware](./middleware/static.md).
- **app.Config properties**: Several properties have been moved to the listen configuration:
  - `DisableStartupMessage`
  - `EnablePrefork` (previously `Prefork`)
  - `EnablePrintRoutes`
  - `ListenerNetwork` (previously `Network`)
- **Trusted Proxy Configuration**: The `EnabledTrustedProxyCheck` has been moved to `app.Config.TrustProxy`, and `TrustedProxies` has been moved to `TrustProxyConfig.Proxies`. `ProxyHeader` must also be set to read client IPs from proxy headers (e.g., `X-Forwarded-For`).
- **XMLDecoder Config Property**: The `XMLDecoder` property has been added to allow usage of 3rd-party XML libraries in XML binder.
- **InlineCompression Config Property**: Opt-in flag that compresses the `gzip`, `deflate` and `br` responses of the [compress middleware](./middleware/compress.md) on the goroutine serving the request instead of a worker goroutine. It is faster on a server with idle CPUs and costs stack memory per connection. See [`InlineCompression`](./api/fiber.md#inlinecompression).
- **DecompressedBodyLimit Config Property**: Sets how large a compressed request body may get once `c.Body()`, a binder or a form method has decompressed it, less or more than `BodyLimit`, which bounds it unless you set this. A negative value turns decompression off: compressed bodies are answered `415 Unsupported Media Type`. See [`DecompressedBodyLimit`](./api/fiber.md#decompressedbodylimit).
- **SkipUnmatchedRoutes Config Property**: Opt-in flag that answers requests with no matching route with `404`/`405` before the middleware chain runs. Middleware (loggers, static or catch-all responders) does not run for these requests; CORS preflight requests are exempt so cors middleware keeps working. Customize the responses via `ErrorHandler`.
- **StreamRequestBody**: A `multipart/form-data` body is no longer parsed by the server before the handlers run, as if
  `DisablePreParseMultipartForm` were set: the pre-parse ignored `BodyLimit` and stored an upload of any declared length
  before a middleware could refuse it. `FormFile`, `MultipartForm` and `Bind().Form()` parse it on demand within
  `BodyLimit`, so an app that takes larger uploads this way has to raise the limit or read `BodyStream()`. `Body()`,
  `BodyRaw()` and `FormValue()` now read a streamed body within `BodyLimit` too and answer a larger one
  `413 Request Entity Too Large` while no response body was written, and the body binders fail on it; only `BodyStream()` reads past the limit.
  `Bind().All()` reads the body only when the request has a `Content-Type`. `net/http` handlers, registered directly or
  through the adaptor, and `adaptor.ConvertRequest` answer a streamed body larger than `BodyLimit` with `413` as well,
  and the cache middleware leaves a request whose streamed body is chunked or longer than `BodyLimit` uncached instead
  of reading it to build the key. The logger's `${body}` and `${form:}` read it within `BodyLimit` too, without
  changing the handler's response. The pprof middleware refuses a streamed body larger than `BodyLimit` with `413`. A
  failed read of a streamed body is an error for `Body()` and the body binders also when the body declared its
  length, and a multipart body that failed to parse is not read again: `MultipartForm`, `FormFile` and `Bind().Form()`
  return the same error on every later call. A `fasthttp.RequestHandler` route still reads the stream unbounded.
  `c.Request().Body()` is empty once a handler has read the stream or sent `c.Request()` with a fasthttp client of its
  own, now also for a body of up to 8 KiB.
- **Request bodies**: The memory a request body takes grows with the data that has arrived. It used to be the whole
  length the client declared, up to `BodyLimit`, before any of it was there. Handlers find the body in memory as before.
  [`StartTime`](./api/ctx.md#starttime) is now taken before the body is read, unless that is a multipart form, so
  `Elapsed` counts the time a client takes to send it. With `ReduceMemoryUsage`, a connection keeps its read buffer while
  the handler of a request runs, and one over TLS or on Windows also
  [while it is idle](./guide/faster-fiber.md#what-it-changes).
- **BodyLimit**: A client that is still sending a body over the limit now gets the `413 Request Entity Too Large`. The
  server used to close the connection right after the response, which resets it, and browsers and other clients reported
  a network error instead. It now drops the rest of the body for up to 30 seconds, or `ReadTimeout` if that is shorter.
  With `StreamRequestBody`, it does the same after a handler that has not read all the body, so the client also gets a
  `401` that a handler sends while the upload still runs. This does not reach a streamed response that says
  `Connection: close`, where the server cannot tell whether the response still reads the body, so that early answer can
  be lost, as before.
- **Buffer sizes**: The default `ReadBufferSize` and `WriteBufferSize` are now `8192` bytes (they were `4096` in v2). The read buffer also limits the size of the request headers, so requests with larger headers or cookies are accepted by default. Set either field to keep a different size.
- **CompressedFileSuffixes**: `New` now fills missing or empty `gzip`, `br` and `zstd` entries from Fiber's defaults and validates the configured ones instead of passing the map to fasthttp unchanged. A config that repeats a suffix case-insensitively (`.gz` and `.GZ` name the same file on Windows and macOS), sets an unknown key such as `brotli`, or uses a suffix that is only whitespace or contains a path separator or `..` now panics at startup. Filling the missing entries fixes a silent no-op: fasthttp used to discard a whole map that missed an entry, left one empty or repeated a suffix exactly, and fall back to its global `.fasthttp.*` suffixes. Rejecting the other configs is a breaking validation change: fasthttp passed them through unchanged, so they could previously stay active. The suffixes only name files that you compressed ahead: the server writes no file under them, and looks for none under the defaults.

### New Methods

- **RegisterCustomBinder**: Allows for the registration of custom binders.
- **RegisterCustomConstraint**: Allows for the registration of custom constraints.
- **NewWithCustomCtx**: Initialize an app with a custom context in one step.
- **State**: Provides a global state for the application, which can be used to store and retrieve data across the application. Check out the [State](./api/state) method for further details.
- **SharedState**: Introduces storage-backed app state for prefork-safe/multi-process coordination via `Config.SharedStorage`, with optional `Config.SharedStatePrefix` namespacing, codec-aware helpers (`SetJSON`, `SetMsgPack`, `SetCBOR`, `SetXML`, matching getters, and `WithContext` variants), empty-key no-op handling, and `Reset`/`Close` passthrough helpers.
- **NewErrorf**: Allows variadic parameters when creating formatted errors.
- **GetBytes / GetString**: Helpers that detach values only when `Immutable` is enabled and the data still references request or response buffers. Access via `c.App().GetString` and `c.App().GetBytes`.
- **ReloadViews**: Lets you re-run the configured view engine's `Load()` logic at runtime, including guard rails for missing or nil view engines so development hot-reload hooks can refresh templates safely.
- **Render**: Renders a template through the configured view engine to any `io.Writer`, applying `Config.ViewsLayout` unless you pass layouts, and returns `ErrNoViewEngineConfigured` when no engine is set. See [Render](./api/app.md#render).

#### Custom Route Constraints

Custom route constraints enable you to define your own validation rules for route parameters.
Use `RegisterCustomConstraint` to add a constraint type that implements the `CustomConstraint` interface.

<details>
<summary>Example</summary>

```go
type UlidConstraint struct {
    fiber.CustomConstraint
}

func (*UlidConstraint) Name() string {
    return "ulid"
}

func (*UlidConstraint) Execute(param string, args ...string) bool {
    _, err := ulid.Parse(param)
    return err == nil
}

app.RegisterCustomConstraint(&UlidConstraint{})

app.Get("/login/:id<ulid>", func(c fiber.Ctx) error {
    return c.SendString("User " + c.Params("id"))
})
```

</details>

### Removed Methods

- **Mount**: Use `app.Use()` instead.
- **ListenTLS**: Use `app.Listen()` with `tls.Config`.
- **ListenTLSWithCertificate**: Use `app.Listen()` with `tls.Config`.
- **ListenMutualTLS**: Use `app.Listen()` with `tls.Config`.
- **ListenMutualTLSWithCertificate**: Use `app.Listen()` with `tls.Config`.

### Method Changes

- **Test**: The `Test` method has replaced the timeout parameter with a configuration parameter. `0` or lower represents no timeout.
- **Listen**: Now has a configuration parameter.
- **Listener**: Now has a configuration parameter.

### Custom Ctx Interface in Fiber v3

Fiber v3 introduces a customizable `Ctx` interface, so developers can extend and modify the context to fit their needs.

#### Idea Behind Custom Ctx Classes

A custom `Ctx` lets developers extend the default context with methods and properties for the specific requirements of their application, which makes application-specific logic easier to implement.

#### NewWithCustomCtx

`NewWithCustomCtx` creates the application and sets the custom context factory at initialization time.

```go title="Signature"
func NewWithCustomCtx(fn func(app *App) CustomCtx, config ...Config) *App
```

<details>
<summary>Example</summary>

```go
package main

import (
    "log"
    "github.com/gofiber/fiber/v3"
)

type CustomCtx struct {
    fiber.DefaultCtx
}

func (c *CustomCtx) CustomMethod() string {
    return "custom value"
}

func main() {
    app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
        return &CustomCtx{
            DefaultCtx: *fiber.NewDefaultCtx(app),
        }
    })

    app.Get("/", func(c fiber.Ctx) error {
        customCtx := c.(*CustomCtx)
        return c.SendString(customCtx.CustomMethod())
    })

    log.Fatal(app.Listen(":3000"))
}
```

This example creates a `CustomCtx` with an extra `CustomMethod` and initializes the app with `NewWithCustomCtx`.

Routing does not go through an overridden `Path`: routes are matched, and the mounted app whose `ErrorHandler` and views apply is picked, by the path Fiber normalized for the request. A mount with a parameter in its prefix, or one on a `Domain` whose host the request does not match, no longer picks them for a request it did not serve.

</details>

### Configurable TLS Minimum Version

The minimum TLS version is now configurable, for TLSAutoCert and the server listener alike.

```go
app.Listen(":444", fiber.ListenConfig{TLSMinVersion: tls.VersionTLS12})
```

#### TLS AutoCert support (ACME / Let's Encrypt)

Fiber now has built-in support for automatic certificate management with Let's Encrypt and any other ACME-based provider.

```go
// Certificate manager
certManager := &autocert.Manager{
    Prompt: autocert.AcceptTOS,
    // Replace with your domain name
    HostPolicy: autocert.HostWhitelist("example.com"),
    // Folder to store the certificates
    Cache: autocert.DirCache("./certs"),
}

app.Listen(":444", fiber.ListenConfig{
    AutoCertManager:    certManager,
})
```

### MIME Constants

`MIMEApplicationJavaScriptCharsetUTF8` has been removed. Use `MIMETextJavaScriptCharsetUTF8` instead. `MIMEApplicationJavaScript` is still defined, but prefer `MIMETextJavaScript` for new code.

### Protocol error responses

Requests that the server refuses before routing, because of how they are framed or which method they use, are answered as [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110) and [RFC 9112](https://www.rfc-editor.org/rfc/rfc9112) ask:

- **`GETOnly`**: the `405 Method Not Allowed` sent for any other method now carries `Allow: GET, HEAD`, as every 405 must. Middleware registered with `Use` no longer runs for such a request: a handler that ends the chain, such as a proxy, used to carry out the method the client was told was not allowed.
- **Unknown transfer coding**: a request whose `Transfer-Encoding` names a coding the server cannot decode (`gzip, chunked`, say) is answered `501 Not Implemented`; it used to be `400 Bad Request`, and the body no longer repeats the start of the request. A malformed message, such as a repeated `Transfer-Encoding` field or the field on an HTTP/1.0 request, is still `400`, and so is every one of these when `app.Server().SecureErrorLogMessage` is set, because fasthttp then no longer says which coding it saw.
- **Method that is not a token**: a request line whose method is not a token, such as `GE(T`, is malformed and answered `400 Bad Request`, with the status message as its body; earlier v3 releases answered `501 Not Implemented`. A well-formed method Fiber does not know, such as `FOO`, still gets `501`.
- **Malformed request**: every other request the parser refuses as malformed, such as a header line without a colon, a repeated `Content-Length` or a forbidden field in `Trailer`, is answered `400 Bad Request` with the status message as its body, and the `ErrorHandler` receives `fiber.ErrBadRequest`. The body used to be the parser's message, which quotes the bytes the server had read: the request line, the header fields, those a reverse proxy in front added among them, and the start of the body.
- **Status from the parser's error**: the status follows the error the parser reported, not text found anywhere in its message, so request bytes the message quotes, such as a malformed trailer, no longer turn a `400 Bad Request` into a `501` or a `408`.
- **Invalid `Host`**: a request whose `Host` header holds a byte no host in a URI may hold, such as `<`, `"` or one outside ASCII, or an IPv6 address with a zone (`[fe80::1%25eth0]`), is answered `400 Bad Request` before any handler runs, as [RFC 9112, Section 3.2](https://www.rfc-editor.org/rfc/rfc9112#section-3.2) requires; it used to be served. Underscores, sub-delimiters, percent-encoded bytes and an empty port are valid and still served. The `Host` header of an absolute-form request (`GET http://example.com/ HTTP/1.1`) is ignored and not checked.
- **Comma in the host behind a proxy**: a request from a trusted proxy that has an `X-Forwarded-Host` and a comma in its own host is answered `400 Bad Request` before any handler runs. `c.Host()` would read the part before the comma, while an upstream and `net/http` handlers see the whole name.
- **Middleware run for a refused request**: the body that middleware registered with `Use` wrote is dropped before the `ErrorHandler` runs, so an `ErrorHandler` that keeps a body, as `c.SendStatus` does, no longer sends a catch-all's answer with the refusal status, and `static` serves no file for such a request. Route handlers are skipped for it, and a guard registered as a route with them. Its trailer section is dropped before the chain runs, as for a request that is served. When there is a chain or a custom `ErrorHandler`, they run on a `fasthttp.RequestCtx` of their own, whose answer is copied to the connection's, so a handler that times the request out there, such as one wrapped in `timeout.New`, leaves the client with its timeout response. When the server refuses a request whose method is not in `RequestMethods`, `c.RestartRouting()` in the `ErrorHandler` returns `fiber.ErrNotImplemented`.
- **Failed TLS handshake**: neither middleware registered with `Use` nor the `ErrorHandler` runs for a TLS connection whose handshake failed, such as one from a client without the certificate `CertClientFile` requires, or plain HTTP sent to the TLS port. No request arrived on it, and both used to run for a made-up `GET /`.
- **ALPN with `CertFile` and `CertKeyFile`**: the TLS config Fiber builds from a certificate file names `http/1.1` as its ALPN protocol, as the one for `AutoCertManager` already did. A client that offers `http/1.1` has it selected, and a client that offers only protocols the server does not speak, such as `h2` without [`HTTP2`](./api/fiber.md#http2), now fails the handshake with `no_application_protocol` ([RFC 7301, Section 3.2](https://www.rfc-editor.org/rfc/rfc7301#section-3.2)); its bytes used to be read as an HTTP/1.1 request and answered `400`, the confusion between protocols that [RFC 9325, Section 3.8](https://www.rfc-editor.org/rfc/rfc9325#section-3.8) has servers rule out. A client that sends no ALPN extension is served as before, and `TLSConfigFunc` can change `NextProtos`.
- **`Content-Length` together with `Transfer-Encoding`**: the request is processed as before, by its `Transfer-Encoding` or, when the field says `identity`, which fasthttp ignores, by its `Content-Length`, and the connection is now closed after the response (`Connection: close`). The two fields are how a request-smuggling message looks, and the bytes behind it on the connection may belong to a request that another recipient framed differently. Fiber installs this check right before the server it starts begins to serve (`Listen`, `Listener`, `Test`), and keeps the `HeaderReceived` callback you set on `app.Server()` up to then, in `ListenConfig.BeforeServeFunc` too. A callback you set again between two starts is wrapped at the next one. The same holds for a `ConnState` callback, which Fiber wraps to drop the `ClientHelloInfo` the `TLSHandler` keeps for a closed connection: one set in an `OnListen` hook or `BeforeServeFunc` no longer replaces that wrapper. A `fasthttp.Server` of your own that serves `app.Handler()` needs the same check in its own `HeaderReceived` callback.
- **Responses during a shutdown**: a response written once `Shutdown`, `ShutdownWithTimeout`, `ShutdownWithContext` or a `GracefulContext` has begun a shutdown carries `Connection: close`, as a sender that is about to close a connection should send ([RFC 9112, Section 9.6](https://www.rfc-editor.org/rfc/rfc9112#section-9.6)). Before, a server that had begun to stop closed the connection after such a response without saying so, and a client that already had its next request on the way lost it. Until the server begins to stop, connection upgrades and responses to uploads that may not have been read to the end [leave the field out](./api/fiber.md#server-shutdown). A handler registered with `c.Hijack` is not called for such a response once the server has begun to stop.
- **`ShutdownSignal`**: `app.ShutdownSignal()` returns a channel that is closed while a shutdown of the app runs, from the end of its `OnPreShutdown` hooks and any `ShutdownDelay` until the server has shut down, so a handler that blocks can return in time for the shutdown, which waits for every connection.

### Default error handler

`DefaultErrorHandler` removes the `Content-Encoding` a handler set before it failed. The error message is sent as plain text without a content coding, so a client told that it was `gzip` could not read it ([RFC 9110, Section 8.4](https://www.rfc-editor.org/rfc/rfc9110#section-8.4)).

## 🎣 Hooks

Changes to the Fiber hooks include:

- Added new shutdown hooks to provide better control over the shutdown process:
  - `OnPreShutdown`: executes before the server starts shutting down
  - `OnPostShutdown`: executes after the server has shut down and receives any shutdown error
  - `OnPreStartupMessage`: executes before the startup message is printed, so the banner and info entries can be customized
  - `OnPostStartupMessage`: executes after the startup message is printed or skipped, for post-startup logic
- Replaced `OnShutdown` with the new pre/post shutdown hooks
- Improved shutdown hook execution order and reliability
- Added mutex protection for hook registration and execution
- The `OnRoute`, `OnName`, `OnGroup` and `OnGroupName` hooks of a mounted app receive its routes and groups as the top-level app serves them, with the mount path in `Params` and `URL` too. A route served at `/api/Users/:ID` used to be reported as `/api/users/:id`. See [OnRoute](./api/hooks.md#onroute).

Important: When using shutdown hooks, ensure app.Listen() is called in a separate goroutine:

```go
// Correct usage
go app.Listen(":3000")
// ... register shutdown hooks
app.Shutdown()

// Incorrect usage - hooks won't work
app.Listen(":3000") // This blocks
app.Shutdown()      // Never reached
```

## 🚀 Listen

Changes to Fiber's listen API include:

- Removed `OnShutdownError` and `OnShutdownSuccess` from `ListenConfig` in favor of using the `OnPostShutdown` hook, which receives the shutdown error

```go
app := fiber.New()

// Before - using ListenConfig callbacks
app.Listen(":3000", fiber.ListenConfig{
    OnShutdownError: func(err error) {
        log.Printf("Shutdown error: %v", err)
    },
    OnShutdownSuccess: func() {
        log.Println("Shutdown successful")
    },
})

// After - using OnPostShutdown hook
app.Hooks().OnPostShutdown(func(err error) error {
    if err != nil {
        log.Printf("Shutdown error: %v", err)
    } else {
        log.Println("Shutdown successful")
    }
    return nil
})
go app.Listen(":3000")
```

- Added support for Unix domain sockets via `ListenerNetwork` and `UnixSocketFileMode`

```go
// v2 - Requires manual deletion of old file and permissions change
app := fiber.New(fiber.Config{
    Network: "unix",
})

os.Remove("app.sock")
app.Hooks().OnListen(func(fiber.ListenData) error {
    return os.Chmod("app.sock", 0770)
})
app.Listen("app.sock")

// v3 - Fiber does it for you
app := fiber.New()
app.Listen("app.sock", fiber.ListenConfig{
    ListenerNetwork:    fiber.NetworkUnix,
    UnixSocketFileMode: 0770,
})
```

  On Linux and FreeBSD 14.3 or later, the socket file is created without permissions that `UnixSocketFileMode` leaves out. On other systems the mode is set right after the file is created, so a permissive umask applies until then.

- Added `TLSConfig` to `ListenConfig` so external providers can supply certificates via `GetCertificate`. Prefer `TLSConfig` when configuring TLS; when set, it is cloned and takes precedence over other TLS fields.

```go
app := fiber.New()
app.Listen(":443", fiber.ListenConfig{
    TLSConfig: &tls.Config{
        GetCertificate: func(info *tls.ClientHelloInfo) (*tls.Certificate, error) {
            return myProvider.Certificate(info.ServerName)
        },
    },
})
```

- Added `HTTP2` to `ListenConfig`, which serves HTTP/2 next to HTTP/1.1 on the same TLS port. Go's `net/http` server reads the HTTP/2 requests, and HTTP/1.1 stays on fasthttp. `MaxConcurrentStreams` limits the requests a client can run at once on a connection. See [HTTP/2](./api/fiber.md#http2).

- Added `ShutdownDelay` to `ListenConfig` and `app.IsShuttingDown()`, for deploys that drop no requests. After a shutdown begins, the readiness check can fail while the server keeps serving for the length of the delay, so a load balancer stops sending requests before the server stops accepting them. The delay is off by default and does not count toward `ShutdownTimeout`. See [Shutdown behind a load balancer](./api/fiber.md#shutdown-behind-a-load-balancer).

```go
app.Get(healthcheck.ReadinessEndpoint, healthcheck.New(healthcheck.Config{
    Probe: func(c fiber.Ctx) bool { return !c.App().IsShuttingDown() },
}))

app.Listen(":3000", fiber.ListenConfig{
    GracefulContext: ctx,
    ShutdownDelay:   15 * time.Second, // keep serving
    ShutdownTimeout: 10 * time.Second, // then finish the running requests
})
```

- A shutdown of the prefork master now stops its children too, and lets them finish their requests. Kubernetes and `docker stop` signal only the master, which used to keep its children running until the app was killed. `Shutdown` and `Listen` return in the master once the children are gone, and `Listen` returns `nil`. The time limit of the shutdown applies to the children, and `PreforkShutdownGracePeriod` starts when it is reached. See [Prefork](./api/fiber.md#prefork).

- Expanded `ListenData` with versioning, handler, process, and PID metadata, plus dedicated startup message hooks for customization. Check out the [Hooks](./api/hooks#startup-message-customization) documentation for further details.

```go title="Customize the startup message"
package main

import (
    "fmt"
    "os"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Hooks().OnPreStartupMessage(func(sm *fiber.PreStartupMessageData) error {
        sm.BannerHeader = "FOOBER " + sm.Version + "\n-------"

        // Optional: you can also remove old entries
        // sm.ResetEntries()

        sm.AddInfo("git-hash", "Git hash", os.Getenv("GIT_HASH"))
        sm.AddInfo("prefork", "Prefork", fmt.Sprintf("%v", sm.Prefork), 15)
        return nil
    })

    app.Hooks().OnPostStartupMessage(func(sm *fiber.PostStartupMessageData) error {
        if !sm.Disabled && !sm.IsChild && !sm.Prevented {
            fmt.Println("startup completed")
        }
        return nil
    })

    app.Listen(":5000")
}
```

## 🗺 Router

We have slightly adapted our router interface

### Path normalization

The router normalizes every request path before matching, as [RFC 3986 Section 6.2.2](https://www.rfc-editor.org/rfc/rfc3986#section-6.2.2) describes. Percent-encoded unreserved characters are decoded, so `/%70rivate` is matched as `/private`; every other escape keeps its encoding with uppercase hex digits; and `.` and `..` segments are removed, so `/static/x/../private` and `/static/./private` are both matched as `/static/private`. Middleware mounted on a prefix therefore sees those spellings of a path under it, and the static middleware serves the file that same path names. An encoded slash (`%2F`) still does not split a segment, so `/static%2Fprivate` does not match `/static/private`, and empty segments are kept, so neither does `/static//private`. `UnescapePath` decodes every escape, as before. Decoding happens exactly once, so `/%2570rivate` never becomes `/private`. A stray `%` that begins no escape is kept as sent, unless an escape decoded after it would complete a new escape with it: `/%%370rivate` is matched as `/%2570rivate`, never as `/%70rivate`, while `/files/100%` and `/files/./100%` both give the parameter `100%`. A request target that is not a rooted path, the asterisk form of `OPTIONS *` or an absolute-form URI with an empty path, is routed as the rooted path fasthttp reports for it (`/*` and `/`), so root-level middleware runs for it as for any other request; so is the authority form fasthttp admits for `CONNECT`, whose `admin//secret` is routed as `/admin//secret`. `RoutePatternMatch` takes a path rather than a request target: it reads the empty string as `/` and answers `false` for any other string without a leading slash; before, `RoutePatternMatch("*", "/*")` was `true`. With `UnescapePath` set in its `Config` it takes the path as already decoded, as `c.Path()` returns it in such an app, and decodes no escape a second time: `RoutePatternMatch("/%70rivate", "/private", fiber.Config{UnescapePath: true})` is now `false`.

`c.Path()` returns the normalized path. `c.OriginalURL()` still returns the request target as the client sent it.

A request target that begins with `/` is a path ([RFC 9112 Section 3.2.1](https://www.rfc-editor.org/rfc/rfc9112#section-3.2.1)): the whole target is the path and the host is the `Host` header, whatever the query or fragment holds. `GET //internal.example.com/data?x=:// HTTP/1.1` with `Host: other.example` is matched as `//internal.example.com/data` and has the host `other.example`, also after a handler such as `proxy.Do` or `c.SendFile` put the request line back. Only an absolute-form target, which begins with a scheme, carries its own host. A `Host` header that names no valid host leaves the request without one: `c.Host()` is empty for it, and the first segment of the path is never taken for a host. The server itself answers `400 Bad Request`, before Fiber sees the request, when it cannot read the first segment of such a target as a host while the target holds `://` or the request has no `Host` header (`GET //a:b/x?q=://`). A `Host` header that names no valid host is not answered with `400` for such a target, as it is for a plain one ([RFC 9112 Section 3.2](https://www.rfc-editor.org/rfc/rfc9112#section-3.2) asks for it): fasthttp takes the host from the target and never parses the header, so Fiber serves the request as one without a host, `c.Host()` is empty and the host checks refuse it.

### CONNECT requests

`c.Host()` and `c.Hostname()` return the host the request line of a `CONNECT` request names (`example.com:443` in `CONNECT example.com:443 HTTP/1.1`), not the one of its `Host` header ([RFC 9112 Section 3.3](https://www.rfc-editor.org/rfc/rfc9112#section-3.3)), so `app.Domain` and the `hostauthorization` middleware judge the host the client asks a tunnel to. `Balancer` answers `400 Bad Request` when the two differ, as it does for an absolute-form request line.

A `CONNECT` request whose target is a host without a port from 1 to 65535, such as `CONNECT example.com HTTP/1.1`, is answered `400 Bad Request` ([RFC 9110 Section 9.3.6](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.6)). One whose target is a path, as `net/rpc` sends, is routed as before.

A `2xx` response to `CONNECT` is sent without content, `Content-Length` and `Transfer-Encoding`: what follows its header section belongs to the tunnel.

The connection is closed after the response to `CONNECT`, as `net/http` closes it, unless a handler hijacked it. A proxy in front takes the connection for a tunnel once it sees a `2xx` and passes on whatever the client sends, which was read as further requests. An app that opens a tunnel and serves the requests that come through it itself has to hijack the connection for that.

### Path and method overrides

After `c.Path(...)` or `c.Method(...)`, `c.Next()` continues with the routes registered after the current one that match the new path and method. Before, a handler mounted on a prefix, such as `app.Use("/v1", rewrite.New(...))` or `http.StripPrefix` through `adaptor.HTTPMiddleware`, or registered for a single method resumed at a position taken from another route list, and skipped routes registered after it, middleware included. A `Use` registered right after a route for a single method is no longer merged into the previous `Use` under the other methods, and a route is merged into the one before it on the same path only when both were registered for the same methods: `app.Get` after `app.All` or a multi-method `app.Add` on one path stays a route of its own, so `app.Stack()` can list one more route there. So does a `HEAD` route registered again on its path after a `GET` route, and a `GET` route registered again after a `HEAD` route, unless `DisableHeadAutoRegister` is set: a `HEAD` request runs the route in between at its place, so `app.Head("/reports/:name", info)` behind `app.Get("/reports/*", auth)` runs behind that guard even when an earlier `app.Head("/reports/:name", ...)` is in front of it.

`c.Method(...)` also sets the new method on the request itself, as `c.Path(...)` sets the path, so a `net/http` or fasthttp handler and the proxy middleware see the method the request was routed with. An override to `HEAD` of a request sent with another method is carried as `GET`, and a request sent as `HEAD` is still answered without a body.

### Next in an error handler

While an `ErrorHandler` runs, `c.Next()` returns `fiber.ErrNotFound`, also for a middleware the `ErrorHandler` calls, such as `static`. Before, it went on with the handlers behind the one that returned the error, and it panicked for a request that matched no route. An `ErrorHandler` that answers with another route sets its path with `c.Path(...)` and calls `c.RestartRouting()`, as before (see [Error handling](./guide/error-handling.md#custom-error-handler)).

### Trailing slashes

Without `StrictRouting`, a path of slashes alone, such as `//`, is matched as `/`, the way `/about//` is matched as `/about`. Before, it was matched as the empty path, which a root `app.Use` did not cover while a `/*` or `/:name?` route still answered it. A route registered as `//` is the root route now, and `//` also answers a `/` route. `c.Path()` still returns `//`.

With `StrictRouting`, middleware registered with `Use` on `/users/` also runs for `/users`, which routes below it such as `/users/:id?` and `/users/*` answer. Before, a mounted app's own `Use` middleware, composed as `/users/`, and `Group("/users").Use("/", mw)` did not run for `/users` while such a route of theirs still answered it. `RemoveRoute("/users/")` still removes such middleware.

### Optional parameters

An optional parameter that ends at a single-character constant, such as `:month?-` or `:name?.`, no longer matches across a `/`. Before, `/api/:day-:month?-:year?` matched `/api/1-/-` with `month` set to `/`, and `/file/:name?.:ext` matched `/file/a/b.txt` with `name` set to `a/b`; both now return 404. A required parameter keeps its behavior: `/file/:name.:ext` still matches `/file/a/b.txt`. With `UnescapePath` on, `Route.URL`, `GetRouteURL` and `Redirect().Route` return `ErrRouteNotRepresentable` for a `/` in the value of such an optional parameter.

### Text after a constraint

Text directly after a parameter constraint is now part of the route, so `/image/:width<int>x:height<int>` matches `/image/10x20`. Before, the text was dropped up to the next `/`, `-`, `.` or `:` without an error, and `/user/:id<int>name` matched `/user/42`. Now that route needs the text in the path, as in `/user/42name`, and `/user/42` returns 404. The same goes for a middleware prefix: `app.Use("/user/:id<int>name", auth)` no longer covers `/user/42/orders`. Check your routes and prefixes for such text before you upgrade, and remove it where it is there by mistake.

A `*` or `+` directly after a constraint is no longer dropped either: `/files/:id<int>*` matches `/files/42/a` with `id` set to `42` and the wildcard to `/a`.

### Mount prefixes

The routes of a mounted app are re-parsed with the mount prefix as written. Before, they were re-parsed from its comparison key, which has the case folded and the escapes removed: an escaped literal such as `/v1\:internal` became a parameter, and a custom constraint with an upper-case name such as `/tenants/:id<tenantID>` was dropped, so the mounted routes answered paths that middleware on the same prefix did not cover. `Route.Path` of a mounted route now keeps the prefix's case and escapes, as it does for a route registered through a `Group`.

A mount prefix written without its leading slash, as in `app.Use("api", sub)`, is the same mount as `"/api"`, also on a `Group` and a `Domain` router. Before, its routes were served, but `MountPath` returned `api`, and another sub-app covering the same path could answer with its own `ErrorHandler` and `Views` in place of the one mounted last.

Each parameter of a mounted route keeps the constraint of the app that wrote it. Before, a sub-app's constraint, or its override of a built-in, replaced a same-named one in the mount prefix and in the routes of the apps mounted beside it, so the mounted routes answered values that middleware on the prefix rejected. An app's override of a built-in no longer reaches the routes of an app mounted into it, and a name a route's own app leaves unresolved is resolved only by the apps above it, never by a sibling: register the constraint on every app that uses it, the one that writes a mount prefix included, since a name it leaves unresolved there still takes the sub-app's constraint.

An app takes in the apps mounted on it each time it starts, which `Listen`, `Handler` and `Test` do, including apps mounted after it was first started, whether it started itself or an app it is mounted on started it. Before, an app that had anything mounted on it at its first start took nothing in after that: a later mount was not served, and the next app to mount this one panicked with a nil pointer dereference when it started. An app that rendered a view before anything was mounted on it also ignored the error handlers and views of the apps mounted afterwards. `RebuildTree` still takes in no mounts, and routes added to a sub-app after the app above it took it in still do not reach that app, so mount sub-apps, and register their routes, before the app that serves them starts. See [Mounting](./api/app.md#mounting).

Sub-apps mounted on the [same path](./api/app.md#mounting) each keep their own `ErrorHandler`, `Views` and `ViewsLayout` for their routes and middleware. `ReloadViews` reloads the views of all of them. Before, the one mounted last answered for the routes of the others. When a sub-app on `/` had another one mounted on its own `/`, which of the two answered could change from one start to the next.

### Wildcards and parameters in middleware prefixes

A `Use`, `Group` or mount prefix whose only wildcard is followed only by literal text, such as `app.Use("/api/*/admin", mw)`, now covers every path in which that text ends a path segment, such as `/api/acme/admin/admins`, which it skipped before while `/api/:tenant/admin/:page` answered it.

A prefix with a wildcard elsewhere, such as `app.Use("/*/:id<int>", auth)`, now covers every path that a route below it answers, such as `/a/1/s` for `/*/:id<int>/s`, also with `StrictRouting`. Such middleware runs for more paths than before, for example for `/blog/posts/2024/comments`; for a wildcard of one segment use a named parameter, as in `/:name/:id<int>`. On a path that takes more than 64 constraint checks the middleware runs with all its parameters empty, so it has to refuse an empty one. A parameter directly behind the wildcard, as in `/*:id<int>`, is asked at every byte, so a path of about 70 bytes is enough. Put a `/` between them. Do not authorize on the value of a wildcard that is not last in the prefix, or of a parameter behind it, as the route may read another one: use named parameters in both, as in `/api/:tenant/admin/:id`.

Likewise, a prefix that ends in a named parameter followed by literal text, such as `app.Use("/files/:name.json", mw)`, now covers `/files/a.json.json/raw`, which `/files/:name.json/raw` answered with `name` set to `a.json`. The same goes for a parameter that has a constraint, is optional or shares its segment with other parameters: `app.Use("/t/:team<minLen(1)>-s", mw)` covers `/t/a-s-s/settings`.

On every route, such a parameter ends the same way when a `/` and another parameter or wildcard follow its literal text: `app.Get("/files/:name.json/*", auth)`, `app.Use("/files/:name.json/:part", auth)` and an `auth` registered on `/*` in a `Group` or sub-app on `/files/:name.json` now cover `/files/a.json.json/raw`, which they skipped before while `/files/:name.json/raw` answered it. A route of that shape also answers such a path itself, with `name` set to `a.json`, where it answered **404** before or left the path to a later route, and `GetRouteURL` returns a URL for such a value instead of `ErrRouteNotRepresentable`. No path that such a route matched before gets other values, and one with a wildcard that does not end it, such as `/files/:name<minLen(2)>.json/*/raw`, matches the same paths as before. Check routes of that shape, such as `/files/:name<minLen(2)>.json/*`, that are registered before another route for the same paths.

### Use with a sub-app

`Use` panics when one call receives both handlers and a sub-app, as in `app.Use("/admin", auth, adminApp)`, on an `App`, a `Group` and a `Domain` router. Before, it mounted the sub-app and dropped the handlers without an error. Register them in separate calls: `app.Use("/admin", auth)`, then `app.Use("/admin", adminApp)`. It also panics on two sub-apps in one call, which mounted only the last, and on two path arguments, such as `app.Use("/admin", "/internal", auth)` or a path next to a `[]string`, which registered the handlers on only one of them. Pass several paths as one `[]string`.

### Generated route URLs

`Route.URL`, `GetRouteURL` and `Redirect().Route` percent-encode each parameter value with URL path-segment rules. A value is data, so a representable value composes the same URL under any configuration. Previously the value was written into the path as given: `a/b` under `/user/:name` produced `/user/a/b`, which matched no route; `a?b` produced `/user/a?b`, whose tail became a query and truncated the value; and `100%` produced `/user/100%`, which Go's own URL parser rejects. Greedy parameters (`*` and `+`) keep the `/` of the matched path tail.

Because the value is data, one that already carries escapes is encoded again. With `UnescapePath` off, which is the default, `c.Params` returns the value as the request spelled it, so forwarding it into a generated URL turns `M%C3%BCller` into `M%25C3%25BCller`. Decode it first, or turn `UnescapePath` on.

A value the router could not match back returns `ErrRouteNotRepresentable` instead of a URL: one that forms a `.` or `..` segment, which clients and the router remove (`/user/:name` with `..`), and, with `UnescapePath` on, a `/` in an ordinary single-segment parameter, which the router decodes before matching. So does a value the router would cut at an earlier copy of the constant text that follows its named parameter, such as `report.v2` for `:name` in `/files/:name.:ext`. Greedy parameters keep accepting slashes.

The route's own text is composed as the router matches it as well. With `UnescapePath` on, a `%`, `?` or `#` in the route path is percent-encoded: `/a\?b` used to compose `/a?b`, which requests `/a`, and `/a%20b` composed `/a%20b`, which the router decodes to `/a b`. Both now name the route, as `/a%3Fb` and `/a%2520b`. With `UnescapePath` off, the router keeps `%3F` and `%23` encoded, so a route whose path holds a `?` or `#` is reached by no request, and it returns `ErrRouteNotRepresentable`.

### Handler compatibility

Fiber now ships with a routing adapter (see `adapter.go`) that understands native Fiber handlers alongside `net/http` and `fasthttp` handlers. Route registration helpers accept a required `handler` argument plus optional additional `handlers`, all typed as `any`, and the adapter transparently converts supported handler styles so you can keep using the ecosystem functions you're familiar with.

To align even closer with Express, you can also register handlers that accept the new `fiber.Req` and `fiber.Res` helper interfaces. The adapter understands both two-argument (`func(fiber.Req, fiber.Res)`) and three-argument (`func(fiber.Req, fiber.Res, func() error)`) callbacks, regardless of whether they return an `error`. It also accepts Express-style `next` callbacks that take an `error` (`func(error)` or `func(error) error`). When you include the optional `next` callback, Fiber wires it to `c.Next()` for you so middleware continues to behave as expected. Calling `next(nil)` continues the chain, while passing a non-nil error short-circuits and returns that error. If your handler returns an `error`, the value returned from the injected `next()` bubbles straight back to the caller. When your handler omits an `error` return, Fiber records the result of `next()` and returns it after your function exits so downstream failures still propagate.

| Case | Handler signature | Notes |
| ---- | ----------------- | ----- |
| 1 | `fiber.Handler` | Native Fiber handler. |
| 2 | `func(fiber.Ctx)` | Fiber handler without an error return. |
| 3 | `func(fiber.Req, fiber.Res) error` | Express-style request handler with error return. |
| 4 | `func(fiber.Req, fiber.Res)` | Express-style request handler without error return. |
| 5 | `func(fiber.Req, fiber.Res, func() error) error` | Express-style middleware with an error-returning `next` callback and handler error return. |
| 6 | `func(fiber.Req, fiber.Res, func() error)` | Express-style middleware with an error-returning `next` callback. |
| 7 | `func(fiber.Req, fiber.Res, func()) error` | Express-style middleware with a no-argument `next` callback and handler error return. |
| 8 | `func(fiber.Req, fiber.Res, func())` | Express-style middleware with a no-argument `next` callback. |
| 9 | `func(fiber.Req, fiber.Res, func(error))` | Express-style middleware with an error-accepting `next` callback. |
| 10 | `func(fiber.Req, fiber.Res, func(error)) error` | Express-style middleware with an error-accepting `next` callback and handler error return. |
| 11 | `func(fiber.Req, fiber.Res, func(error) error)` | Express-style middleware with an error-accepting `next` callback that returns an error. |
| 12 | `func(fiber.Req, fiber.Res, func(error) error) error` | Express-style middleware with an error-accepting `next` callback that returns an error and handler error return. |
| 13 | `http.HandlerFunc` | Standard-library handler function adapted through `fasthttpadaptor`. |
| 14 | `http.Handler` | Standard-library handler implementation; pointer receivers must be non-nil. |
| 15 | `func(http.ResponseWriter, *http.Request)` | Standard-library function handlers via `fasthttpadaptor`. |
| 16 | `fasthttp.RequestHandler` | Direct fasthttp handler without error return. |
| 17 | `func(*fasthttp.RequestCtx) error` | fasthttp handler that returns an error to Fiber. |

A fasthttp handler that answered with a timeout response of its own, such as `fasthttp.TimeoutHandler`, may still run on the request. Fiber then abandons the context, as the timeout middleware does, and `c.Next()` returns a `*fiber.Error` with the status of that response, so the middleware before it neither stores nor recycles what the handler still uses.

The same goes for another Fiber app whose `Handler()` one of your handlers calls on `c.RequestCtx()`: when the timeout middleware of that app gives up on a request, the middleware in front of the call learns of it as from its own app, where `c.Next()` used to return whatever your handler returned.

### Route chaining

`RouteChain` is a new helper inspired by [`Express`](https://expressjs.com/en/api.html#app.route) that declares a stack of handlers on the same path, while the existing `Route` helper stays available for prefix encapsulation.

```go
RouteChain(path string) Register
```

<details>
<summary>Example</summary>

```go
app.RouteChain("/api").RouteChain("/user/:id?").
    Get(func(c fiber.Ctx) error {
        // Get user
        return c.JSON(fiber.Map{"message": "Get user", "id": c.Params("id")})
    }).
    Post(func(c fiber.Ctx) error {
        // Create user
        return c.JSON(fiber.Map{"message": "User created"})
    }).
    Put(func(c fiber.Ctx) error {
        // Update user
        return c.JSON(fiber.Map{"message": "User updated", "id": c.Params("id")})
    }).
    Delete(func(c fiber.Ctx) error {
        // Delete user
        return c.JSON(fiber.Map{"message": "User deleted", "id": c.Params("id")})
    })
```

</details>

You can find more information about `app.RouteChain` and `app.Route` in the API documentation ([RouteChain](./api/app#routechain), [Route](./api/app#route)).

Named routes retrieved with `app.GetRoute(name)` also support `route.URL(params)` for generating relative URLs directly from the route definition, including parameter substitution for named, wildcard (`*`), and plus (`+`) segments.

### Domain routing

`Domain` creates a router scoped to a specific hostname pattern. Routes registered through the returned `Router` only match requests whose hostname (from `c.Hostname()`) matches the pattern. When `TrustProxy` is enabled and the proxy is trusted (as defined by [`TrustProxyConfig`](./api/fiber#trustproxyconfig)), the hostname may be derived from the `X-Forwarded-Host` header. Be sure to configure `TrustProxyConfig` to restrict which proxies are trusted and prevent header spoofing when enabling `TrustProxy`.

The pattern can contain parameters prefixed with `:`, accessible via `fiber.DomainParam`.

Routes for one path registered through different `Domain` patterns stay separate routes, each with its own name and automatic `HEAD` route, even when they are registered one after another; [`c.Endpoint()`](./api/ctx#endpoint) reports a `Domain` route only for a hostname its pattern matches.

Domain routing has zero performance impact on routes that don't use it, because the hostname check is applied as a handler wrapper, not a change to the core router.

> **Note:** Because domain filtering happens at handler-execution time, Fiber's `405 Method Not Allowed` responses may advertise methods from domain-scoped routes even when the requesting host does not match. This is a known trade-off of the handler-wrapping approach.
>
> When mounting sub-applications via `Domain(...).Use(*fiber.App)`, routes are cloned at mount time. The same sub-app can safely be mounted on multiple domains, but routes added to the sub-app after mounting will not inherit domain filtering. Register all sub-app routes before mounting.

```go
Domain(host string) Router
```

<details>
<summary>Example</summary>

```go
app := fiber.New()

// Static domain
app.Domain("api.example.com").Get("/users", func(c fiber.Ctx) error {
    return c.SendString("API users")
})

// Domain with parameter
app.Domain(":user.blog.example.com").Get("/", func(c fiber.Ctx) error {
    user := fiber.DomainParam(c, "user")
    return c.SendString(user + "'s blog")
})

// Domain with groups
api := app.Domain("api.example.com")
v1 := api.Group("/v1")
v1.Get("/posts", listPosts)

// Domain with middleware
admin := app.Domain("admin.example.com")
admin.Use(authMiddleware)
admin.Get("/dashboard", dashboardHandler)

// Mount sub-applications on domain routers
subApp := fiber.New()
subApp.Get("/users", listUsers)
app.Domain("api.example.com").Use("/api", subApp)

// Fallback for unmatched domains
app.Get("/", func(c fiber.Ctx) error {
    return c.SendString("default site")
})
```

</details>

### Automatic HEAD routes for GET

Fiber now auto-registers a `HEAD` route whenever you add a `GET` route. The generated handler chain matches the `GET` chain, so `HEAD` clients get the same status codes and headers as a `GET` request, with an empty body.

```go title="GET now enables HEAD automatically"
app := fiber.New()

app.Get("/health", func(c fiber.Ctx) error {
    c.Set("X-Service", "api")
    return c.SendString("OK")
})

// HEAD /health reuses the GET middleware chain and returns headers only.
```

You can still register explicit `HEAD` handlers for any `GET` route, and they continue to win when you add them:

```go title="Override the generated HEAD handler"
app.Head("/health", func(c fiber.Ctx) error {
    return c.SendStatus(fiber.StatusNoContent)
})
```

To manage `HEAD` routes yourself, disable the feature through `fiber.Config.DisableHeadAutoRegister`:

```go title="Disable automatic HEAD registration"
handler := func(c fiber.Ctx) error {
    c.Set("X-Service", "api")
    return c.SendString("OK")
}

app := fiber.New(fiber.Config{DisableHeadAutoRegister: true})
app.Get("/health", handler) // HEAD /health now returns 405 unless you add it manually.
```

Auto-generated `HEAD` routes appear in tooling such as `app.Stack()` and cover the same routing scenarios as their `GET` counterparts, including groups, mounted apps, dynamic parameters, and static file handlers. They mirror the name of the `GET` route they were built from, but carry none of its [annotations](./api/app.md#annotate) (filter them via `Route.IsAutoHead()`).

:::caution
`Name()` (and `Annotate`) now target only the routes created by the most recent registration. Naming a `GET` route no longer also names an **explicitly registered** `HEAD` route on the same path; name that route in its own registration chain instead.
:::

:::caution
Other changes to existing routing behavior, made so routes can be named and annotated safely:

- `Name()` after `app.Use("/prefix", subApp)` is a no-op: the mount is not a route of its own, so there is nothing to name. Name the sub-app's routes in the sub-app.
- `OnRoute` and `OnName` hooks run after the router lock is released and receive a snapshot of the route, so they may call other `App` methods; assigning a field of the snapshot does not change the route, but its slices and annotation values are shared with it and must be treated as read-only.
- The function passed to `RemoveRouteFunc` receives a copy of each route; writes to it are discarded.
- `GetRoute` and `GetRoutes` return copies; `Handlers`, `Params` and the values stored with `Annotate` are shared with the app and must not be modified.
- `fiber.Register` gained `Name`, so `app.RouteChain(path).Get(handler).Name(name)` names a route. A type of your own that implements `fiber.Register` must add it.

:::

Each automatic `HEAD` route runs where its `GET` route does, and every `GET` route gets its own, also when a path has several. An app that sets `DisableHeadAutoRegister` takes no automatic `HEAD` routes from the apps mounted into it either, plain, `Group` or `Domain` mounts alike, since a guard it registered with `Get` has no `HEAD` companion to run in front of them. Before, they ran after every `Use` handler, mounted app and explicit `HEAD` route, so a guard registered with `Get`, such as `app.Get("/admin/*", auth)` followed by `app.Use("/admin", adminApp)` or `app.Use(static.New(dir))`, did not run for `HEAD`, and a `GET` route followed by a catch-all `Use` answered `HEAD` with that handler. A route registered for `HEAD` alone still replaces the automatic ones of its path in the same app and `Domain` pattern, and only of the same pattern: one with other constraints, such as `:id<regex(^\d+$)>` beside `:id<regex(^\D+$)>`, or with an escaped parameter or wildcard, leaves the automatic route in place. One on another `Domain` pattern or in a mounted app now keeps its place in the route order, behind the automatic route of a `GET` route registered before it. One registered for `GET` and `HEAD` together, with `All` or `Add`, answers only for itself. Two apps mounted on one prefix now both get their `HEAD` routes, and a sub-app that leaves `HEAD` out of its `RequestMethods` answers `HEAD` with `405` behind nested `Domain` mounts as well.

### QUERY method (RFC 10008)

Fiber now supports the HTTP `QUERY` method ([RFC 10008](https://www.rfc-editor.org/rfc/rfc10008.html)) as a first-class verb. `QUERY` is safe and idempotent like `GET`, but allows a request body for complex queries.

```go title="Register a QUERY route"
app := fiber.New()

app.Query("/search", func(c fiber.Ctx) error {
    // QUERY carries a request body, unlike GET.
    return c.Send(c.Body())
})
```

`Query` is available on `App`, `Group`, the route-chaining `Register` interface, and domain routers, plus the HTTP client (`Request.Query`, `Client.Query`, and the package-level `Query`). `fiber.IsMethodSafe` and `fiber.IsMethodIdempotent` both return `true` for `QUERY`, so middleware that keys off method safety (CSRF, idempotency, early data) treats it like the other safe methods. The cache middleware can cache `QUERY` responses when `QUERY` is added to `Config.Methods`; the default key generator folds the request body into the cache key so different bodies on the same URL do not collide.

### Middleware registration

We have aligned our method for middlewares closer to [`Express`](https://expressjs.com/en/api.html#app.use) and now also support the [`Use`](./api/app#use) of multiple prefixes.

Prefix matching is now stricter: partial matches must end at a slash boundary (or be an exact match). This keeps `/api` middleware from running on `/apiv1` while still allowing `/api/:version` style patterns that use route parameters, optional segments, or wildcards.

Registering a subapp is now also possible via the [`Use`](./api/app#use) method instead of the old `app.Mount` method.

<details>
<summary>Example</summary>

```go
// register multiple prefixes
app.Use([]string{"/v1", "/v2"}, func(c fiber.Ctx) error {
    // Middleware for /v1 and /v2
    return c.Next()
})

// define subapp
api := fiber.New()
api.Get("/user", func(c fiber.Ctx) error {
    return c.SendString("User")
})
// register subapp
app.Use("/api", api)
```

</details>

To enable the routing changes above we had to slightly adjust the signature of the `Add` method.

```diff
-    Add(method, path string, handlers ...Handler) Router
+    Add(methods []string, path string, handler any, handlers ...any) Router
```

### Test Config

The `app.Test()` method now takes a custom test configuration:

<details>
<summary>Example</summary>

```go
// Create a test app with a handler to test
app := fiber.New()
app.Get("/", func(c fiber.Ctx) error {
    return c.SendString("hello world")
})

// Define the HTTP request and custom TestConfig to test the handler
req := httptest.NewRequest(fiber.MethodGet, "/", nil)
testConfig := fiber.TestConfig{
    Timeout:       0,
    FailOnTimeout: false,
}

// Test the handler using the request and testConfig
resp, err := app.Test(req, testConfig)
```

</details>

To provide configurable testing capabilities, we had to change
the signature of the `Test` method.

```diff
-    Test(req *http.Request, timeout ...time.Duration) (*http.Response, error)
+    Test(req *http.Request, config ...fiber.TestConfig) (*http.Response, error)
```

The `TestConfig` struct provides the following configuration options:

- `Timeout`: The duration to wait before timing out the test. Use 0 for no timeout.
- `FailOnTimeout`: Controls the behavior when a timeout occurs:
  - When true, the test will return an `os.ErrDeadlineExceeded` if the test exceeds the `Timeout` duration.
  - When false, the test will return the partial response received before timing out.

If a custom `TestConfig` isn't provided, then the following will be used:

```go
testConfig := fiber.TestConfig{
    Timeout:       time.Second,
    FailOnTimeout: true,
}
```

**Note:** Using this default is **not** the same as providing an empty `TestConfig` as an argument to `app.Test()`.

An empty `TestConfig` is the equivalent of:

```go
testConfig := fiber.TestConfig{
    Timeout:       0,
    FailOnTimeout: false,
}
```

A request body of unknown length, such as an `*os.File` or an `io.Pipe` reader, is read and sent with its measured `Content-Length`, so it reaches the handler instead of failing with `cannot parse content-length` or being dropped.

A request with a `TLS` state, such as `httptest.NewRequest` builds for an `https://` target, is served as a TLS connection, so `c.Scheme()` is `https` and `c.Secure()` is `true` in the handler. A test that sent an `https://` target and relied on plain HTTP behavior, such as a redirect to HTTPS or a missing `Strict-Transport-Security` header, now sees `https` and has to be adjusted.

### Constraint System

The internal constraint system has been unified into a single `ConstraintHandler` interface. Built-in and custom constraints are now treated uniformly through this interface, with an optional `ConstraintAnalyzer` phase for precomputation at route registration time.

```go
type ConstraintHandler interface {
    Name() string
    Execute(param string, data []any) bool
}

type ConstraintAnalyzer interface {
    Analyze(args []string) ([]any, error)
}
```

Improvements:

- Zero per-request parsing: `strconv.Atoi`, `time.Parse` layouts, and regex compilation happen once at registration via `Analyze()`, not on every request.
- Single dispatch: the previous `TypeConstraint` bitmask switch has been replaced by a single `handler.Execute()` call.
- Backward compatible: existing `CustomConstraint` implementations continue to work unchanged. The `CustomConstraint` interface, `RegisterCustomConstraint()` API, and `CheckConstraint()` method are all preserved. `RegisterCustomConstraint()` still takes a `CustomConstraint`, which Fiber wraps in a `ConstraintHandler` itself; a `ConstraintHandler` cannot be registered directly.

The `TypeConstraint` type, `Constraint.ID`, and `Constraint.RegexCompiler` fields are retained but deprecated.

A custom constraint named `regex` gets its pattern as written, like the built-in one. Before, the pattern was split at unescaped commas and lost its backslashes. Write `{1,3}` instead of `{1\,3}`, use an unnamed group instead of `(?P<name\>...)`, and put flags into the pattern, as in `(?i)`, instead of passing them after a comma: `Execute` no longer gets them as a second argument. As with the built-in constraint, a `;` in the pattern has to be written as `\;`, because an unescaped one separates constraints.

## 🧠 Context

### New Features

- Cookie now allows Partitioned cookies for [CHIPS](https://developers.google.com/privacy-sandbox/3pcd/chips) support. CHIPS (Cookies Having Independent Partitioned State) partitions cookies by top-level site, which limits cross-site tracking.
- Cookie automatic security enforcement: When setting a cookie with `SameSite=None`, Fiber automatically sets `Secure=true` as required by RFC 6265bis and modern browsers (Chrome, Firefox, Safari). See [Mozilla docs](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Set-Cookie#none) and [Chrome docs](https://developers.google.com/search/blog/2020/01/get-ready-for-new-samesitenone-secure) for details.
- `Ctx` now implements the [context.Context](https://pkg.go.dev/context#Context) interface, replacing the former `UserContext` helpers.
- `fiber.CopyCtx` copies what a request holds, for work that reads it once the request's handler returned or on another goroutine: the copy builds a `Ctx` of its own with the request's method, target, headers, addresses, TLS state and Locals. See [CopyCtx](./api/fiber.md#copyctx).
- `fiber.IsSameOrigin` reports whether an `Origin` header names the origin a request was sent to, as the CSRF middleware compares them, and `fiber.NewOriginList` reads a list of allowed origins as the CORS middleware reads its `AllowOrigins`, for a handler or middleware that checks the `Origin` of its requests. See [IsSameOrigin](./api/fiber.md#issameorigin) and [NewOriginList](./api/fiber.md#neworiginlist).

### New Methods

- **AutoFormat**: Similar to Express.js, automatically formats the response based on the request's `Accept` header. For `text/plain` and `text/html` it writes a struct, map, slice, array or pointer as JSON, where it used to print every field with `%v`, unexported ones and those tagged `json:"-"` too. An `error`, `fmt.Stringer` or `fmt.Formatter` still writes its own text.
- **Deadline**: For implementing `context.Context`.
- **Done**: For implementing `context.Context`.
- **Err**: For implementing `context.Context`.
- **Host**: Similar to Express.js, returns the host name of the request.
- **Port**: Similar to Express.js, returns the port number of the request.
- **IsProxyTrusted**: Checks the trustworthiness of the remote IP.
- **Reset**: Resets context fields for server handlers.
- **Scheme**: Similar to Express.js, returns the scheme (`http` or `https`) of the request.
- **SendEarlyHints**: Sends `HTTP 103 Early Hints` status code with `Link` headers so browsers can preload resources while the final response is being prepared.
- **SendStream**: Similar to Express.js, sends a stream as the response.
- **SendStreamWriter**: Sends a stream using a writer function.
- **SendString**: Similar to Express.js, sends a string as the response.
- **String**: Similar to Express.js, converts a value to a string.
- **Value**: For implementing `context.Context`. Returns request-scoped value from Locals.
- **Context()**: Returns a `context.Context` that can be used outside the handler.
- **SetContext**: Sets the base `context.Context` returned by `Context()` for propagating deadlines or values.
- **SetLocal**: Stores a request-scoped value like `Locals(key, value)`, without building the one-element slice the variadic call allocates through the `Ctx` interface.
- **ViewBind**: Binds data to a view, replacing the old `Bind` method.
- **CBOR**: Adds the [CBOR](https://cbor.io/) binary encoding format for both request & response body. CBOR is a compact and efficient binary data serialization format.
- **MsgPack**: Adds the [MsgPack](https://msgpack.org/) binary encoding format for both request & response body. MsgPack is a binary serialization format that is more efficient than JSON.
- **Drop**: Terminates the client connection silently without sending any HTTP headers or response body. Use it to block certain requests without notifying the client, for example to mitigate DDoS attacks or to protect sensitive endpoints from unauthorized access.
- **End**: Similar to Express.js, immediately flushes the current response and closes the underlying connection.
- **AcceptsLanguagesExtended**: Matches language ranges using RFC 4647 Extended Filtering with wildcard subtags.
- **FullURL**: Returns the full request URL (scheme + host + original URL).
- **RequestID**: Returns the request identifier from the response or request headers.
- **UserAgent**: Returns the `User-Agent` request header.
- **Referer**: Returns the `Referer` request header.
- **AcceptLanguage**: Returns the `Accept-Language` request header.
- **AcceptEncoding**: Returns the `Accept-Encoding` request header.
- **HasHeader**: Reports whether the request includes a header with the given key.
- **HasHeaderValue**: Reports whether a comma-separated request header such as `Cache-Control` lists a member on any of its field lines, case-insensitively and respecting quoted arguments.
- **MediaType**: Returns the MIME type from the `Content-Type` header without parameters.
- **Charset**: Returns the `charset` parameter from the `Content-Type` header, or an empty string when the first `charset` value is not a valid token.
- **IsJSON**: Reports whether the `Content-Type` header is JSON.
- **IsForm**: Reports whether the `Content-Type` header is form-encoded.
- **IsMultipart**: Reports whether the `Content-Type` header is multipart form data.
- **AcceptsJSON**: Reports whether the `Accept` header allows JSON.
- **AcceptsHTML**: Reports whether the `Accept` header allows HTML.
- **AcceptsXML**: Reports whether the `Accept` header allows XML.
- **AcceptsEventStream**: Reports whether the `Accept` header allows `text/event-stream`.
- **Matched**: Detects when the current request path matched a registered route.
- **Endpoint**: Looks ahead to the route that will handle the request, without advancing the handler chain, so global middleware can read its `Path` or `Name` before calling `Next`. It returns `nil` when no route will run. A route registered through `Domain` is reported only for a hostname its pattern matches.
- **IsMiddleware**: Indicates if the current handler was registered as middleware.
- **Refusal**: Returns the error the server refused the request with while reading it, such as `fiber.ErrRequestEntityTooLarge`, or `nil`. Middleware runs for such a request without its route, and can now tell.
- **HasBody**: Checks whether the request includes a body.
- **OverrideParam**: Overwrites the value of an existing route parameter, or does nothing if the parameter does not exist. `extractors.FromParam` and `r.PathValue` take that value as it is, and percent-decode only one of the path
- **IsWebSocket**: Reports if the request attempts a WebSocket upgrade.
- **IsPreflight**: Identifies CORS preflight requests before handlers run. A request that repeats `Origin` or `Access-Control-Request-Method` is none, as the CORS middleware reads it.
- **ID**: Returns the connection-unique identifier of the request, without depending on a header.
- **StartTime** / **Elapsed**: Report when the server began handling the request and how long it has taken so far.
- **LocalAddr** / **RemoteAddr**: Return the connection's addresses as `net.Addr`, where `IP` returns a string.
- **Hijack** / **Hijacked**: Take over the connection after the response is sent, and report whether that has happened.
- **RouteName**: Returns the name of the route currently executing.
- **IsFinal**: Reports whether the current handler is the last one of a matched, non-middleware route.
- **MountPath**: Returns the prefix the sub-app owning the current route was mounted under.
- **Error**: Builds a `*fiber.Error` with the given status code, so a handler can reject a request in one line.
- **GetAll**: Returns every field line of a request header, where `Get` returns only the first.
- **GetHeaders**: Returns all headers as a map from name to every value. On `Ctx` and `Req` it returns the request headers, like `GetReqHeaders`; on `Res` it returns the response headers, like `GetRespHeaders`.
- **Authorization** / **Bearer**: Split the `Authorization` header into scheme and credentials, and read a `Bearer` token.
- **Origin**: Returns the `Origin` request header.
- **ContentLength**: Returns the value of the `Content-Length` request header; `Res` carries one for the response.
- **ContentType**: Returns the `Content-Type` request header with its parameters; `Res` carries one for the response.
- **BodyStream**: Returns the request body as a stream when `StreamRequestBody` is enabled.
- **URI**: Returns the parsed `*fasthttp.URI` of the request.
- **CookieNames** / **AllCookies**: Enumerate the cookies the client sent.
- **IfNoneMatch** / **IfModifiedSince**: Read the conditional-request headers, parsed.
- **IsSafe** / **IsIdempotent**: Classify the request method per RFC 9110.
- **Add**: Appends a response header as a new field line, where `Append` folds values into one.
- **Del**: Removes a response header.
- **StatusCode**: Returns the status code set on the response, the read side of `Status`.
- **Body** (on `Res`): Returns the response body buffered so far.
- **ResetBody**: Discards the response body, keeping the status and headers.
- **Written**: Reports whether anything has been written to the response body yet.
- **ContentType**: Returns the `Content-Type` response header, the read side of `Type`.
- **GetCookie** / **GetCookies** (on `Res`): Read back the cookies the response is set to send.
- **NoContent**: Replies `204 No Content`, discarding any body and the `Content-Type`.

### Req and Res Method Placement

The request helpers listed above are defined on `Req`, so they are reachable both as `c.UserAgent()` and as
`c.Req().UserAgent()`. This also applies to `Path`, `Secure`, `XHR`, `HasBody`, `IsWebSocket`, `IsPreflight`
and the `Accept`/`Content-Type` helpers, which are request methods and are now on `Req` as well.

`Req` and `Res` each define a `Get`, `GetHeaders`, `Body`, `ContentLength` and `ContentType`. On `Ctx` these
resolve to the **request**; use `c.Res().Get()`, `c.Res().GetHeaders()`, `c.Res().Body()`,
`c.Res().ContentLength()` and `c.Res().ContentType()` for the response. The response cookies are `c.Res().GetCookies()`, named apart from `Req.Cookies` so that a
`Ctx` keeps satisfying `fiber.Res`.

### Removed Methods

- **AllParams**: Use `c.Bind().URI()` instead.
- **ParamsInt**: Use `Params` with generic types.
- **QueryBool**: Use `Query` with generic types.
- **QueryFloat**: Use `Query` with generic types.
- **QueryInt**: Use `Query` with generic types.
- **BodyParser**: Use `c.Bind().Body()` instead.
- **CookieParser**: Use `c.Bind().Cookie()` instead.
- **ParamsParser**: Use `c.Bind().URI()` instead.
- **RedirectToRoute**: Use `c.Redirect().Route()` instead.
- **RedirectBack**: Use `c.Redirect().Back()` instead.
- **ReqHeaderParser**: Use `c.Bind().Header()` instead.
- **UserContext**: Removed. `Ctx` itself now satisfies `context.Context`; pass `c` directly where a `context.Context` is required.
- **SetUserContext**: Removed. Use `SetContext` and `Context()` or `context.WithValue` on `c` to store additional request-scoped values.

### Changed Methods

- **Bind**: Now used for binding instead of view binding. Use `c.ViewBind()` for view binding.
- **Format**: Parameter changed from `body any` to `handlers ...ResFmt`.
- **Redirect**: Use `c.Redirect().To()` instead.
- **SendFile**: Now supports different configurations using a config parameter. The file name is taken literally, as `os.Open` takes it: it is no longer percent-decoded, and a `?` or `#` in it is part of the name, so drop any `url.PathEscape` applied to it. An encoded separator carried by a route parameter (`..%2Fsecret.txt`) no longer decodes into a step out of the directory the name was joined to, a directory named without a trailing slash is not found instead of redirected to its filesystem path, and a name holding an ASCII control byte is not found. With `UnescapePath` off, a route parameter keeps its escapes, so a handler that passes one to `SendFile` must decode it first, or enable `UnescapePath`, and either way confine the result (see the [migration guide](#-context-1)). `Download` follows, since it serves through `SendFile`. An app keeps at most 64 file handlers, one per distinct config; a config that has none once that many exist is served without the file cache (see [`SendFile`](./api/ctx.md#sendfile)).
- **Type**: Accepts a media type as well as a file extension. `c.Type("application/json")` used to send
  `application/octet-stream` and sends `application/json; charset=utf-8` now.
- **Attachment and Download**: Non-ASCII filenames now use `filename*` as
  specified by [RFC 6266](https://www.rfc-editor.org/rfc/rfc6266) and
  [RFC 8187](https://www.rfc-editor.org/rfc/rfc8187). The `filename` parameter
  is now emitted as a plain RFC 9110 quoted-string instead of being
  URL-encoded: `c.Download("report 2024.txt")` produces
  `filename="report 2024.txt"` (previously `filename="report+2024.txt"`), with
  quotes and backslashes escaped as quoted-pairs, so browsers save files under
  their real names.
- **Get, GetReqHeader and the request header helpers**: Field names are now matched case-insensitively, as
  [RFC 9110, Section 5.1](https://www.rfc-editor.org/rfc/rfc9110#section-5.1) requires. This is only observable
  under `DisableHeaderNormalizing: true`, where the store keeps the spelling the peer sent: with a
  `x-test: yes` line, `c.Get("X-Test")` returned `""` in v2 and returns `"yes"` now. The default configuration
  is unchanged, because fasthttp canonicalizes the names on the way in.
- **Request header helpers and trailers**: Fiber drops the trailer section of a chunked request and the
  `Trailer` field announcing it as the request arrives
  ([RFC 9112, Section 7.1.2](https://www.rfc-editor.org/rfc/rfc9112#section-7.1.2)), so `Get`, `GetReqHeader`,
  `GetAll`, `HasHeader`, `HasHeaderValue`, `UserAgent`, `Referer`, `Origin`, `XHR` and the middleware reading
  request headers no longer return a field sent there, and a header your code writes under a name the client
  announced is returned like any other. `c.Request().Header` and the `r.Trailer` of an adapted `net/http`
  handler no longer hold those fields either. A request that names more than 16 trailer fields before the handlers
  run is refused with `431 Request Header Fields Too Large`. With `StreamRequestBody`, the trailer section arrives
  at the end of the body and is dropped once the body has been read; when it names more than 16 fields, reading
  the body also fails with `ErrRequestHeaderFieldsTooLarge`.
- **Fresh()**: `If-None-Match`, `If-Modified-Since` and `Cache-Control`, and the `Last-Modified` of the response,
  are read case-insensitively for the same reason, so `c.Fresh()` can now return `true` where it returned `false`
  under `DisableHeaderNormalizing`.
  That changes which requests are answered `304 Not Modified`.
- **SendStatus()**: For a status that cannot carry a body (`1xx`, `204`, `205` and `304`), the response body and
  any `Content-Length` already set are now dropped.
  [RFC 9110, Section 8.6](https://www.rfc-editor.org/rfc/rfc9110#section-8.6) requires that for `1xx` and `204`;
  Fiber also does it for `205` and `304`. `c.Set(fiber.HeaderContentLength, "42")`
  followed by `c.SendStatus(204)` previously put `Content-Length: 42` on the wire, along with a `Content-Type`
  fasthttp emits for a declared length; neither line is sent now. `205 Reset Content` still sends
  `Content-Length: 0`: it has no content ([Section 15.3.6](https://www.rfc-editor.org/rfc/rfc9110#section-15.3.6)),
  but unlike `1xx`, `204` and `304` it still has to be framed
  ([RFC 9112, Section 6.3](https://www.rfc-editor.org/rfc/rfc9112#section-6.3)).
  Unlike the two above, this applies under the default configuration. A streamed body counts as a body, so
  `SendStatus` leaves it unread instead of reading it into memory to check its length.
- **Body()**: A `Content-Encoding` that cannot be undone sets `415`, `501` or `413` only while the response has no
  body yet. A middleware that reads `c.Body()` after `c.Next()`, such as the logger's `${body}` tag, no longer
  replaces the status the handler sent.
- **Accepts(), AcceptsCharsets(), AcceptsEncodings() and AcceptsLanguages()**: A weight above `1`, the highest that
  [RFC 9110, Section 12.4.2](https://www.rfc-editor.org/rfc/rfc9110#section-12.4.2) allows, counts as `1`.
  `text/html, application/json;q=5` used to rank JSON first. The compress middleware reads `Accept-Encoding` the same way.
- **AcceptsEncodings()**: Follows [RFC 9110, Section 12.5.3](https://www.rfc-editor.org/rfc/rfc9110#section-12.5.3).
  `identity`, the absence of a coding, is now acceptable when the `Accept-Encoding` header does not list it, unless
  the header excludes it with `identity;q=0` or `*;q=0`: `c.AcceptsEncodings("br", "identity")` answers `"identity"`
  for `Accept-Encoding: gzip`, where it answered `""`. An unlisted `identity` ranks below every coding the header does
  list. A header that is present but empty now accepts only `identity`; it used to read as absent, which accepts the
  first offer.
- **Set(), Add() and Append()**: A response header whose name is not a token
  ([RFC 9110, Section 5.1](https://www.rfc-editor.org/rfc/rfc9110#section-5.1)) is no longer sent. `c.Set("X Foo", "1")`
  used to put `X Foo: 1` on the wire, an empty name `: 1`, and `c.Set("X-Foo:", "1")` a field named `X-Foo` with the
  value `: 1`, lines that a recipient refuses or reads as something else. Such a name is now logged as an error and
  the header is left unset. Every spelling of a valid name is sent as before.
- **Set(), Add() and Append(), values**: A control character in the value of a response header, such as a NUL, is now
  sent as a space, as a carriage return or a line feed already was. A field value cannot hold one
  ([RFC 9110, Section 5.5](https://www.rfc-editor.org/rfc/rfc9110#section-5.5)), and a recipient may refuse the
  response over it. A tab and bytes outside ASCII are sent as before.
- **Set(), under `DisableHeaderNormalizing`**: `c.Set` replaces a response header in whatever case it is stored, since
  field names are case-insensitive ([RFC 9110, Section 5.1](https://www.rfc-editor.org/rfc/rfc9110#section-5.1)).
  `c.Set("X-Request-ID", "a")` followed by `c.Set("x-request-id", "b")` used to send both lines, and now sends the
  second. `Location`, `Links` and the other helpers that set a header do the same, and
  `Set-Cookie` still gets a line for each call. The default configuration is unchanged.
- **Status(), with `205`**: A `205 Reset Content` response never carries content, which a server must not generate for
  it ([RFC 9110, Section 15.3.6](https://www.rfc-editor.org/rfc/rfc9110#section-15.3.6)).
  `c.Status(fiber.StatusResetContent).SendString("done")` used to send the body. It is now dropped once the handlers
  have returned, a stream is closed unread, and the response goes out with `Content-Length: 0`, the answer to
  `HEAD` with none, as `c.SendStatus(205)` already sent it. `End` drops it as well.
- **Status()**: A code outside `100` to `999` cannot be written as a status line
  ([RFC 9112, Section 4](https://www.rfc-editor.org/rfc/rfc9112#section-4)). `c.Status(99)` and `c.Status(1000)` used to
  put a malformed line on the wire that clients refuse, and `c.Status(0)` or a negative code put `200 OK` there. They
  now answer `500 Internal Server Error` and log the code. `SendStatus`, `Redirect().Status` and an error built with
  `fiber.NewError` go through `Status`, so they follow. Codes from `600` to `999` are still sent as given.
- **ClearCookie()**: The expiring cookie now carries `Path=/`, the path `Cookie` sets when it is given none. A client
  keeps a cookie under its name, domain and path and expires it only for a `Set-Cookie` that names the same three
  ([RFC 6265, Section 5.3](https://www.rfc-editor.org/rfc/rfc6265#section-5.3)); sent without a `Path`, the expiring
  cookie stood for the directory of the request path
  ([Section 5.1.4](https://www.rfc-editor.org/rfc/rfc6265#section-5.1.4)), so `c.ClearCookie("session")` in a handler
  for `/account/logout` left the `Path=/` cookie in the browser. For a name with the `__Secure-` or `__Host-` prefix it
  also carries `Secure`, without which a browser refuses it. A cookie set with a `Path` other than `/`, which
  `ClearCookie` used to expire only from a request in that directory, is expired with `Cookie`, that `Path` and a past
  `Expires`, as one set with a `Domain` always had to be. Each name is now expired by two `Set-Cookie` lines, the second
  one with `Secure`, `SameSite=None` and `Partitioned`: a browser keeps partitioned cookies in a jar of their own, so
  one set with `Partitioned: true` used to stay in it. The second line adds about 100 bytes per cookie to the response
  header, which counts when `ClearCookie()` expires many cookies behind a proxy that limits the header size.
- **Cookie(), with `Partitioned`**: The `Path` of a partitioned cookie is now sent as given; it used to be replaced by
  `/`. A browser that got such a cookie before the update keeps it under `Path=/`, so a logout that expires the cookie
  with its own `Path` leaves the old one in place, and the browser goes on sending it until it expires. Where the server
  still accepts the old value, expire that one too. `Cookie` keeps one cookie per name, so a second call would replace the
  first: add it as a line of its own after the call, with the cookie's name, `SameSite` and `Domain`, as in
  `c.Res().Add(fiber.HeaderSetCookie, "auth=; Max-Age=0; Path=/; Secure; SameSite=None; Partitioned")`. A name with the
  `__Host-` prefix still gets `Path=/`, without which a browser refuses the cookie.
- **Cookie()**: A value with a space or a comma is now written in double quotes, as `net/http` does, because neither is
  a `cookie-octet` ([RFC 6265, Section 4.1.1](https://www.rfc-editor.org/rfc/rfc6265#section-4.1.1)).
  `c.Cookie(&fiber.Cookie{Name: "n", Value: "hello world"})` used to send `n=hello world` and sends `n="hello world"`
  now; the quotes frame the value, and `Cookies` and `GetCookie` return `hello world`. A value that already starts and
  ends with a double quote is accepted and written quoted instead of being dropped as invalid. Values with a semicolon,
  an inner double quote, a backslash, a control character or a non-ASCII character are still refused. Percent-encode a
  value that has to pass through a strict parser.
- **SendFile() and the static middleware, with `ByteRange`**: The file server answered one byte range and nothing
  else. Fiber now applies the rest of [RFC 9110, Section 13.1.5 and Section 14.2](https://www.rfc-editor.org/rfc/rfc9110#section-14.2)
  around it. A request for several ranges used to get `416`; it gets the whole file, as does one with a range unit the
  server does not know and one with a method other than `GET` (a `HEAD` or `POST` with a `Range` used to get `206`).
  The unit is case-insensitive (`Bytes=0-4` used to get `416`). `If-Range` was ignored, so a resumed download was
  spliced onto a file that had changed; the range is now served only when the date in `If-Range` is exactly the file's
  `Last-Modified` (and at least two seconds old), and the whole file is sent otherwise. A number too large for an
  `int`, as in `bytes=0-99999999999999999999`, stands for the end of the file; it used to get `416`.
- **Range()**: A number too large for an `int64` is no longer reported as `ErrRangeMalformed`. As the last position it
  stands for the end of the content, as a suffix length for all of it, and a first position that large cannot be
  satisfied ([RFC 9110, Section 14.1.2](https://www.rfc-editor.org/rfc/rfc9110#section-14.1.2)).
- **SendFile() and the static middleware, `Compress` and resumed downloads**: The compressed and the uncompressed file
  have the same `Last-Modified`, and had the same `ETag` if one was set ahead, so a client that resumed the compressed
  file was sent bytes of the other one. With `Compress`, no range is served for a date in `If-Range` any more, and a
  strong `ETag` goes out weak (`W/`) with a compressed file
  ([RFC 9110, Section 8.8.3](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.3)), so a client that sends it in
  `If-Match` is answered `412 Precondition Failed`. Set a strong `ETag` to let clients resume a file that goes out
  uncompressed.
- **static middleware, on a miss**: A `Content-Type` that middleware in front of `static` has set is kept when `static`
  passes a request on. It used to be cleared, so the next handler sent the type it detected itself.
- **Session, with the ID in a header**: A response that carries the ID says `Cache-Control: private`, in front of the
  directives of the app, unless they hold `no-store`, `private`, `public` or `s-maxage`. Fiber's cache middleware stores the
  response as before, without the header.
- **SendFile() and the static middleware, with `MaxAge`**: The header is now `Cache-Control: max-age=<MaxAge>`, without
  `public`, and it is set only when the response has no `Cache-Control` yet, so a guard's `private, no-store` is kept.
  `public` let a shared cache, the [cache](./middleware/cache.md) middleware included, store a file sent with a cookie.
  For files every client may share, write `public` yourself in `ModifyResponse`, or before `SendFile` or after it
  returns. A `412` and a `416` go out without it, see below.
  A `304 Not Modified` carries the header fields set ahead of the file server as the `200` does, that `Cache-Control`,
  a `Vary` and cookies included; it used to go out without them, and with `max-age=<MaxAge>` in their place.
- **SendFile() and the static middleware, with `If-None-Match`**: A request that carries `If-None-Match` is no longer
  answered by its `If-Modified-Since`, which a recipient must ignore then
  ([RFC 9110, Section 13.1.3](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.3)). The file server sends no `ETag`
  and went by the date alone, so behind the [etag](./middleware/etag.md) middleware, or a handler that sets an `ETag`
  ahead of `SendFile`, a client whose tag no longer named the file still got `304 Not Modified`: a file replaced with
  its modification time kept, as a deploy from an archive leaves it, stayed stale in every browser that had it. The
  file is now sent, and the etag middleware answers `304` when the tag still matches; an `ETag` set ahead is judged
  instead, with a date beside it or without, and a match is answered `304` for a `GET` or `HEAD`, unless `SendFile`
  is called with a status of `300` or above. A request with only `If-Modified-Since` is answered as before.
- **SendFile() and the static middleware, with `If-Match` or `If-Unmodified-Since`**: A `GET` or `HEAD` whose
  condition does not hold is answered `412 Precondition Failed` in place of the file
  ([RFC 9110, Section 13.1.1](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.1) and
  [Section 13.1.4](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.4)). The file server read neither field, so a
  download resumed with `Range: bytes=10-` and `If-Unmodified-Since`, or with `If-Match`, was answered `206` with
  bytes of the file as it is now and appended to what the client held of the old one. `If-Unmodified-Since` fails for
  a date earlier than the file's modification time; `If-Match` holds for `*`, and for a tag only when it is, compared
  strongly, an `ETag` set on the response ahead of the file, so a tag the file server never sent is refused. Both come
  before `If-None-Match`, `If-Modified-Since` and `Range`
  ([Section 13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)), and the `412` has no content and keeps the
  header fields set ahead, except the freshness of the file: a `412` and a `416` answer the conditions or the `Range`
  of one request, which no cache keys on, so an `Expires` in the future, an `X-Accel-Expires` other than zero, and a
  `Cache-Control`, `CDN-Cache-Control` or `Surrogate-Control` that holds none of `no-store`, `no-cache` and `private`
  and gives shared caches freshness are removed from them, whether they were set ahead, written by `ModifyResponse` or
  set once `SendFile` returned. Under a `public, max-age` a shared cache would store the refusal and hand it to every
  client that asks for the file. What keeps a cache from storing it stays, and a response a handler turns into
  another answer keeps them all. Behind the [etag](./middleware/etag.md) middleware the file is sent whole for a request
  with `If-Match`, read for a `HEAD` as for a `GET`, and that middleware judges the `If-Match`, which holds only as
  `*` for the weak tag it makes, then answers the `If-None-Match` or, without one, the `If-Modified-Since` with a `304`. It judges
  the response that the handlers between them leave it, and refuses one it makes no tag of with `412`, as without
  that middleware, such as a file without content or one that a compression middleware turns into a stream.
- **SendFile() and the static middleware, with a file dated in the future**: A file whose modification time is later
  than the server's clock is sent with the `Date` of the response as its `Last-Modified`, which an origin server must
  not generate later than that
  ([RFC 9110, Section 8.8.2.1](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.2.1)). The time of the file system
  went out as it was, so a file extracted with the dates of another machine, or written while the clock was ahead,
  carried a `Last-Modified` in the future, and a client that held it was answered `304 Not Modified` for every
  version written before that date came. Until the clock passes the file's own time, a request with
  `If-Modified-Since` is answered with the file, and one with `If-Unmodified-Since` is refused for every date before
  that time, the `Last-Modified` it was sent included; an `If-Modified-Since` that is itself later than the current
  time, which a client can hold from a response sent before, is taken for no condition. The server renews
  `Date` once a second, so this also holds for a file requested within about a second after it was written.
- **SendFile() and the static middleware, with `Compress`**: Every `200`, `206` and `304` for a file carries
  `Vary: Accept-Encoding`. The file server sent it only with a compressed body, so the file as stored, sent to a
  client that takes no coding, and a part of it, which `ByteRange` cuts from the stored file, went out without it,
  though a `206` has to carry the `Vary` of the `200` to the same request
  ([RFC 9110, Section 15.3.7](https://www.rfc-editor.org/rfc/rfc9110#section-15.3.7)): a cache could hand them to a
  client that had asked for, and would have got, the compressed file.
- **SendFile() and the static middleware, compressed copies**: With `Compress`, the compressed copy of a file on
  disk is kept in memory, at most 64 MiB of them in the process, and no longer written next to the file under a suffix
  such as `.fiber.gz`. There it was a file of its own: a route that guards the file does not cover its name, it stayed
  when the file was deleted, and whatever lay under that name was sent for the file. The default suffixes are no longer
  looked for, and a file whose name ends in one of them, or in fasthttp's `.fasthttp.gz`, `.fasthttp.br` or
  `.fasthttp.zst`, is not found, unless it is itself the root given to the static middleware. A copy that your build
  puts there under a suffix from `CompressedFileSuffixes` is still sent, unless it is a second or more older than the
  file; it is then left alone, where it used to be overwritten. Delete the copies that earlier versions wrote, see
  [Static](./middleware/static.md#serving-pre-compressed-files).
- **SendFile() and the static middleware, with `Compress` and an `FS`**: A file is compressed once, however many clients
  ask for it at the same time, and its copy counts towards the same 64 MiB, until the last response that sends it is
  done. Each of those requests used to compress it for itself, and each file server dropped its copies after
  `CacheDuration`. A client that accepts a coding also gets the index file or the listing of the root of the `FS`, for
  which it was answered `404 Not Found`.
- **Static middleware, with `StrictRouting`**: The `Location` of the redirect to a directory's spelling with the slash
  is always a path on the host that was asked. One that starts with `//`, as a request served outside a route or under
  a route whose prefix starts with `//` can, is written behind `/.` (`/.//name/`); it used to name another host.
- **SendFile() and Download()**: A file that is not found returns `fiber.ErrNotFound`. The error used to carry the file
  name, which the default error handler sent to the client along with its directory.
- **Body()**: The `415` or `501` set for a `Content-Encoding` that cannot be undone now comes with
  `Accept-Encoding: gzip, deflate, br, zstd`, the codings `Body` decodes. A server that refuses a request for its content
  coding ought to name the ones it accepts, so the client can tell that case from an unsupported media type
  ([RFC 9110, Section 12.5.3](https://www.rfc-editor.org/rfc/rfc9110#section-12.5.3) and
  [Section 15.5.16](https://www.rfc-editor.org/rfc/rfc9110#section-15.5.16)).
- **Body()**: A body with more than one content coding, such as `Content-Encoding: gzip, gzip`, is now answered
  `415 Unsupported Media Type` before anything is decoded, since `DecompressedBodyLimit` bounds the size of each result
  but not the time it takes to decode it. `identity` does not count as a coding. An app that receives such bodies can
  decode them itself from `BodyRaw()`.
- **FormValue(), FormFile(), MultipartForm() and Bind().Form()**: A form is read only where the form parser reads the
  bytes `Body()` returns. A urlencoded form under a `Content-Encoding` other than `identity`, and a multipart form under
  one other than a single `gzip` (or `x-gzip`), is refused: `FormValue` finds query parameters only, `FormFile` and
  `MultipartForm` return `fiber.ErrUnsupportedMediaType`, and `Bind().Form()` fails with
  `binder.ErrFormContentEncoding`.
- **Render()**: The `fiber.Map` passed as `bind` is no longer modified. `ViewBind` values and, with
  `PassLocalsToViews`, the `Locals` used to be written into it, so a map kept across requests carried the first
  request's values into every later render, and a nil `fiber.Map` panicked. They are now merged into a copy, and a
  key in the passed map still wins. Without a `Views` engine, `Render` now parses a copy of the template file, so
  the output no longer depends on `Config.Immutable`.
- **Context()**: Renamed to `RequestCtx()` to access the underlying `fasthttp.RequestCtx`.
- **Host()**: Behind a trusted proxy, empty `X-Forwarded-Host` elements are skipped and repeated field lines are read in the order they were received, so `,example.com` answers `example.com`, and a value with no host left falls back to the `Host` header instead of an empty string. See [`Ctx.Host`](./api/ctx.md#host).
- **IP()**: When `EnableIPValidation` is `true` and `TrustProxyConfig` is set, `c.IP()` now walks the `X-Forwarded-For` chain from right to left and returns the first non-trusted IP, instead of the leftmost syntactically valid IP. This closes an IP-spoofing vector where an attacker could prepend a fake address and have it returned by `c.IP()`. The same holds with only `UnixSocket` trusted: there is no proxy to skip, so `c.IP()` returns the rightmost entry, the one the proxy on the socket appended. An entry that is not an IP address, such as `203.0.113.50:51234` or `unknown`, ends the walk, and `c.IP()` returns the last trusted proxy passed or the peer's address instead of an entry further left; a proxy that appends `IP:port` entries has to send the bare address. Repeated field lines of the proxy header are joined in the order they were received. Apps with `EnableIPValidation = false` (the default) are unaffected. See [`Ctx.IP`](./api/ctx.md#ip) and the [reverse proxy guide](./guide/reverse-proxy.md#getting-the-real-client-ip-address) for details.
- **IPs()**: Empty `X-Forwarded-For` elements are now ignored after trimming spaces and tabs, even when `EnableIPValidation` is disabled. Repeated commas and whitespace-only elements no longer produce empty strings in the returned slice. See [`Ctx.IPs`](./api/ctx.md#ips).
- **UDP peers**: `c.IP()`, `IsFromLocal()` and `IsProxyTrusted()` read a UDP peer's own address. They used to read fasthttp's `RemoteIP`, which reports every peer that is not on TCP as `0.0.0.0`, so `c.IP()` was `0.0.0.0` for a UDP peer, `IsFromLocal()` never held for one, and a UDP peer was trusted whenever `0.0.0.0` was. A UDP peer is now trusted by its own address or range, so one trusted only through `0.0.0.0` is no longer trusted, and the forwarded headers of a trusted one are read as a TCP proxy's are.
- **No peer address**: A connection that reports no peer, as one the client has reset may, is no longer read as a TCP peer at `0.0.0.0` by `IsProxyTrusted()`, the IP filter and the limiter's `RequireClientIP`. `c.IP()` still returns `0.0.0.0`.
- **Links()**: A link target is percent-encoded where it holds what a URI reference cannot: control characters, spaces, non-ASCII characters, ``"<>\^`{|}``, a `%` that starts no escape, and `[` and `]` outside an IP literal. The target stands between `<` and `>` ([RFC 8288, Section 3](https://www.rfc-editor.org/rfc/rfc8288#section-3)), so `c.Links("/a>b", "next")` used to end it at the `>` and leave `b>; rel="next"` to be read as its parameters; it sends `</a%3Eb>; rel="next"` now. Escapes the target already has are kept.
- **Links()**: Adds to a `Link` header that is already set, as `res.links` does in Express, instead of replacing it. A second call, or one after `SendEarlyHints`, keeps the earlier links; call `c.Del(fiber.HeaderLink)` first to replace them. See [`Ctx.Links`](./api/ctx.md#links).
- **Scheme()**: Behind a trusted proxy, the scheme headers are ranked instead of read in the order they arrive: `X-Forwarded-Proto` wins over `X-Forwarded-Protocol`, then `X-Forwarded-Ssl: on`, then `X-Url-Scheme`, so a client can no longer override the proxy's `X-Forwarded-Proto` with one of the others. A proxy that sets only a lower-ranked header must drop the ones above it. Empty elements of an `X-Forwarded-Proto` or `X-Forwarded-Protocol` list are skipped, so `,https` announces `https`. See the [reverse proxy guide](./guide/reverse-proxy.md#scheme-and-host-behind-a-proxy).
- **Append()**: In `Cache-Control`, `Surrogate-Control` and fields such as `CDN-Cache-Control`, a directive named inside a quoted argument no longer counts as listed, and a value goes in front of a list that leaves a quoted argument open.
- **FullURL()**: For an absolute-form request target (`GET http://example.com/search HTTP/1.1`) only the path and query follow the host. The target used to be appended whole, so its scheme ran on from the host name.

### SendEarlyHints

`SendEarlyHints` sends an informational [`103 Early Hints`](https://developer.chrome.com/docs/web-platform/early-hints) response with `Link` headers based on the provided `hints` argument, so a browser can start preloading assets while the server is still preparing the final response.

```go
hints := []string{"<https://cdn.com/app.js>; rel=preload; as=script"}
app.Get("/early", func(c fiber.Ctx) error {
    if err := c.SendEarlyHints(hints); err != nil {
        return err
    }
    return c.SendString("done")
})
```

Older HTTP/1.1 clients may ignore these interim responses or handle them inconsistently.

### SendStreamWriter

Fiber v3 adds buffered streaming with the `SendStreamWriter` method:

```go
func (c Ctx) SendStreamWriter(streamWriter func(w *bufio.Writer)) error
```

With this new method, you can implement:

- Server-Side Events (SSE)
- Large file downloads
- Live data streaming

```go
app.Get("/sse", func(c fiber.Ctx) error {
    c.Set("Content-Type", "text/event-stream")
    c.Set("Cache-Control", "no-cache")

    return c.SendStreamWriter(func(w *bufio.Writer) {
        // Pace the events: a loop without a pause streams to every client as
        // fast as it reads, and keeps a CPU busy per client
        ticker := time.NewTicker(time.Second)
        defer ticker.Stop()
        for range ticker.C {
            fmt.Fprintf(w, "event: my-event\n")
            fmt.Fprintf(w, "data: Hello SSE\n\n")

            if err := w.Flush(); err != nil {
                log.Print("Client disconnected!")
                return
            }
        }
    })
})
```

The server frames the stream and manages the `Connection` and `Transfer-Encoding` fields itself. For Server-Sent
Events, the [SSE middleware](./middleware/sse.md) adds heartbeats, event formatting and disconnect detection.

You can find more details about this feature in [/docs/api/ctx.md](./api/ctx.md).

### Drop

Fiber v3 adds `Drop`, which silently terminates requests.

```go
func (c Ctx) Drop() error
```

With this method, you can:

- Block certain requests without notifying the client to mitigate DDoS attacks
- Protect sensitive endpoints from unauthorized access without leaking errors.

:::caution
Use additional measures as well, such as firewalls and proxies, to protect your server endpoints by blocking
malicious connections before the server establishes a connection.
:::

```go
app.Get("/", func(c fiber.Ctx) error {
    if c.IP() == "192.168.1.1" {
        return c.Drop()
    }

    return c.SendString("Hello World!")
})
```

You can find more details about this feature in [/docs/api/ctx.md](./api/ctx.md).

### End

This new method matches the Express.js API's `res.end()` method.

```go
func (c Ctx) End() error
```

With this method, you can:

- Stop middleware from controlling the connection after a handler further up the method chain
  by immediately flushing the current response and closing the connection.
- Use `return c.End()` as an alternative to `return nil`

```go
app.Use(func (c fiber.Ctx) error {
    err := c.Next()
    if err != nil {
        log.Printf("Got error: %v", err)
        return c.SendString(err.Error()) // Will be unsuccessful since the response ended below
    }
    return nil
})

app.Get("/hello", func (c fiber.Ctx) error {
    query := c.Query("name", "")
    if query == "" {
        _ = c.SendString("You don't have a name?")
        _ = c.End() // Closes the underlying connection; errors intentionally ignored
        return errors.New("No name provided")
    }
    return c.SendString("Hello, " + query + "!")
})
```

---

## 📎 Binding

Fiber v3 introduces a new binding mechanism that binds request data to structs from sources such as URL parameters, query parameters, headers, and request bodies, all through one API.

### New Features

- Unified binding from URL parameters, query parameters, headers, and request bodies.
- Support for custom binders and constraints.
- Improved error handling and validation.
- Custom converters registered with `binder.ParserType.ConverterE` can report why a value failed to bind. [Learn more](./api/bind.md#setparserdecoder).
- Support multipart file binding for `*multipart.FileHeader`, `*[]*multipart.FileHeader`, and `[]*multipart.FileHeader` field types.
- Support for unified binding (`Bind().All()`) with defined precedence order: (URI -> Body -> Query -> Headers -> Cookies). A struct can customize the order for all its fields with one `binding_source` tag on any top-level field. [Learn more](./api/bind.md#all).
- Support MsgPack binding for request body. The body has to start with a complete MessagePack value whose arrays and maps nest at most 10,000 deep, or it fails the bind before `MsgPackDecoder` gets it. An empty body is left to the decoder. [Learn more](./guide/advance-format.md#msgpack).
- An XML, MsgPack or CBOR decoder that panics on a request body fails the bind like one that returns an error, instead of ending a server that does not use the Recover middleware. [Learn more](./api/bind.md#body).
- A request body that `c.Body()` cannot read fails `Body`, `JSON`, `XML`, `MsgPack`, `CBOR` and `All` with the status `c.Body()` answers it with: `415 Unsupported Media Type` for a `Content-Encoding` that is not undone, with the accepted codings in `Accept-Encoding` ([RFC 9110, Section 12.5.3](https://www.rfc-editor.org/rfc/rfc9110#section-12.5.3)), `501` for `compress` or `x-compress`, and `413` for a body past `BodyLimit`, on the default context: a [custom context](./api/app.md#newwithcustomctx) is read through its own `Body` method, and its decoders are still given the text of the error, as below. `c.Body()` returns the text of such an error in the body's place, and the decoders took that text for the payload: a JSON bind failed with `invalid character 'U'`, which `WithAutoHandling` answered `400` and the default error handler `500`, and a CBOR or MsgPack bind could succeed with a value read from the text. [Learn more](./api/bind.md#body).
- A form that is larger than `BodyLimit` fails with `413 Request Entity Too Large` too, in `Form`, `Body` and `All` as well as in `c.MultipartForm()` and `c.FormFile()`. A handler that returned the error answered `500`, or `400` with `WithAutoHandling`. The error still wraps `fasthttp.ErrBodyTooLarge`, but is no longer a `*fiber.BindError`. [Learn more](./api/bind.md#form).
- `Bind().Body()` and `Bind().All()` read the structured syntax suffix of a media type after its last `+`, where it always stands ([RFC 6838, Section 4.2](https://www.rfc-editor.org/rfc/rfc6838#section-4.2)). A subtype with more than one, such as `application/did+ld+json` or `application/vc+ld+json`, was read from the first `+`, as `application/ld+json`, and answered `422 Unprocessable Entity`; it now binds as JSON. A custom binder registered for `application/ld+json` no longer receives those types.
- `Bind().BodyBytes()` returns the request body as the body binders read it, failing as they fail whatever the response holds, `Bind().DecoderMediaType()` the media type `Body` picks its decoder by, and `Bind().ValidationSkipped()` the setting `SkipValidation` made, so code that changes it can put it back. [Learn more](./api/bind.md#reading-the-body-yourself).
- `Bind().MergeNested(true)` makes `Bind().All()` merge nested structs field by field, so a later source fills the fields of a nested struct that an earlier source set only in part, such as `address.zip` from the query after `address.city` from the body. It is off by default, which keeps such a struct as a whole, and `Bind().MergesNested()` reports the setting. [Learn more](./api/bind.md#mergenested).
- Support `map[string]T` struct fields in query and form binding: `attributes[color]=red` or `attributes.color=red` fills `Attributes map[string]string`, and maps of slices keep repeated values. [Learn more](./api/bind.md#map-fields).
- With `EnableSplittingOnParsers`, the header and response header binders read a comma-separated value as an HTTP list: the spaces and tabs around each element are removed and empty elements are skipped, so `X-Ids: 1, 2` binds `[]int{1, 2}`. This also applies to a `map[string][]string`, whose elements no longer keep a leading space. [Learn more](./api/bind.md#header).
- With `DisableHeaderNormalizing`, the header binders take lines whose names differ only in letter case for one header. A struct field used to get the lines of one spelling only, unlike `c.GetAll()`.
- The message of a failed bind ends after 4,096 bytes with `...`, as does the one of a multipart form that cannot be parsed. Decoders quote what they reject, so the message, which goes into the default response and the log, could be several times as long as the body. [Learn more](./api/bind.md#inspecting-the-underlying-error).
- An XML body bound into a type that holds a struct which embeds itself, or a slice of itself, fails the bind. `encoding/xml` follows it until the stack overflows, which ended the server. [Learn more](./api/bind.md#body).

A key bound into a struct can have at most 64 segments (`items[0][sku]` has three). A deeper key fails the bind with `binder.ErrKeyTooDeep`; map destinations are not limited. In a struct with a slice of structs inside a slice element or below a field of its own type, an index that can grow such a slice, such as the `3` in `items[0][variants][3][sku]`, counts as its value plus one elements of the largest such slice element, and keys that add up to more than 8 MiB fail the bind with `binder.ErrTooManyElements`. [Learn more](./api/bind.md#nested-and-array-form-fields).

With `EnableSplittingOnParsers`, a value whose key is longer than 1,024 bytes is not split at its commas: a slice of strings or a map of them gets it as one element.

`Bind().Query` and `Bind().Form`, and with them `Bind().Body` and `Bind().All`, drop an empty `[]` only at the end of a key, where it marks a list: `colors[]` still fills `Colors`. It was dropped anywhere in a key, so `col[]ors` filled the field as well; such a key now matches nothing. [Learn more](./api/bind.md#bracket-notation).

`Bind().Form`, `Bind().Body` and `Bind().All` read a `Content-Type` with a tab before its parameters, such as `multipart/form-data<TAB>; boundary=x`, as the form readers do; a multipart form sent that way used to bind nothing.

`Bind().Cookie` and `Bind().All` bind a tagged field from the cookie `c.Cookies` returns for its tag: the first value of a repeated name instead of the last, and only the exact spelling. A cookie that matches the tag only ignoring case, or reaches a promoted field through its embedded struct (`Auth.token`), is no longer bound (with `IgnoreUnknownKeys` off it fails the bind as an unknown key), and the dotted name of a nested field (`auth.token`, `items.0.token`) has to spell every tag as written, with an index in plain digits. A slice field gets the elements of that one cookie. [Learn more](./api/bind.md#cookie).

`Bind().Header` and `Bind().RespHeader`, and with them `Bind().All`, fill a field promoted from an embedded struct only from the header it names, in any case. A header named after the struct as well (`Auth.X-Token` for the `X-Token` of an embedded `Auth`) was read for it too, which is no name `c.Get` knows. [Learn more](./api/bind.md#header).

A multipart form is bound in the sorted order of its part names, so the same part wins on every bind: of the names that give one key (`user.role` and `user[role]`) a field takes the last one's value, a file field the first one's file and a slice those of all, and of the keys that address one field (`role` and `Role`) the one whose first name sorts last wins, of two file keys the one that sorts last (`user.avatar` over `user[Avatar]`, whose key is `user.Avatar`). It used to depend on map order and could differ between two binds of one request. [Learn more](./api/bind.md#form).

<details>
<summary>Example</summary>

```go
type User struct {
    ID    int    `uri:"id"`
    Name  string `json:"name"`
    Email string `json:"email"`
}

app.Post("/user/:id", func(c fiber.Ctx) error {
    var user User
    if err := c.Bind().Body(&user); err != nil {
        return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
    }
    // Bind the path last, so it overwrites an ID the body set
    if err := c.Bind().URI(&user); err != nil {
        return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
    }
    return c.JSON(user)
})
```

In this example, the `Bind` method binds the request body and then the route parameter to the `User` struct. `Body` never reads a `uri` tag, and a body that sends `"id": 999` fills `ID` through its Go name, which would let the client pick the user the handler acts on: binding the path last overwrites it. `All` is not enough on its own, since a later source fills a field that an earlier one left at its zero value, as `/user/0` does.

</details>

## 🔬 Extractors Package

Fiber v3 introduces a new shared `extractors` package that consolidates value extraction utilities previously duplicated across middleware packages. It has one API for extracting values from headers, cookies, query parameters, form data, and URL parameters, with built-in chain/fallback logic and security considerations.

### Key Features

- One package extracts values from headers, cookies, query parameters, form data, and URL parameters
- A built-in fallback tries several extraction sources in order
- Source inspection for security-sensitive operations: `Resolve` reports which source produced a value, and `Extractor.Walk` and `Extractor.Contains` inspect every extractor of a chain
- Strongly typed extraction with proper error handling
- Optimized extraction functions with minimal overhead

### Available Extractors

- `FromAuthHeader(authScheme string)`: Extract from Authorization header with scheme support. One or more spaces may separate the scheme from the token, as RFC 9110 Section 11.4 allows
- `FromCookie(key string)`: Extract from HTTP cookies
- `FromParam(param string)`: Extract from URL path parameters
- `FromForm(param string)`: Extract from form data
- `FromHeader(header string)`: Extract from custom HTTP headers
- `FromQuery(param string)`: Extract from URL query parameters
- `FromCustom(key string, extractor func(c fiber.Ctx) (string, error))`: Define custom extraction logic with metadata
- `Chain(extractors ...Extractor)`: Chain multiple extractors with fallback logic

### Usage Example

```go
import "github.com/gofiber/fiber/v3/extractors"

// Extract API key from multiple sources with fallback (headers only: a key in
// the query string ends up in logs and browser history)
apiKeyExtractor := extractors.Chain(
    extractors.FromAuthHeader("Bearer"),
    extractors.FromHeader("X-API-Key"),
)

app.Use(func(c fiber.Ctx) error {
    apiKey, err := apiKeyExtractor.Extract(c)
    // Check the key itself, comparing in constant time as keyauth does: any
    // value passes a check that only looks for one
    if err != nil || !isValidAPIKey(apiKey) {
        return c.Status(401).SendString("invalid or missing API key")
    }
    return c.Next()
})
```

### Migration from Middleware-Specific Extractors

Middleware packages in Fiber v3 now use the shared extractors package instead of maintaining their own extraction logic. That removes about 500 lines of duplicated extraction code, makes extraction behave the same in every middleware, and keeps the extraction logic, its security considerations and its warnings in one place.

## 🧪 Fibertest package

Fiber v3 adds a `fibertest` package that measures a request through an app in a Go benchmark, as `net/http/httptest` helps test a `net/http` handler. It is a package of its own, so an app built with Fiber does not link Go's `testing` package.

`fibertest.Benchmark(b, app, req)` sends the request over a kept-alive in-memory connection, which the app's server serves, or, with `BenchmarkConfig.HandlerOnly`, straight through the app's handler, and `BenchmarkConfig.Parallel` spreads the iterations over `b.RunParallel`. Unlike `app.Test`, which sets everything up again for every request, it sets up once and reuses the connection, so the numbers measure the app. See [Fibertest](./api/fibertest.md).

```go
func BenchmarkHello(b *testing.B) {
    app := fiber.New()
    app.Get("/hello", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    fibertest.Benchmark(b, app, httptest.NewRequest(fiber.MethodGet, "/hello", nil))
}
```

## 🔄 Redirect

Fiber v3 adds new redirect methods and improves existing ones.

### New Methods

- `Redirect().To()`: Redirects to a specific URL.
- `Redirect().Route()`: Redirects to a named route.
- `Redirect().Back()`: Redirects to the previous URL.

<details>
<summary>Example</summary>

```go
app.Get("/old", func(c fiber.Ctx) error {
    return c.Redirect().To("/new")
})

app.Get("/new", func(c fiber.Ctx) error {
    return c.SendString("Welcome to the new route!")
})
```

</details>

### Disabling flash messages

Flash messages travel in the `fiber_flash` cookie, so only a client that keeps cookies across the redirect (a browser, typically) receives them, and every request is scanned for the cookie. Deployments whose clients keep no cookies can turn the feature off with `fiber.Config{DisableFlashMessages: true}`: `Redirect().With` and `WithInput` then set no cookie, `Messages` and `OldInput` report nothing, and the scan is skipped.

### Changed behavior

:::info

The default redirect status code has been updated from `302 Found` to `303 See Other` to ensure more consistent behavior across different browsers.

:::

The flash cookie is kept within 4096 bytes, about 2 KB of messages and input, since browsers drop a larger one: when they need more, only the input values that fit with the messages in about 1.5 KB are kept, which leaves room for `encryptcookie`, and no cookie is set when the messages alone do not fit. The limit of 4096 bytes applies before `encryptcookie` makes the cookie larger. `WithInput` used to send a large form back in a cookie of more than twice its size.

`Redirect().Back()` with a `300`, `301` or `308` status adds `Referer` to `Vary`, since the referer picks the target: a cache that stores the redirect must not send one client's target to another.

`Redirect().Back()` takes the fallback for a referer that names a user or password before the host, such as `http://user:pw@example.com/prev`. The origin check reads the host alone, so the value passed it and went out in `Location`, where a userinfo part is not to be generated and is to be treated as an error when it arrives from an untrusted source ([RFC 9110, Section 4.2.4](https://www.rfc-editor.org/rfc/rfc9110#section-4.2.4)). A browser sends none in `Referer`.

`Redirect().To()`, and with it `Route()` and `Back()`, percent-encodes what the `Location` it sends cannot hold, and so does `c.Location()`: control characters, spaces, non-ASCII characters, ``"<>\^`{|}``, a `%` that starts no escape, and `[` and `]` anywhere but around an IP literal such as `http://[::1]:8080`. The field is a URI reference ([RFC 9110, Section 10.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-10.2.2)), which holds none of them ([RFC 3986, Section 2](https://www.rfc-editor.org/rfc/rfc3986#section-2)): `c.Redirect().To("/über?q=a b")` used to put the raw bytes on the wire, which clients decode each in their own way, and sends `/%C3%BCber?q=a%20b` now. A tab, which a browser deletes from a URL, and a CR or LF, which fasthttp turned into a space, are encoded as well. Escapes the location already has are kept.

An app that redirects to such a path itself can notice: `c.Redirect().To("/a|b")` sends `/a%7Cb`. A route reads the path without decoding it by default, so `/:name` gets `a%7Cb` where a client that sent the `|` raw gave it `a|b`; decode the parameter, or set [`UnescapePath`](./api/fiber.md#unescapepath). A `\` is sent as `%5C`, which a browser no longer folds into a `/`.

## 🌎 Client package

The Gofiber client has been completely rebuilt, with new features such as Cookiejar and request/response hooks.
See the [client docs](./client/rest.md) for what's new in the client.

### Configuration improvements

The v3 client centralizes common configuration on the client instance and lets you override it per request with `client.Config`.
You can define base URLs, defaults (headers, cookies, path parameters, timeouts), and toggle path normalization once, while still
using axios-style helpers for each call.

```go
cc := client.New().
    SetBaseURL("https://api.service.local").
    AddHeader("Authorization", "Bearer <token>").
    SetTimeout(5 * time.Second).
    SetPathParam("tenant", "acme").
    SetDisablePathNormalizing(true)

resp, err := cc.Get("/users/:tenant/:id", client.Config{
    PathParam: map[string]string{"id": "42"},
    Param:     map[string]string{"include": "profile"},
})
if err != nil {
    panic(err)
}
defer resp.Close()
fmt.Println(resp.StatusCode(), resp.String())
```

:::caution
A path parameter value now fills exactly one path segment. A value holding `/`
or `\`, a value that is exactly `.` or `..`, an empty value, and one of those
followed by `;` parameters, such as `..;`, are rejected with
`ErrPathParamInPath`; a value substituted into the host must already be a
valid host or the request fails with `ErrPathParamInHost`. Previously such a
value was pasted in unchanged, so `SetPathParam("id", "../../admin")` on
`/api/:id` quietly sent the request to `/admin`. Call
`SetDisablePathNormalizing(true)` on the client to send a multi-segment value on
purpose (for a client from `NewWithClient`, create the fasthttp client with
`DisablePathNormalizing: true` as well); the setting on a single request only
counts for a client that already sends paths as written. `.`, `..` and an empty
value stay rejected either way, with or without `;` parameters, because a server
resolves a dot segment and may merge slashes.
:::

:::note
`Debug()` logs the raw request and response after each response through the
client's logger, which is Fiber's default logger unless `SetLogger` chose
another one. The text is logged as it is, `Authorization` and `Cookie` headers
and bodies included. A request with no referer set carries no `Referer` header;
it used to carry an empty one.
:::

### Fasthttp transport integration

- `client.NewWithHostClient` and `client.NewWithLBClient` allow you to plug existing `fasthttp` clients directly into Fiber while keeping retries, redirects, and hook logic consistent.
- Dialer, TLS, and proxy helpers now update every host client inside a load balancer, so complex pools inherit the same configuration.
- The Fiber client exposes `Do`, `DoTimeout`, `DoDeadline`, `DoRedirects`, and `CloseIdleConnections`, matching the surface area of the wrapped fasthttp transports.
- Redirects are off by default (`MaxRedirects` is `0`). The `Request` methods follow them for `GET`, `HEAD` and `QUERY` requests only, while `Client.DoRedirects` follows any method. A redirect to a host that is neither the original hostname (on any port) nor one of its subdomains drops the credentials of the original request (`Authorization`, `Proxy-Authorization`, `Cookie` and related headers), and a redirect from HTTPS to HTTP fails with `client.ErrRedirectDowngrade`. Headers named with `Client.SetRedirectSensitiveHeaders`, `Request.SetRedirectSensitiveHeaders` or `Config.RedirectSensitiveHeaders` are dropped with them, and all of them are removed whatever case they are stored under; every other header is forwarded. A redirect that drops the body drops the request's trailer section with it, instead of sending its fields to the target as header lines, and fails with `client.ErrRedirectTrailers` when that section announces more than 16 names. With a retry configuration, a chain that fails is retried from the original request. A client that sends the path as built (`SetDisablePathNormalizing(true)`) resolves a `Location` on the path as sent and decodes none of its escapes. `Client.DoRedirects` goes by that setting and no longer reads `fasthttp.Request.DisableRedirectPathNormalizing`; a client that normalizes paths normalized each hop when sending it anyway.
- A redirect is requested with the query of its `Location` percent-encoded where it holds what a request line cannot ([RFC 9112, Section 3.2](https://www.rfc-editor.org/rfc/rfc9112#section-3.2)): a space, a non-ASCII byte or one of ``"<>\^`{|}``. Those bytes used to go onto the request line as the `Location` wrote them, so a redirect to `/search?q=hello world` was requested as `GET /search?q=hello world HTTP/1.1`, a request line a server answers with `400`; it is requested as `/search?q=hello%20world` now, whether or not the client normalizes paths. The escapes and the reserved characters of the query are sent as they are. See [SetMaxRedirects](./client/request.md#setmaxredirects).
- A redirect that is followed as a `GET` without the body drops the fields that described that body as well: `Content-Language`, `Content-Location`, `Content-Range`, `Last-Modified`, `Digest`, `Content-Digest`, `Repr-Digest` and `Content-MD5` now go with `Content-Type`, `Content-Encoding` and `Content-Length`, the content-specific fields a user agent is to remove then ([RFC 9110, Section 15.4](https://www.rfc-editor.org/rfc/rfc9110#section-15.4)). The `GET` used to carry the language, location, date and digest of a body it no longer sent, and a server that checks a digest refused it.
- With `SetStreamResponseBody(true)`, a response body that ends in an error, such as a broken connection or a timeout, is no longer replaced by the text of that error. `Body` used to return `unexpected EOF` or `i/o timeout` as if the server had sent it, and `JSON` failed with `invalid character 'u'`. `Body` now returns `nil`, and `JSON`, `XML` and `CBOR` return the error, as `Save` did.
- A client from `client.New`, the default client behind `client.Get` and the other package-level helpers included, buffers a response body of at most 100 MiB and fails a larger one with `fasthttp.ErrBodyTooLarge`. `SetMaxResponseBodySize` changes the limit, and `SetStreamResponseBody(true)` reads a body without buffering it. A wrapped `fasthttp` client keeps its own `MaxResponseBodySize`. The buffer of a body over 1 MiB grows with the data that arrives, in the proxy middleware as well, where the declared length used to be allocated up front.
- `SetStreamResponseBodyIf` limits `SetStreamResponseBody(true)` to the responses a function picks by their header, such as event streams or large files. The others are buffered within `MaxResponseBodySize`. See [SetStreamResponseBodyIf](./client/rest.md#setstreamresponsebodyif).
- A timeout, set with `SetTimeout`, `Config.Timeout` or a context deadline, now bounds the transport as well as the caller: every attempt, retry and redirect hop gets what is left of it, the connection is closed when it passes, and retries stop once the call is over. On a client from `client.New` it also bounds the TLS handshake. With response streaming the deadline also ends reads from `Response.BodyStream()`, so leave it unset for a long-lived stream.
- A canceled context, with or without a deadline, ends the exchange of a client from `client.New` at the transport too, unless the response is streamed: the connection the request was using is closed, so the goroutine and the connection no longer wait for a server that never answers once the connection is open; a dial still in progress runs to its end (3 seconds for the built-in dialer) and its connection is then closed. With `SetStreamResponseBody(true)`, and on a wrapped `fasthttp` client, the caller returns at once while the exchange ends on its own, as before; a timeout or deadline still bounds it, so give such requests one.
- `SetProxyURL` installs its dialer as `DialTimeout` as well, so a request's timeout bounds the dial through the proxy, and `SetDial` removes a `DialTimeout` function, that one or one the wrapped `fasthttp` client was given. A client from `client.New` gives up a connect after at most 3 seconds, and its `ConfigureClient` hook gives a host client without one a `DialTimeout`, which dials through a `Dial` that a hook of your own sets, before or after calling the installed hook.
- A request body set as a stream (`RawRequest.SetBodyStream`) is no longer sent a second time as empty content. The transport reads the stream as it sends the request, so a `307` or `308`, which repeats the request with its content ([RFC 9110, Section 15.4.8](https://www.rfc-editor.org/rfc/rfc9110#section-15.4.8)), and a retry used to send the request again with `Content-Length: 0`, and the call returned the answer to that other request as a success. A `307` or `308` for such a request now fails with `fasthttp.ErrRedirectBodyStream`, in `Client.DoRedirects` too, as it does in `fasthttp`'s own redirect loop, and with a retry configuration the call ends with the error of the attempt that read the stream. A `301`, `302` or `303` is followed as before, and a retry still goes on from there, since the request has no body by then; so does a retry after an attempt that never got to send the request, such as a failed dial.
- A call whose context ends takes back a request body set as a stream (`RawRequest.SetBodyStream`) before it returns: it waits for a read of the stream that is in progress, closes the stream if it is an `io.Closer` (a pipe, file or connection first, which ends a read blocked on it, any other reader after that read), and the exchange, which on a wrapped `fasthttp` client may go on after the call, reads no more of it. A handler that relays `c.BodyStream()` through the client no longer leaves it reading the request's stream once the handler has returned. When such an upload stalls, the call returns once more of it arrives or the server's `ReadTimeout` passes.
- A request body set as a stream is closed once. Releasing the `Request` or giving it another body used to close it a second time, and sending the `Request` again read the closed stream; without a new stream that now fails with `http.ErrBodyReadAfterClose` for most streams that have a `Close` method. A stream whose call was given up no longer reaches the server as a complete body, as one from `SetBodyStreamWriter` could. See [SetContext](./client/request.md#setcontext).
- A client from `client.NewWithLBClient` that sends through a `fasthttp.PipelineClient` keeps the body of a request for a retry and for a `307` or `308`, which used to go out empty, and no longer reads a body stream after the balancer's timeout has ended the call.
- A `Request` sent again picks its cookies anew: it no longer carries the cookie jar's cookies for its previous URL or a cookie deleted or expired since, and a cookie written straight to `RawRequest` before the send is dropped. The cookie jar drops a cookie without a name and trims whitespace around a name, and only a host name matches a cookie `Domain` by suffix: an IP address, with or without an IPv6 zone, matches only itself. A `Domain` above the registrable domain of the host (its public suffix plus one label) is rejected, and a `Domain` cookie is sent only to hosts of that registrable domain. `CookieJar.Get` returns a host-only cookie without a `Domain`, so passed back to `Set` or `SetByHost` it stays host-only instead of being stored for every subdomain. A cookie set in a `Cookie` header of the client or the request is no longer replaced by a jar cookie of the same name.
- The cookie jar applies the rules of RFC 6265bis to the cookies a response sets. A response that did not come over `https` no longer stores a `Secure` cookie, nor a cookie that would replace, shadow or delete a `Secure` cookie the jar holds. A cookie whose name starts with `__Secure-` is stored only with `Secure`, and one whose name starts with `__Host-` only with `Secure`, `Path=/` and no `Domain`, in whatever case the prefix is written. A plain-HTTP response evicts no `Secure` cookie either: in a full storage key it drops cookies without `Secure` only, and in a full jar no key that holds a `Secure` cookie. `Set`, `SetByHost`, `SetKeyValue` and `SetKeyValueBytes` are not held to these rules. See [Cookie jar](./client/examples.md#cookie-jar).
- A client from `client.NewWithHostClient` or `client.NewWithLBClient` sends every hop of a redirect chain to the addresses it was built with. When a redirect names another hostname or changes to `https`, its cookie jar now stays out of that hop: it sends none of its cookies for that origin and stores none. Before, a cookie stored for the named host went to the server that redirected if the redirect set a cookie of the same name, and that server could set cookies for the host. See [SetMaxRedirects](./client/request.md#setmaxredirects).
- A request with files that is sent again gets a new generated multipart boundary. With a boundary from `SetBoundary`, a form field or file that holds a line starting with the delimiter fails the request with `client.ErrBoundaryInContent`, where the receiver used to read the rest of it as further parts. See [SetBoundary](./client/request.md#setboundary).
- The cookie jar stores no cookie without a usable `Path` when the directory it would be scoped to is longer than 1024 bytes, nor any cookie for a host longer than that, so a long URL no longer adds its length to every stored cookie. See [Cookie jar](./client/examples.md#cookie-jar).
- With a cookie jar and redirects followed, the `Set-Cookie` of each redirect is stored, as a user agent has to process it in every response ([RFC 6265, Section 3](https://www.rfc-editor.org/rfc/rfc6265#section-3)). Only the response a chain ended with used to reach the jar: a login that answers `302` with the session cookie was followed to the page behind it without that cookie, the jar never held it, and a cookie a redirect expired stayed in the jar. The cookies are now stored for the host, path and scheme of the hop that set them, also when the chain fails on that redirect, and the hops after it carry them where the jar sends them: a cookie a redirect sets is added to the `Cookie` header or replaces the one of its name, and one it expires is removed. A cookie set with `SetCookie` or a `Cookie` header is kept on every hop that still carries it, as on the first request; one the server is to rotate within the chain belongs in the jar. Under every other name a chain carries the cookies attached before its first hop as before. A chain follows at most 256 cookie names this way, and each hop carries at most 64 cookies of the jar, as the first request does; the cookies set with `SetCookie` or a `Cookie` header are kept and not counted, and a client with a final request hook, which can set cookies that cannot be told from the jar's, drops none. A chain whose redirects set cookies is followed no further once its call has returned on a timeout or a canceled context, so the jar is not used after the call. `Client.DoRedirects` sends a raw request without the jar and is unchanged. See [Cookie jar](./client/examples.md#cookie-jar).
- The cookie jar stores a cookie value in double quotes with them and sends it back that way. The value is all that follows the first `=`, less the whitespace around it ([RFC 6265, Section 5.2](https://www.rfc-editor.org/rfc/rfc6265#section-5.2)), so the quotes are part of it: a cookie set as `pref="dark mode"` used to be answered with `Cookie: pref=dark mode`, another value than the server set, and is answered with `Cookie: pref="dark mode"` now. `CookieJar.Get` returns such a value with its quotes. `Response.Cookies` is unchanged and returns it without them, as `fasthttp` parses it.
- The cookie jar sends back a cookie whose `Path` attribute holds a percent-escape. A request path matches a cookie path as the two were sent ([RFC 6265, Section 5.1.4](https://www.rfc-editor.org/rfc/rfc6265#section-5.1.4)), and the jar compared the attribute as the server wrote it with the request path as `fasthttp` decodes it: a cookie set with `Path=/%C3%BCber` or `Path=/my%20app` was never sent to a URL below that path, and the second went to `/my%2520app` in its place. The attribute is now read the way the path of a request is, percent-decoded and normalized, so the two compare, and `CookieJar.Get` returns it in that form. See [Cookie jar](./client/examples.md#cookie-jar).
- `CookieJar.Set` and `SetByHost` apply the `Max-Age` of a cookie, which takes precedence over `Expires` ([RFC 6265, Section 5.3](https://www.rfc-editor.org/rfc/rfc6265#section-5.3)), and a negative one deletes the stored cookie. They used to look at `Expires` alone, so a cookie with only a `Max-Age` never expired. The jar keeps the date a `Max-Age` stands for, for a cookie from a response as well, so the cookies `CookieJar.Get` returns carry `Expires` and no `Max-Age`.
- A `Request` sent again no longer carries the headers an earlier send took from its client: sent through another client with `SetClient`, or after `Client.Reset`, it has the headers of the client that sends it and its own. A header written straight to `RawRequest` under a key the previous client had is removed with them, before the request hooks run, so a header a hook sets is kept.
- `SetParam`, `SetParams`, `SetFormData` and `SetFormDataWithMap` on a `Request`, `SetParam`, `SetParams` and `SetHeader` on the `Client`, and `QueryParam.Set` and `FormData.Set` replace every value stored under the key, not only the first, so a value added before with `AddParam`, `AddFormData` or `AddHeader` is no longer sent next to the new one. The key moves to the end of the query string or form body.
- `DelFormData` on a `Request` deletes form fields only. On a request with a JSON or raw body it used to replace that body with an empty form.
- `Response.Header` and `Response.Headers` read the header section only; a trailer field of a chunked response is read with `RawResponse.Header.PeekTrailer`.
- A response without a `Content-Type` reports none. `Response.Header`, `Response.Headers` and `RawResponse` used to report `text/plain; charset=utf-8` for it. A handler that relays such a response with `RawResponse.CopyTo` now sends no type either, so a browser may read the body as HTML: see the [note on relaying](./client/response.md).
- A `Config` with both `FormData` and `File` now sends the form fields and files together in one `multipart/form-data` body. Previously, the client sent only the URL-encoded form fields and dropped the files.
- A file reader given with `AddFileWithReader` or `SetReader` is closed when the request is released unsent or the reader is replaced, as it already was when the body was built. The body is built after the client lock is released, so a reader or marshaler that waits on its source no longer holds up the client's other requests.
- Releasing a request no longer puts its files into the file pool. A file that was added twice, used for two requests or kept by the caller used to end up in unrelated requests that way, which could send the wrong file or panic. A file is cleared with its request, so use it for one request only. See [AddFiles](./client/request.md#addfiles).
- A multipart boundary set with `SetBoundary` that is not a token, such as `a:b` or one with a space, is written as a quoted string in the `Content-Type` header: `multipart/form-data; boundary="a:b"`. A parameter value is a token or a quoted string ([RFC 9110, Section 5.6.6](https://www.rfc-editor.org/rfc/rfc9110#section-5.6.6)), and a boundary may hold characters that are no token ([RFC 2046, Section 5.1.1](https://www.rfc-editor.org/rfc/rfc2046#section-5.1.1)); such a boundary used to be written bare, in a header that a parser such as Go's `mime.ParseMediaType` refuses. A boundary that is a token, the generated one included, is sent as before.

## 🧰 Generic functions

Fiber v3 introduces generic functions that simplify common tasks and make code easier to read.

### New Generic Functions

- **StoreInContext**: Stores request-scoped values in both `c.Locals()` and the request `context.Context`, so the same value can be read through middleware `FromContext` helpers and direct locals access.
- **Convert**: Converts a value with a specified converter function and default value.
- **Locals**: Retrieves or sets local values within a request context.
- **Params**: Retrieves route parameters and can handle various types of route parameters.
- **Query**: Retrieves the value of a query parameter from the request URI and can handle various types of query parameters.
- **GetReqHeader**: Returns the HTTP request header specified by the field and can handle various types of header values.

`fiber.Config.PassLocalsToContext` is now available to control whether `StoreInContext` also synchronizes values with request `context.Context` for Fiber-backed contexts. The default is `false` for backward compatibility. `ValueFromContext` continues reading Fiber-backed values from `c.Locals()`.

### Example

<details>
<summary>Convert</summary>

```go
package main

import (
    "strconv"
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/convert", func(c fiber.Ctx) error {
        value, err := fiber.Convert[int](c.Query("value"), strconv.Atoi, 0)
        if err != nil {
            return c.Status(fiber.StatusBadRequest).SendString(err.Error())
        }
        return c.JSON(value)
    })

    app.Listen(":3000")
}
```

```sh
curl "http://localhost:3000/convert?value=123"
# Output: 123

curl "http://localhost:3000/convert?value=abc"
# Output: 0
```

</details>

<details>
<summary>Locals</summary>

```go
package main

import (
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Use("/user/:id", func(c fiber.Ctx) error {
        // ask database for user
        // ...
        // set local values from database
        fiber.Locals[string](c, "user", "john")
        fiber.Locals[int](c, "age", 25)
        // ...

        return c.Next()
    })

    app.Get("/user/*", func(c fiber.Ctx) error {
        // get local values
        name := fiber.Locals[string](c, "user")
        age := fiber.Locals[int](c, "age")
        // ...
        return c.JSON(fiber.Map{"name": name, "age": age})
    })

    app.Listen(":3000")
}
```

```sh
curl "http://localhost:3000/user/5"
# Output: {"name":"john","age":25}
```

</details>

<details>
<summary>Params</summary>

```go
package main

import (
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/params/:id", func(c fiber.Ctx) error {
        id := fiber.Params[int](c, "id", 0)
        return c.JSON(id)
    })

    app.Listen(":3000")
}
```

```sh
curl "http://localhost:3000/params/123"
# Output: 123

curl "http://localhost:3000/params/abc"
# Output: 0
```

</details>

<details>
<summary>Query</summary>

```go
package main

import (
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/query", func(c fiber.Ctx) error {
        age := fiber.Query[int](c, "age", 0)
        return c.JSON(age)
    })

    app.Listen(":3000")
}

```

```sh
curl "http://localhost:3000/query?age=25"
# Output: 25

curl "http://localhost:3000/query?age=abc"
# Output: 0
```

</details>

<details>
<summary>GetReqHeader</summary>

```go
package main

import (
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/header", func(c fiber.Ctx) error {
        userAgent := fiber.GetReqHeader[string](c, "User-Agent", "Unknown")
        return c.JSON(userAgent)
    })

    app.Listen(":3000")
}
```

```sh
curl -H "User-Agent: CustomAgent" "http://localhost:3000/header"
# Output: "CustomAgent"

curl "http://localhost:3000/header"
# Output: "Unknown"
```

</details>

## 🛠️ Utils {#utils}

Fiber v3 removes the built-in `utils` directory and now imports utility helpers from the separate [`github.com/gofiber/utils/v2`](https://github.com/gofiber/utils) module. See the [migration guide](#utils-migration) for detailed replacement steps and examples.

The `github.com/gofiber/utils` module also introduces new helpers like `ParseInt`, `ParseUint`, `Walk`, `ReadFile`, and `Timestamp`.

## 🧩 Services

Fiber v3 introduces a new feature called Services. It lets developers quickly start the services an application depends on, such as database servers, caches or message brokers, instead of provisioning them by hand.

### Example

<details>
<summary>Adding a service</summary>

```go
package main

import (
    "context"
    "log"

    "github.com/gofiber/fiber/v3"
)

type myService struct {
    img string
    // ...
}

// Start initializes and starts the service. It implements the [fiber.Service] interface.
func (s *myService) Start(ctx context.Context) error {
    // start the service
    return nil
}

// String returns a string representation of the service.
// It is used to print a human-readable name of the service in the startup message.
// It implements the [fiber.Service] interface.
func (s *myService) String() string {
    return s.img
}

// State returns the current state of the service.
// It implements the [fiber.Service] interface.
func (s *myService) State(ctx context.Context) (string, error) {
    return "running", nil
}

// Terminate stops and removes the service. It implements the [fiber.Service] interface.
func (s *myService) Terminate(ctx context.Context) error {
    // stop the service
    return nil
}

func main() {
    cfg := &fiber.Config{}

    cfg.Services = append(cfg.Services, &myService{img: "postgres:latest"})
    cfg.Services = append(cfg.Services, &myService{img: "redis:latest"})

    app := fiber.New(*cfg)

    // ...

    log.Fatal(app.Listen(":3000"))
}
```

</details>

<details>
<summary>Output</summary>

```sh
$ go run . -v

    _______ __
   / ____(_) /_  ___  _____
  / /_  / / __ \/ _ \/ ___/
 / __/ / / /_/ /  __/ /
/_/   /_/_.___/\___/_/          v3.0.0
--------------------------------------------------
INFO Server started on:         http://127.0.0.1:3000 (bound on host 0.0.0.0 and port 3000)
INFO Services:     2
INFO   🧩 [ RUNNING ] postgres:latest
INFO   🧩 [ RUNNING ] redis:latest
INFO Total handlers count:      2
INFO Prefork:                   Disabled
INFO PID:                       12279
INFO Total process count:       1
```

</details>

See [Services](./api/services.md) for the configuration and the startup and shutdown lifecycle.

## 📃 Log

The `log.AllLogger[T]` interface (package `github.com/gofiber/fiber/v3/log`) now has a generic type parameter `T` and a method called `Logger`. This method returns the underlying logger instance. This is useful when you register a custom logger with `log.SetLogger` and still want to access the underlying logger with its concrete type.

You can find more details about this feature in [/docs/api/log.md](./api/log.md#logger).

In a context format such as `log.KeyValueFormat`, a tag right behind a `=` is the value of a key/value field, and a value that holds a space, a tab, `=` or `"`, such as a request ID taken from `X-Request-ID`, is now written as a Go quoted string, so it cannot add fields of its own. See [Context Tags](./api/log.md#context-tags).

`logger.Config` has a new field, `ForceColors`, that makes the logger always use colors, even if the output is not a terminal.

```go
package main

import "github.com/gofiber/fiber/v3/middleware/logger"

app.Use(logger.New(logger.Config{
    ForceColors: true,
}))
```

## 📦 Storage Interface

The storage interface has new methods with a `WithContext` suffix. They take a context, so storage operations can have timeouts and be canceled. This matters most when a storage implementation is used outside of the Fiber core, such as in background jobs or long-running tasks.

**New Methods Signatures:**

```go
// GetWithContext gets the value for the given key with a context.
// `nil, nil` is returned when the key does not exist
GetWithContext(ctx context.Context, key string) ([]byte, error)

// SetWithContext stores the given value for the given key
// with an expiration value, 0 means no expiration.
// Empty key or value will be ignored without an error.
SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error

// DeleteWithContext deletes the value for the given key with a context.
// It returns no error if the storage does not contain the key,
DeleteWithContext(ctx context.Context, key string) error

// ResetWithContext resets the storage and deletes all keys with a context.
ResetWithContext(ctx context.Context) error
```

## 🧬 Middlewares

### Important Change for Accessing Middleware Data

In Fiber v3, many middlewares that previously set values in `c.Locals()` using string keys (e.g., `c.Locals("requestid")`) have been updated. To follow Go's context best practices and prevent key collisions, these middlewares now store their specific data in the request's context using unexported keys of custom types.

This means that directly accessing these values via `c.Locals("some_string_key")` will no longer work for such middleware-provided data.

**How to Access Middleware Data in v3:**

Each affected middleware now provides dedicated exported functions to retrieve its specific data from the context. You should use these functions instead of relying on string-based lookups in `c.Locals()`.

Examples include:

- `requestid.FromContext(c)`
- `csrf.TokenFromContext(c)`
- `csrf.HandlerFromContext(c)`
- `session.FromContext(c)`
- `basicauth.UsernameFromContext(c)`
- `keyauth.TokenFromContext(c)`

When used with the Logger middleware, the recommended approach is to use the `CustomTags` feature of the logger, which allows you to call these specific `FromContext` functions. See the [Logger](#logger) section for more details.

### Adaptor

The adaptor middleware has been optimized: it responds faster, uses less memory and makes fewer allocations. A `sync.Pool` now manages `fasthttp.RequestCtx` instances, and HTTP requests and responses are handled better between net/http and fasthttp contexts.

Incoming body sizes now respect the Fiber app's configured `BodyLimit` (falling back to the default when unset) when running Fiber from `net/http` through the adaptor, returning `413 Request Entity Too Large` for oversized payloads. `FiberHandler` and `FiberHandlerFunc` run the handler on a fresh app, so they always apply the default limit; pass your own app to `FiberApp` to configure it.

The adaptor also propagates the request's protocol version, normalized to Fiber's convention (`HTTP/2.0` → `HTTP/2`, `HTTP/3.0` → `HTTP/3`), so `c.Protocol()` reports the real version instead of always `HTTP/1.1`. Interim responses such as `SendEarlyHints`' `103` are silently skipped through the adaptor (there is no client connection to write them to), while the `Link` headers still reach the final response.

`FiberHandler`, `FiberHandlerFunc` and `FiberApp` keep the order `net/http` received a header's repeated lines in for `c.IP()`, `c.Scheme()` and the proxy middleware, even after a header line was removed: removing one could move a front proxy's `X-Forwarded-For` line in front of the client's. In the other direction, `HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext`, `HTTPMiddleware`, `ConvertRequest` and a `net/http` handler registered as a route read the values of a repeated header in `r.Header` in received order.

An adapted `net/http` handler, middleware or `ConvertRequest` request is built from the path the router matched, `c.Path()`, followed by the query as the client sent it, rather than from the request line as it arrived, so a `net/http` guard on `r.URL.Path` sees the `/admin/x` that `/a/../admin/x` was routed as. That path keeps the letter case and the trailing slash the client sent, which the router ignores by default, so a guard that compares `r.URL.Path` still has to allow for `/ADMIN/x` and `/admin/x/`, or be mounted on the prefix with `app.Use`. A byte a path may not carry raw is written as its escape, and the request keeps the host Fiber saw, including the one an absolute-form request line names. `HTTPHandler`, `HTTPHandlerFunc` and `HTTPHandlerWithContext` answer `404 Not Found` for a routed path with an empty segment or an escaped slash, such as `//admin/x` or `/public/..%2Fadmin/x`, which `net/http` would otherwise decode and clean into a path no Fiber middleware ran for, and for one with a backslash, a dot segment carrying parameters (`..;`) or a segment of parameters alone before another (`/;x/admin`), which an upstream behind a handler such as `httputil.ReverseProxy` may resolve into another path; a handler that must serve such names can be wrapped with `HTTPMiddleware` instead. They answer `404 Not Found` as well for a path spelled other than `net/http` would write it back: the router keeps `/R&D` and `/R%26D`, `/user@corp` and `/user%40corp`, `/%C3%BCber` and a raw `/über` apart, so a middleware mounted on one of them does not run for the other, while `http.FileServer` serves the same directory for each. A path reaches the handler under one spelling, the one a middleware can be mounted on: the sub-delimiters, `:` and `@` raw, everything a path may not carry raw, such as a space, a byte of UTF-8, `[`, `]`, `|` or `^`, as an escape with upper-case hex digits. `/R&D/x`, `/%C3%BCber/x` and `/my%20dir/x` are handed on; `/R%26D/x`, `/user%40corp/x`, `/über/x` and `/a[1]/x` are answered with `404`, so a client that percent-encodes `&`, `+` or `,` (`encodeURIComponent` does) is refused behind the adapter, and a path that a middleware set with `c.Path(...)` has to be written escaped. So is a `CONNECT` target that is no host and port, such as `CONNECT über`. With `UnescapePath` the spelling does not matter, but `..%3B` and `/%3Bx/admin` are refused like `..;` and `/;x/admin`, since the router decodes the `%3B`. A `net/http` handler that flushed its response keeps running after the adapter returned and reads the request it was given until it returns, as under `net/http`: Fiber does not reuse the request's `fasthttp.RequestCtx` while it runs, so a handler that ignores its failing writes and blocks keeps its connection, and a slot in `Concurrency` and `MaxConnsPerIP`, until it returns. `HTTPMiddleware` answers `400 Bad Request`, and `ConvertRequest` returns `fiber.ErrBadRequest`, for a routed path fasthttp would read as an authority rather than a path: one that begins with `//` and holds `://`, or one beginning with `//` on a request without a `Host` header. A routed path holding an escape of an unreserved character, which only a stray `%` can forge, is `404 Not Found` from the handler adapters and `400 Bad Request` from `HTTPMiddleware` and `ConvertRequest`, since `URL.Path` would read a forged `%2e%2e` as `..`. A routed path holding a `%` that begins no escape, such as `/100%/x`, is `400 Bad Request` from all of them, as `net/http`'s own server answers it: the router keeps it apart from `/100%25/x`, while `URL.Path` reads both as `/100%/x`. `FiberHandler`, `FiberHandlerFunc` and `FiberApp` route `r.RequestURI` as received, so a raw `/über` is routed as a Fiber server routes it, and when `r.URL` no longer matches that line, the request line `net/http` would write for `r`: a rewritten `r.URL`, as `http.StripPrefix` produces, a request built in code without a `RequestURI`, and the authority of a `CONNECT` request in the authority form. Fiber drops the trailer section of a chunked request as the request arrives or, with `StreamRequestBody`, once its body has been read, so a trailer no longer stands in for a header the wrapped middleware removed or replaced. See the adaptor's [notes and limitations](./middleware/adaptor.md#notes-and-limitations).

Adapted `net/http` handlers behave more as they do under a `net/http` server, whether they are registered directly or wrapped with `HTTPHandler`, `HTTPHandlerFunc`, `HTTPHandlerWithContext` or `HTTPMiddleware`:

- `r.PathValue` reads the params of their route, decoded once as `net/http`'s `ServeMux` decodes them, and `r.Pattern` is the route's path, except for `HTTPMiddleware`.
- `r.Context()` carries `c.Locals` as they were when the handler started, the values of `c.Context()` and `http.LocalAddrContextKey`. It is no longer the `*fasthttp.RequestCtx`: code that asserted that has to take it from a Fiber middleware instead. A handler that flushed no longer races with a middleware that stores locals after `c.Next()`.
- `r.Context()` ends when the handler returns, or before that when Fiber's own server shuts down, the client leaves over HTTP/2 or the handler flushed a response without a body, as to a `HEAD` request, not with `c.Context()`. In a middleware wrapped with `adaptor.HTTPMiddleware` it lasts until the Fiber handlers behind the middleware have returned. It used to end only with the server, so what a handler left waiting on it stayed until then, and could take the process down as the server shut down. Work that goes on with `r.Context()` once the handler has returned is now canceled: give it `context.WithoutCancel(r.Context())` instead, which a shutdown does not end either.
- A `c.Context()` derived from `c` itself, such as `context.WithValue(c, key, value)`, hands none of its values on. Derive it from `c.Context()` instead.
- A panic is recovered and logged with its stack, as `net/http`'s server does, and the error handler answers it: with `500 Internal Server Error` by default, or with the status of a `*fiber.Error` the handler panicked with. It used to take the process down unless the recover middleware caught it, and that middleware no longer sees it. `errors.Unwrap` returns what the handler panicked with (that error, or an error made of any other value), and the error has a `Stack() []byte` method. A handler that panics after it flushed still has its stream cut, and `http.ErrAbortHandler` still ends the exchange without a response. One that panics after it hijacked the connection has its panic logged and is left the connection, as under `net/http`: fasthttp's adaptor logged it through the request's `fasthttp.RequestCtx`, which the server could already have reused, and the next request read into it was then routed as `/`.
- `w.Header()` starts with the response header the Fiber handlers in front set, so `Set` replaces a field and `Del` removes it. The fields of the handler used to be added to those, and one that both set, such as `Access-Control-Allow-Origin` or `Cache-Control`, was sent twice.
- A handler that sets `Content-Encoding` or `Connection` on several lines, as `httputil.ReverseProxy` passes them on, has all of them sent, joined into one. All but the last were lost.
- A response body over 1 MiB, or over 64 KiB if the handler declared its `Content-Length`, is sent as the handler writes it, unless the etag, idempotency or cache middleware in front needs all of it, or compress up to 1 MiB. It used to be held in memory until the handler returned, so a file `http.FileServer` sent took its whole size for every download. A handler that flushes keeps the `Content-Length` it declared.
- `http.NewResponseController(w).Flush()` fails once the client has left or the response was sent without a body, where it always returned `nil`, so a streaming handler can stop on it.
- A status written after the first `Write` is ignored, and a response flushed ahead of its body has no `Content-Type` unless the handler sets one, as under `net/http`. A handler that wrote a part of its body and then failed with `WriteHeader(500)` used to answer `500`.
- The `r.Body` of a request that has one fails with `http.ErrBodyReadAfterClose` once the handler has returned or hijacked the connection, as `net/http` closes it. What the handler left running used to read the body of the next request.
- The request `ConvertRequest` returns gets the same path values, pattern and context values, where its context was `context.Background()`. That context never ends, as before.

Behind `FiberHandler`, `FiberHandlerFunc` and `FiberApp`:

- `c.Context()` carries the values of `r.Context()`, such as a trace span a `net/http` middleware in front stored, where it was `context.Background()`. Its cancellation is not handed on: the timeout middleware would answer a request whose client left as one that timed out, and the storage calls of the limiter and the cache would fail halfway.
- The app's `Use` middleware and its `ErrorHandler` run for a request that is refused, where the adaptor sent a plain-text answer. For a method that [`GETOnly`](./api/fiber.md#getonly) refuses, only the `ErrorHandler` does. A body that breaks off or stalls is answered with `400` or `408`, and one over the limit of an `http.MaxBytesHandler` with `413`, where each got `500`. Two `Content-Type` lines that differ are refused.
- A `CONNECT` request over HTTP/2 is answered at once, where the adaptor waited for the end of the tunnel, and an adapted handler has `r.ProtoMajor` 3 for a request over HTTP/3, where it had 1.
- An IPv6 address without a port in `r.RemoteAddr`, as code in front that goes by a proxy's header sets it, is read. `c.IP()` was empty for it. A name there is no longer looked up.
- The request's `Content-Length` is that of the body that was read, whatever a handler in front left in `r.Header`.
- The request's `Cookie` lines reach the app, and a proxy behind it, as the client sent them. A cookie whose value holds a quote or a backslash was lost.
- `c.Request().URI()` has the scheme `https` for a request over TLS, where it was `http`.
- `ServerHeader`, `DisableDefaultDate`, `DisableDefaultContentType` and `DisableHeaderNormalizing` hold there too, and a response without a `Content-Type` goes out without one. `net/http` guessed one from the body, `text/html` for an uploaded page, also with `X-Content-Type-Options: nosniff`.
- `c.RequestCtx().LocalAddr()` is the address the `net/http` server took the connection on, where it was an empty address.
- `c.Response().ImmediateHeaderFlush` is honored: the header is flushed before the stream has its first byte.
- `c.End()` sends the response at once, where it went out once the handlers had returned, with what they changed in the meantime and without the body of `c.SendStream`, `c.SendStreamWriter` or `c.SendFile`.
- A write deadline that a handler sets holds and takes the place of the server's `WriteTimeout`, where it had no effect. The `WriteTimeout` of the SSE middleware therefore holds too.
- A response stream whose read fails ends the exchange with `panic(http.ErrAbortHandler)`, as Fiber's own server closes the connection, instead of being ended as a whole response.
- The trailer fields of a response are sent after its body, as Fiber's own server sends them, where none reached the client. On HTTP/1.1 they need the chunked framing, so a body that announces trailer fields goes out without the `Content-Length` a handler set for it, while a stream of a given length keeps it and has no trailer fields there.
- Where an adapted `net/http` handler outlives the response, as it does once the client has left, the pooled context is reset once that handler has returned. The values of such a request are closed then, where they never were, and the context is not pooled.
- A response field that holds a single value, such as `Content-Type`, `ETag`, `Location` or `Access-Control-Allow-Origin`, replaces the one `net/http` code in front set, where both were sent ([RFC 9110, Section 5.3](https://www.rfc-editor.org/rfc/rfc9110#section-5.3)). A `Content-Type` set in front stays if the app sets none. Fields that hold a list, such as `Vary`, and fields the adaptor does not know still go out next to those set in front.
- Every `Connection` line of a request reaches the app, so a proxy behind it removes the fields each of them names. All but the last were lost.
- A `204 No Content` goes out without a `Content-Length` over HTTP/2 as well, and a response whose `Connection` field lists `close` next to other options closes the connection. Over HTTP/2 the app sends no such field, as it ended the connection with the client's other requests on it.

A request the timeout middleware gave up on behind `FiberHandler`, `FiberHandlerFunc` or `FiberApp` is answered with its timeout response, as on Fiber's own server, and its `fasthttp.RequestCtx` no longer goes back to the pool while the timed-out handler may still run on it. The pooled context is reset as soon as its request is served, as Fiber's own server resets it, the request before the response: a request value that implements `io.Closer` is closed when its own request ends, and a context waiting in the pool holds nothing of it. The body stream of a response to a `HEAD` request is closed unread, as Fiber's own server does, so a stream writer or an SSE `Handler` does not run for it.

`FiberHandler`, `FiberHandlerFunc` and `FiberApp` build the request as Fiber's own server would read it: the host is `r.Host` alone, a `#` in the request line is routed as `%23`, a path `http.StripPrefix` left without its leading slash gets it back, and a `Trailer` field is dropped. A request line `net/http` reads as an opaque URL, such as `http:admin/users`, and a `Host` fasthttp cannot parse are answered with `400 Bad Request`. So is a path whose dot segments `net/http` may resolve to another path than Fiber does, such as `/a/%2e%2e/b`, `/a%2F..` or `/a//../b`. `FiberApp` applies `GETOnly`, answering any other method with `405 Method Not Allowed` without reading its body. A streamed response is written in chunks to any `http.ResponseWriter` and flushed through `http.ResponseController` instead of being buffered whole when the writer has no `Flush`, and `c.Drop`, `c.Hijack` or an aborted `net/http` handler behind the adaptor ends the exchange without a response (`panic(http.ErrAbortHandler)`). `HTTPMiddleware` copies a request with more than 64 header lines back in one pass, so `RawHeaders()` is empty behind it for such a request; its docs now state that the Fiber handlers run after the wrapped middleware has returned.

`FiberHandler`, `FiberHandlerFunc` and `FiberApp` no longer hand `net/http` a `Content-Length` the response stored for another body than the one they write, which a sender must not forward ([RFC 9110, Section 8.6](https://www.rfc-editor.org/rfc/rfc9110#section-8.6)). Fiber's own server writes the length of the body it sends over a stored one; the adaptor copied it, and `net/http` takes the field at its word. A response the proxy middleware read and `compress` then encoded went out with the upstream's `Content-Length` and the shorter encoded body, which the client read as cut off when `net/http` closed the connection, and a body that a later middleware made longer than the `Content-Length` a handler had set was not written at all. A stored length is now set to that of the body written. It is kept for a `HEAD` request answered without a body, a `304 Not Modified` and a streamed response, and a response that stores none is framed by `net/http` as before.

| Payload Size | Metric         | V2           | V3          | Percent Change |
| ------------ | -------------- | ------------ | ----------- | -------------- |
| 100KB        | Execution Time | 1056 ns/op   | 588.6 ns/op | -44.25%        |
|              | Memory Usage   | 2644 B/op    | 254 B/op    | -90.39%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |
| 500KB        | Execution Time | 1061 ns/op   | 562.9 ns/op | -46.94%        |
|              | Memory Usage   | 2644 B/op    | 248 B/op    | -90.62%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |
| 1MB          | Execution Time | 1080 ns/op   | 629.7 ns/op | -41.68%        |
|              | Memory Usage   | 2646 B/op    | 267 B/op    | -89.91%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |
| 5MB          | Execution Time | 1093 ns/op   | 540.3 ns/op | -50.58%        |
|              | Memory Usage   | 2654 B/op    | 254 B/op    | -90.43%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |
| 10MB         | Execution Time | 1044 ns/op   | 533.1 ns/op | -48.94%        |
|              | Memory Usage   | 2665 B/op    | 258 B/op    | -90.32%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |
| 25MB         | Execution Time | 1069 ns/op   | 540.7 ns/op | -49.42%        |
|              | Memory Usage   | 2706 B/op    | 289 B/op    | -89.32%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |
| 50MB         | Execution Time | 1137 ns/op   | 554.6 ns/op | -51.21%        |
|              | Memory Usage   | 2734 B/op    | 298 B/op    | -89.10%        |
|              | Allocations    | 16 allocs/op | 5 allocs/op | -68.75%        |

### BasicAuth

The BasicAuth middleware now validates the `Authorization` header more rigorously and sets security-focused response headers. Passwords must be provided in **hashed** form (e.g. SHA-256 or bcrypt) rather than plaintext. The default challenge includes the `charset="UTF-8"` parameter and disables caching. Responses also set a `Vary: Authorization` header to prevent caching based on credentials. Passwords are no longer stored in the request context. A `Charset` option controls the value used in the challenge header. A request that carries the `Authorization` field on more than one line is refused with `400 Bad Request`: the field is defined as a single value, and reading either line would let the other decide what the request means. The scheme and the credentials may be separated by more than one space, as RFC 9110 Section 11.4 allows.
A new `HeaderLimit` option restricts the maximum length of the `Authorization` header (default: `8192` bytes).
The `Authorizer` function now receives the current `fiber.Ctx` as a third argument, so credential checks can use the request context.
Custom `Unauthorized` and `BadRequest` handlers run with the `401` or `400` status already set, and `Unauthorized` also with the challenge, `Cache-Control: no-store` and `Vary: Authorization`, so one that only writes a body, such as `c.SendFile`, no longer answers a refused request with `200`. A browser shows its login prompt for that challenge; a handler that answers script requests without it deletes it with `c.Response().Header.Del(fiber.HeaderWWWAuthenticate)`.

The refusals of BasicAuth, KeyAuth, IPFilter and Limiter and the errors of `c.Range`, returned by the handler or answered with a `416`, no longer carry a `Cache-Control` or another field set ahead of them that lets a shared cache store the response: the cache would send the refusal of one client to all. See [Refusals and Shared Caches](./guide/error-handling.md#refusals-and-shared-caches).

### Cache

The caching middleware has a new Cache Invalidator option, which lets you define custom conditions for invalidating cache entries.

`CacheInvalidator` is called before the cache takes its lock, so a slow one stalls no other request; it can therefore be running for several requests at once, and one that keeps state of its own has to guard it. It is not asked about an entry the request or the entry's own lifetime has already ruled out.

The middleware now emits `Cache-Control` headers by default via the new `DisableCacheControl` flag, increases the default `Expiration` from `1 minute` to `5 minutes`, and applies a new `MaxBytes` limit of `1 MB` (previously unlimited). A `Config` that leaves `MaxBytes` unset gets that limit too: it used to store without one, so any client could fill the memory by asking for URLs it made up, and a large file sent as a stream was read into memory once for every query it was asked under. Set the new `DisableMaxBytes` to store without a limit. This changes a `Config` written for an earlier v3 release that sets `MaxBytes: 0` to mean no limit, as the migration guide used to suggest: zero cannot tell a field left unset from one set to it, so such a `Config` now gets the 1 MB limit, silently, until `MaxBytes: 0` is replaced with `DisableMaxBytes: true`. A streamed response is not read into memory to measure it: one that declares more than `MaxBytes`, or no length, is passed on as a stream and not stored. That includes a file served behind `compress.New()` registered after `cache.New()`, which `compress` encodes as it is sent and which used to be cached: register `compress.New()` first, or serve the files with `static.Config{Compress: true}`, to keep caching it. A stream of known length that ends early, fails or runs past that length is not stored either; it used to be read to its end and stored, with a read error as its body. The limit also holds while misses are stored concurrently, and a response that does not fit beside the ones still being stored is served uncached (`X-Cache: unreachable`) instead of failing with `500`. So is a response whose key another request is still writing to an external `Storage`: two overlapping writes of a key could leave the larger response counted at the size of the smaller. Of the requests that ask for a fresh response (`no-cache` or `max-age=0`) or for which `CacheInvalidator` returned `true`, the newest waits for that write and replaces the entry. `MaxBytes` counts each entry's key and the headers it stores, with 48 bytes of bookkeeping for each header line in the default in-memory store, along with its body, and the number of entries is limited along with it, to `MaxBytes / 256` but no fewer than 1024, so a flood of URLs with a short or empty body, such as a `204` or a redirect, evicts the entries closest to expiring instead of piling up, and the Vary manifest of a URL is deleted by the next stored response once no entry stored under it is left.

The middleware also caches `308 Permanent Redirect` responses and honors the request directives `max-age`, `min-fresh`, `max-stale` and `only-if-cached`, as well as `Pragma: no-cache`. A request that sends `no-store` beside `only-if-cached` is served the stored response or answered `504`, as `no-store` forbids storing and not serving. A request whose method `Methods` does not name finds nothing stored, so it is answered `504` for `only-if-cached` too; its handler used to run, a write included. An empty `Methods`, which turns caching off, still passes every request on. A hit served stale carries a `Warning` header; an entry that holds one client's response (keyed or varied by a cookie or credential) is not served stale unless `AllowStaleCredentialResponses` is set, and one that `CacheInvalidator` has invalidated never is. Nor is an entry stored from a response with `s-maxage`, which a shared cache must not reuse once it is stale, as with `must-revalidate` and `proxy-revalidate` ([RFC 9111, Section 5.2.2.10](https://www.rfc-editor.org/rfc/rfc9111#section-5.2.2.10)); `max-stale` used to bring such an entry back. See [Request directives](./middleware/cache.md#request-directives).

Cache hits replay the stored `Vary` header even when `StoreResponseHeaders` is off, and a hit on an entry keyed by a cookie or credential (`Vary: Cookie`, `KeyCookies`, `KeyCredentialHeaders`, or `KeyHeaders` naming `Cookie`, `Authorization` or another header that carries a credential) is sent with `Cache-Control: private` rather than `public`, so a shared cache in front of the app does not store one user's response for the next. So is a hit that middleware in front of this one set a cookie on, and what such middleware names in `Vary` is no longer replaced by the stored `Vary`. Behind a trusted proxy, a hit that is given a `Cache-Control` also names `X-Forwarded-Host` and `X-Forwarded-Proto` in `Vary`, and `X-Forwarded-Protocol`, `X-Forwarded-Ssl` and `X-Url-Scheme` unless `X-Forwarded-Proto` names a scheme, as the key takes the host and the scheme from them. A `CDN-Cache-Control`, `Surrogate-Control` or `X-Accel-Expires` that keeps a cache in front of the app from storing the response is now sent on hits without `StoreResponseHeaders` too, unless middleware in front of this one wrote it, which writes it on a hit itself.

A response is stored under the request headers its own `Vary` names, also when other responses of the same URL name a different list, so a page sent with `Vary: Cookie` is served only to requests with the same `Cookie`. The values are the ones the request carried when it reached the cache, and a response is stored only if the headers it varies on reach the handler as they came. A response that varies on a header middleware registered after the cache added, rewrote or removed, as `encryptcookie` does with the cookies it decrypts or drops, is not stored and is sent with `X-Cache: unreachable`: its key holds the value the client sent, which any client sending the same one, a placeholder the middleware overwrote with its session's included, would have been served the page for. Register the cache behind such middleware, and have a response derived from another input vary on the input the client sends, such as `Cookie`. The key version moves with this rule, so every cache starts cold after the upgrade: an entry stored under the old rule is served, on an external `Storage` that outlives the upgrade, to any client sending the value its key holds, so the earlier entries are not read. They expire on their own, or a shared store can drop them by their key prefix (`v6|`).

A response whose session save stored nothing and so sent no cookie, for example because another request ended the session while it ran, is not stored either, as one that sets a cookie is not.

A response to a request with `Authorization` is no longer stored on the strength of `proxy-revalidate`. A shared cache may store the response to such a request only when it carries `public`, `s-maxage` or `must-revalidate` ([RFC 9111, Section 3.5](https://www.rfc-editor.org/rfc/rfc9111#section-3.5)), and `proxy-revalidate` on its own does not make a response cacheable ([Section 5.2.2.8](https://www.rfc-editor.org/rfc/rfc9111#section-5.2.2.8)): it says what a shared cache does with the response once it is stale. A response sent with `proxy-revalidate, max-age=60` used to be stored and served for a minute to the requests with that credential, without the handler seeing them; it now reports `unreachable`. Add one of the three directives to keep storing it.

A request the server refused while reading it, such as one over `BodyLimit`, is neither served from the cache nor stored: its route never ran. With `QUERY` in `Methods`, the default key includes `Content-Type`, `Content-Encoding`, `Content-Language` and `Content-Location` besides the body. With `StreamRequestBody`, a request whose body fails to arrive bypasses the cache, and the handler gets the error of the read; the text of that error used to become the body. With an external `Storage`, a response past the size limits an entry is decoded under is not stored (`X-Cache: unreachable`) instead of making every later lookup of its key fail with `500`.

Credential headers named in `KeyHeaders` (`Cookie`, `Authorization`, `Proxy-Authorization`, `X-API-Key`, `X-Auth-Token`, `X-Access-Token` or a header named in `KeyCredentialHeaders`) and the values of the cookies named in `KeyCookies` are hashed in the cache key, so a key listing of an external `Storage` no longer shows them, and the key version moves with that change: every cache starts cold after the upgrade, whatever its config, since the entries of the earlier version are not read. With an external `Storage` they expire on their own, or a shared store can drop them by the earlier version's key prefix (`v4|`). The body an external `Storage` keeps beside an entry, and the entry's `Vary` manifest, now have keys of their own (`v10|body|...` and `v10|manifest|...`) instead of the entry key plus a suffix, which a request could spell to overwrite the body of another entry. A custom `KeyGenerator`'s key is stored with `\`, `|` and `:` escaped as `\\`, `\p` and `\c`, so client text it copies cannot spell the key of another entry's `Vary` variant.

The default key holds the query string as sent, no longer parsed and sorted, since `Bind` and a proxied upstream read `?doc[]=a&doc=b`, `?doc=b&doc[]=a` and `?id=7&` as other requests than `?id=7`; `?a=1&b=2` and `?b=2&a=1` are now two entries. `KeyCookies` keys every occurrence of a cookie name in any letter case, as `Bind` reads them, not only the first exact one. A response keyed by the cookies (`KeyCookies`, `KeyHeaders` naming `Cookie`, or `Vary: Cookie`) is not stored for a request carrying a cookie value with a quote or a backslash, which fasthttp drops from the cookies it parses while the `Cookie` field still shows it, nor for one whose `Cookie` field is folded over several lines. With `KeyCookies`, neither is one for a request with a cookie that has no `=`, or a space or a tab in its name or value, or with more than 3000 cookies, which a `net/http` handler or an upstream may read in another way than the key does. With an external `Storage`, the body of an entry starts with the entry's generation, so concurrent stores of one key can no longer leave the body of one response beside the headers of another, and a bodiless response that replaces a stored page is no longer served around the old body. With `StoreResponseHeaders`, a header that middleware registered before the cache wrote, such as the `requestid` ID, is no longer stored unless something behind the cache changed it, so a hit keeps the value written for its own request instead of the one of the request that filled the entry. A request that lists a header other than a hop-by-hop one in `Connection`, and a `GET` or `HEAD` that sends `Content-Encoding`, can still be served the entry their key selects, but what the handler answers them is neither stored nor allowed to replace or end an entry (`unreachable`). Nor is the response of a request whose handler closes the connection with `c.Drop()` or hijacks it: the empty `200` left on the context no longer replaces a stored page. A response that the idempotency middleware behind the cache replays is not stored either, as it answers an earlier request, which may have had another query or body.

The caching middleware no longer caches status codes that the [HTTP standards](https://datatracker.ietf.org/doc/html/rfc7231#section-6.1) define as non-cacheable.
Cached responses now include an RFC-compliant Age header, which says how long the response has been stored in the cache since it was generated.

The `Age` of a hit is the age the response arrived with plus the time it has spent in the cache ([RFC 9111, Section 4.2.3](https://www.rfc-editor.org/rfc/rfc9111#section-4.2.3)), now also on an entry whose lifetime comes from `Expires`. Such a hit used to report the larger of the two: a response stored with `Age: 120` still read `Age: 120` three seconds later, and one stored with `Age: 2` read `Age: 3`, where they now read `123` and `5`. A request's `max-age` is compared with that age, so it turns down such an entry sooner. The lifetime is unchanged: a date given by `Expires` is still not shortened by the `Age` the response arrives with.

An `Age` that arrives as a list, such as `Age: 10, 20`, now counts by its first member, as a cache should read it ([RFC 9111, Section 5.1](https://www.rfc-editor.org/rfc/rfc9111#section-5.1)). It used to be discarded whole, so the response was stored as if it had just been generated: it was served that much longer than its lifetime allows, a response with no lifetime left was stored all the same, and a hit reported an `Age` that many seconds too low.

The time the handler or its upstream took to answer now counts toward an `Age` the response arrives with ([RFC 9111, Section 4.2.3](https://www.rfc-editor.org/rfc/rfc9111#section-4.2.3)). An `Expires` is measured from the response's `Date` when that lies ahead of the server's clock ([Section 4.2.1](https://www.rfc-editor.org/rfc/rfc9111#section-4.2.1)), and an empty one counts as already expired, as any other invalid date does ([Section 5.3](https://www.rfc-editor.org/rfc/rfc9111#section-5.3)). Such responses used to be served past their lifetime. A hit on a stored `405` now carries its `Allow` without `StoreResponseHeaders` too.

A handler's `304` for a stored response now ends the entry when its `Cache-Control` or `Expires` is not the stored one ([RFC 9111, Section 4.3.4](https://www.rfc-editor.org/rfc/rfc9111#section-4.3.4)). A client that revalidated with `Cache-Control: max-age=0` could be told `no-cache` while the next one was still served the entry under its old `max-age`.

Cache keys are now redacted in logs and error messages by default, and a `DisableValueRedaction` boolean (default `false`) lets you opt out when you need the raw value for troubleshooting.

A cache hit now answers the validators of the request: a `GET` or `HEAD` that would be served a stored `200` gets `304 Not Modified` without content when its `If-None-Match` names the stored `ETag`, compared weakly, or is `*`, and, when it sends no `If-None-Match`, when its `If-Modified-Since` is no earlier than the stored `Last-Modified` ([RFC 9111, Section 4.3.2](https://www.rfc-editor.org/rfc/rfc9111#section-4.3.2) and [RFC 9110, Section 13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)). A hit used to send the whole response whatever the client said it held, unless `etag.New()` in front of the cache compared a tag of its own making: an `ETag` the handler set, or one `etag.New()` behind the cache added, was stored and sent back but never compared. The `304` carries the header fields of the hit except `Content-Length`, and the stored body is not copied for it. `Last-Modified` is stored only with `StoreResponseHeaders`, so `If-Modified-Since` is answered only with it. A request with an `If-Match` that `etag.New()` in front of the cache judges is sent the stored `200`, and that middleware answers its other validators once the `If-Match` holds. A stored response `etag.New()` does not tag, one without content, an event stream or one with an `ETag` of its own, is answered as without that middleware, its `If-Match` left alone. See [Conditional requests](./middleware/cache.md#conditional-requests).

A cache hit now sends a copy of the stored body. It used to send the stored bytes themselves, so a middleware in front of the cache that edited the response body in place, to mask or rewrite part of it, edited what every later hit was sent. The copy is made on every hit, which costs time and memory in proportion to the body, about a microsecond for 30 KiB.

A cache hit now carries the headers by which the stored response restricted what a client does with its body, whether or not `StoreResponseHeaders` is set: `Content-Disposition`, `Content-Security-Policy`, `X-Frame-Options`, `X-Content-Type-Options`, `Strict-Transport-Security` and the other fields [helmet](./middleware/helmet.md) sets (see [Headers that restrict the body](./middleware/cache.md#headers-that-restrict-the-body)). A hit used to come without them, so a download sent with `Content-Disposition: attachment` was rendered in the page's origin, and a page lost the policy a handler or `helmet` registered behind the cache had given it, for as long as it stayed cached. A hit sends the ones the response was stored with in place of any that a middleware in front of the cache sets for the request, so such a middleware that sets one by a request header the key does not hold has to name that header in `Vary`. A response whose `Connection` names a field the entry keeps apart from its other headers, such as `Content-Type`, `Content-Encoding` or `Vary`, or one of these headers, is not stored, as the hop-by-hop field could not be left out of the replay.

A request that is not safe, such as a `PUT`, a `POST` or a `DELETE`, now ends the responses stored for its path once the app answers it with a `2xx` or `3xx` status, as RFC 9111 §4.4 requires of a cache. One whose handler calls `c.Drop()` gets no answer and ends nothing. A `GET` used to be served what the path held before the write until its entry expired. Every entry of the host and path is ended, whatever its query string, method or `Vary` variant, the path taken without regard to case or trailing slashes, as the router takes it by default and so even under `CaseSensitive` or `StrictRouting`, and the host without its port; a method named in `Methods` is treated as a read and ends nothing, and so is a request `Next` returns `true` for. Other resources the write changes are for `CacheInvalidator`, and another instance sharing a `Storage` is not told. See [Writes end stored responses](./middleware/cache.md#writes-end-stored-responses).

A cache hit that is given `Cache-Control: public, max-age=…` (or `private`) by the middleware now names, in its `Vary`, the request headers the key tells entries apart by: `Accept`, `Accept-Encoding` and `Accept-Language` by default, the `KeyHeaders` you set, `Cookie` for `KeyCookies`, the `KeyCredentialHeaders`, and `Content-Encoding`, `Content-Type`, `Content-Language` and `Content-Location` for a request whose body the key holds. The hit of a request that carries a body is sent `private`, as no `Vary` can name the body, unless it is a `QUERY`. The hit used to grant a cache in front of the app the right to store it for the URL without saying what the page depended on, so that cache sent one client's language, format or tenant to every other. See [Per-user entries and a cache in front of the app](./middleware/cache.md#per-user-entries-and-a-cache-in-front-of-the-app).

When `MaxBytes` is reached, an entry a write ended is evicted first, as no request can be served it, and then an entry that has expired, kept only for `max-stale`, before any that is fresh. Among the fresh ones, an entry's lifetime counts as no more than `Expiration` from when it was stored for the order entries are evicted in, and entries that expire together go in the order they were stored. Entries were evicted soonest-to-expire first by their own lifetime, so a burst of requests for a route with a long `max-age` under distinct query strings filled the cache with entries that went last, for as long as they lived, and the entries stored after them evicted one another. See [`MaxBytes`](./middleware/cache.md#config).

A `Storage` that returns an error no longer fails the request: the handler answers it, the failure is logged as a warning, and `X-Cache` reads `unreachable` when the response was neither served from the cache nor stored. The request used to end in the app's error handler, by default a `500` with the storage's error as its body, so an outage of the store was an outage of every route behind the cache. An entry the `Storage` holds that cannot be decoded is a miss that the next stored response replaces. A request whose context has ended, as that of one `timeout.New` gave up on, gets the `Storage`'s error back rather than the handler. `Cache-Control: only-if-cached` is answered `504` in all of these cases, and now also when the entry found for it is dropped as expired or for want of its body, which used to send the request on to the handler. See [A Storage that fails](./middleware/cache.md#a-storage-that-fails).

`Next` now skips the cache for a request it returns `true` for, as it does in the other middleware. It used to be asked only before a response was stored, so such a request was still served what another request had stored: with a `Next` that skips requests without a credential, a request without one was served the stored response of a request that had it. It is asked before the lookup and again before the response is stored. The first time the handler has not run, so the response is the empty one a request starts with and `c.Route()` is the route the cache is registered on: a `Next` that decides by the response or the route has to return `false` for that, or no request reaches the cache.

The default cache key strategy was also hardened. Instead of path-only behavior, keys now use structured request dimensions: method partitioning, scheme and host, path, the query string as sent, and selected representation headers (`Accept`, `Accept-Encoding`, `Accept-Language`). This avoids collisions such as `/items?id=1` vs `/items?id=2`, or the same path on two hosts served by one app, while keeping key generation deterministic. New config fields were added for explicit control: `DisableQueryKeys`, `KeyHeaders`, `KeyCookies`, and `DisableVaryHeaders`.

That key holds the request target as it was sent: the query, as above, so a response echoing a `"` or `<` sent raw is no longer served to the browser that asks for the same query with those escaped, and the rest of the target, which was not in the key at all: `/a/../page`, `/%70age`, `http://example.com/page`, `/page?` and `/page#top` shared the entry of `/page`, so an echo of markup written into a segment that `..` removes, or behind a `#`, was served to every client asking for the page. Each of them now keeps an entry of its own, and so does a path or a query that middleware registered before the cache rewrote. The key version moves with these changes, so every cache starts cold after the upgrade. With an external `Storage` the earlier entries expire on their own, or a shared store can drop them by their key prefix, any version before `v10|`.

Cache handling is limited to `GET` and `HEAD` requests by default, configurable via the `Methods` field. The default cache key holds the body of a request that carries one, with its `Content-Type`, `Content-Encoding`, `Content-Language` and `Content-Location`: the body of a `QUERY` was the only one it held, so with `POST` added to `Methods` every body posted to a URL was answered with the response to the first. A request other than a `GET` or `HEAD` that names a `Content-Encoding` without a body is keyed the same way, since `c.Body()` answers by it either way, and for one it cannot undo, such as `compress`, writes a cacheable `501` into the response: a request that sent it replaced the response every other request for the URL was served. A `multipart/form-data` request whose form fasthttp parses while reading it, as it does by default, passes the cache by (`X-Cache: unreachable`), since fasthttp keeps no copy of its body and `c.Body()` writes one from the parsed form in another field order each time.

:::note
The deprecated `Store` and `Key` options have been removed in v3. Use `Storage` and `KeyGenerator` instead.
:::

### Combine

The new [combine middleware](./middleware/combine.md) accepts any of several authentication methods on a route, or requires all of them. `combine.Any(apiKey, jwt)` accepts either one, and `combine.Any(apiKey, combine.All(jwt, isAdmin))` accepts an API key or the JWT of an administrator. It works with the middleware you already use, since a handler lets a request through by calling `c.Next()`. When a method refuses the request, its changes to the response, the `Locals` and the context are undone before the next one runs. If every method refuses, the client gets the answer of the last one, with the `WWW-Authenticate` challenges of all of them.

The [OpenAPI](./middleware/openapi.md#recognized-middleware) middleware documents each way through a group as a separate security requirement.

### ResponseTime

A new response time middleware measures how long each request takes to process and adds the duration to the response headers.
By default it writes the elapsed time to `X-Response-Time`, and you can change the header name. A `Next` hook lets you skip
endpoints such as health checks.

The value is a Go duration string that `time.ParseDuration` reads back, with microseconds written `us`: `4.959us`. The
middleware used to send what `time.Duration.String` returns, `4.959µs`, and the micro sign is not ASCII, which a field
value should be limited to ([RFC 9110, Section 5.5](https://www.rfc-editor.org/rfc/rfc9110#section-5.5)); a client that
reads header bytes as Latin-1 showed `4.959Âµs`. Every other duration is sent as before.

### CORS

The CORS middleware has new and updated fields.

#### New Struct Fields

- `Config.AllowPrivateNetwork`: A new boolean that controls whether private networks are allowed, from the [Private Network Access (PNA)](https://wicg.github.io/private-network-access/) specification of the [Web Incubator Community Group (WICG)](https://wicg.io/). When set to `true`, the CORS middleware allows CORS preflight requests from private networks and responds with the `Access-Control-Allow-Private-Network: true` header. This can help in development environments or specific use cases, but enable it with caution, since it can carry security risks.

#### Updated Struct Fields

Several fields changed from a single string of comma-separated values to a slice, so each value is declared on its own:

- `Config.AllowOrigins`: Now accepts a slice of strings, each representing an allowed origin.
- `Config.AllowMethods`: Now accepts a slice of strings, each representing an allowed method.
- `Config.AllowHeaders`: Now accepts a slice of strings, each representing an allowed header.
- `Config.ExposeHeaders`: Now accepts a slice of strings, each representing an exposed header.

The panic for an invalid `AllowOrigins` entry also redacts the origin by default, and a `DisableValueRedaction` flag (default `false`) lets you reveal it when necessary.

When all origins are allowed (the default), `Access-Control-Allow-Origin: *` is also sent on responses to requests without `Origin`, `OPTIONS` excepted, so a cache in front of the middleware cannot hand a response without it to a cross-origin request.

An IPv6 host in `AllowOrigins` is written in the form browsers send in `Origin`, so `http://[0:0:0:0:0:0:0:1]:3000` matches `Origin: http://[::1]:3000`.

A host outside ASCII in `AllowOrigins` is converted to the Punycode form that an `Origin` carries, which is always ASCII ([RFC 6454, Section 7.3](https://www.rfc-editor.org/rfc/rfc6454#section-7.3)): `https://münchen.example` and `https://*.bücher.example` now match `Origin: https://xn--mnchen-3ya.example` and `Origin: https://shop.xn--bcher-kva.example`. Such an entry used to be accepted and to match no browser, while an `Origin` sent in UTF-8, which no browser sends, matched it and was echoed in `Access-Control-Allow-Origin` with its non-ASCII bytes; that value no longer matches.

An entry with a port but no host, such as `https://*.:8443`, is invalid like one without either, so `cors.New` panics for it, `csrf.New` does for one in `TrustedOrigins`, and `fiber.NewOriginList` returns an error. It matched every host written with a final dot.

### Compression

- Added support for `zstd` compression alongside `gzip`, `deflate`, and `brotli`.
- A strong `ETag` on a response the middleware compresses now becomes a weak one (`W/`), since it names the unencoded bytes; `If-None-Match` still matches it. Register `etag.New()` before `compress.New()` for a tag of the encoded content.
- Compression is bypassed for responses that already specify `Content-Encoding`, for range requests or `206` statuses, and when either side sends `Cache-Control: no-transform`.
- `HEAD` requests still negotiate compression so `Content-Encoding`, `Content-Length`, `ETag`, and `Vary` match a corresponding `GET`, but the body is omitted. This holds for a `HEAD` of a file (`SendFile`, `static`) as well: with an acceptable `Accept-Encoding` it no longer reports the file's size in `Content-Length`, since the `GET` streams the encoded file without one. A `HEAD` or `304` from an upstream or a `net/http` handler no longer carries the `Content-Length` of the unencoded content either.
- A `Range` whose `If-Range` holds a date is now ignored behind the middleware for a file of a type it compresses, and the whole file is sent, since the date does not tell the compressed file from the stored one. A `net/http` handler and an upstream of the proxy middleware are given no such `Range`, whatever they serve. To let clients resume such a download when it was not compressed, set a strong `ETag`.
- `Content-Digest` and `Repr-Digest` are dropped from a response the middleware compresses, since they are digests of the unencoded bytes.
- `Vary: Accept-Encoding` is merged into responses even when compression is skipped, preventing caches from mixing encoded and unencoded variants.
- A `text/event-stream` response is not compressed: fasthttp holds a stream's encoder until the stream ends, megabytes for `zstd`, and an event stream ends only once the client is noticed gone.
- A file of at most 1 MiB is encoded at once, so that it holds no encoder while the client reads it.
- Decoding compressed request bodies now enforces the app `BodyLimit` through fasthttp `WithLimit` helpers, including when the compression middleware is active.
- Multipart form parsing now enforces the app `BodyLimit` by using fasthttp `MultipartFormWithLimit`.

### CSRF

The `Expiration` field in the CSRF middleware configuration has been renamed to `IdleTimeout` to better describe its functionality, and its default value has been reduced from 1 hour to 30 minutes.

CSRF now redacts tokens and storage keys by default and exposes a `DisableValueRedaction` toggle (default `false`) if you must surface those values in diagnostics.

A `CookieName`, `CookieDomain` or `CookiePath` that makes an invalid cookie, such as `CookieDomain: "localhost:3000"`, now panics at startup. Before, the cookie was never set and every unsafe request was answered with a 403.

With a `Storage`, a token is stored under `csrf:<token>`, so a token sent by a client cannot read, extend or delete an entry another middleware keeps in the same storage. Tokens stored by an earlier version are not found after the upgrade: an unsafe request that still carries one is rejected, and the next safe request receives a new token.

`csrf.New` now panics for a `CookieSameSite` other than `Disabled`, `Lax`, `Strict` or `None` (letter case does not matter). A misspelled value such as `Strct` used to be sent as `Lax`, weaker than the `Strict` that was meant. An app with such a value used to start and now stops at startup.

The CSRF middleware now validates the [`Sec-Fetch-Site`](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Sec-Fetch-Site) header for unsafe HTTP methods. When present, requests with invalid `Sec-Fetch-Site` values (not one of "same-origin", "none", "same-site", or "cross-site") are rejected with `ErrFetchSiteInvalid`. Valid or absent headers proceed to the standard origin and token validation checks, so malformed requests are caught early while legitimate cross-site traffic still works. An HTTPS request with `same-origin` needs no `Referer` when it has no `Origin` either, as a form of a page with `Referrer-Policy: no-referrer`, the default of the `helmet` middleware.

`csrf.NewCrossOriginProtection` adds a tokenless alternative that follows Go's [`net/http.CrossOriginProtection`](https://pkg.go.dev/net/http#CrossOriginProtection). It rejects unsafe cross-origin browser requests by their `Sec-Fetch-Site` and `Origin` headers and needs no cookie, token, or storage. See [Cross-Origin Protection Without Tokens](./middleware/csrf.md#cross-origin-protection-without-tokens) for the rules and the differences from `net/http`.

An IPv6 host matches in any spelling, in `TrustedOrigins`, in the `Origin` and `Referer` comparison with the request, and in `Redirect().Back()`: `http://[::1]:3000` matches `Host: [0:0:0:0:0:0:0:1]:3000`.

A host outside ASCII in `TrustedOrigins`, of `csrf.New` and of `csrf.NewCrossOriginProtection`, is converted to the Punycode form that `Origin` and `Referer` carry: `https://münchen.example` trusts `Origin: https://xn--mnchen-3ya.example`, which it never matched before.

An `Origin` or `Referer` without a host, such as `https://:443`, no longer matches a request whose `Host` is missing or names only a port.

### Idempotency

A request whose handler closes the connection with `c.Drop()`, or hijacks it, is no longer stored as the empty `200` left on the context, so the retry with its key runs the handler. That includes a hijack fasthttp sent the response before, since what the hijack handler writes after it is not part of that response.

Unchanged response header lines from middleware registered before idempotency are no longer stored. CORS and request ID middleware registered there produce fresh values on each request without cached copies being appended. Headers added or changed downstream still replay, including those from route-level CORS. One that replaced or deleted a value of earlier middleware is replayed as the handler left it, except for `Vary` and the cookies: a route-level CORS policy is no longer replayed together with the app-wide one. Existing cache entries keep their previously stored headers until expiration; this change does not invalidate idempotency keys. See [Behavior](./middleware/idempotency.md#behavior) for middleware ordering.

Idempotency middleware now redacts keys by default and has a `DisableValueRedaction` configuration flag (default `false`) to expose them when debugging.

A streamed response that declares no length (`SendStreamWriter`, or `SendStream` without a size) is sent as it is produced and no longer read to its end to store it, so a retry with its key runs the handler again. A stream of known length is stored only when it is no longer than 1 MiB and delivers that length without an error; a failed read used to be stored as its body. A request the server refused while reading it, such as one over `BodyLimit`, is not stored either, so the retry with its key reaches the handler instead of an empty `413`.

A response with more than 1024 header names, or more than 1024 lines of one header, is now replayed like any other. It used to be stored in an entry that could not be read back, so every retry with its key got a `500`. Entries stored that way are replayed too.

A key now belongs to the method, host and path of the request that stored it. Sent with another method, to another host or on another path, on a request the middleware applies to, it is refused with `ErrReusedIdempotencyKey` (`422 Unprocessable Content`) and that route's handler does not run; before, it got the response of the first request, whatever the route. A request that `Next` skips, such as a `GET` by default, still runs as it would without the key. The path is `c.Path()` as the middleware is reached, the path the request is routed by, with an escaped letter or a dot segment resolved; a trailing slash or another letter case still makes another path. The host is `c.Hostname()` as an `app.Domain` route compares it, so its letter case, a trailing dot and the port make no other host, and a retry sent to another hostname of the same service is refused. There is no option to turn this off, and responses already in the storage are replayed as before until they expire. `Fingerprint` still decides whether another query or body is refused.

Whoever sends a stored key with that method, host and path receives the response stored for it, whatever the user. The new `KeyScope` function returns the scope a key belongs to, such as the ID of the authenticated user, and a response is then stored, replayed and locked per scope and key. `Set-Cookie` and `Set-Cookie2` are no longer stored, and an entry that holds one is replayed without it, unless `KeepResponseHeaders` names the header; a replay no longer hands the cookie of the first client to the next one, while a session or token carried in another response header is still replayed unless `KeepResponseHeaders` leaves it out or `KeyScope` scopes the key. Have clients draw keys from a cryptographically secure random source, as the default validator checks only the length. See [Behavior](./middleware/idempotency.md#behavior).

A response is stored under `idempotency:` followed by the key (or its digest with `KeyScope`), so a key sent by a client cannot read or overwrite an entry another middleware keeps in the same `Storage`. Responses an earlier version stored without the prefix are not replayed after the upgrade: a retry with such a key runs the handler again.

A request that reaches the middleware again with a key it holds the lock of, by `RestartRouting` or by a second registration, no longer waits for itself forever: it runs on, and the pass that took the lock stores the response. This holds for every idempotency middleware on the route, whatever its `Lock`, so a second registration with its own `Storage` stores nothing for a key the first one holds. `MemoryLock` lets at most 100 requests wait for one key and refuses the next with `ErrTooManyWaiters` (`409 Conflict`). The default storage has no size limit unless `MaxEntries` is set, so pass a bounded `Storage` in production or set `MaxEntries`, see [Bound the storage](./middleware/idempotency.md#behavior).

An idempotency key that fails `KeyHeaderValidate` now answers `400 Bad Request` with the default validator: `ErrInvalidIdempotencyKey` is a `*fiber.Error`. It was a plain error, which the default error handler answered with `500`. A validator of your own keeps its errors: wrap `ErrInvalidIdempotencyKey` for a `400`, or return a `*fiber.Error` for another status. Stored responses are not affected.

The key is read from `Idempotency-Key`, the header the [IETF draft](https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-idempotency-key-header-09) defines, and from `X-Idempotency-Key`, the previous default, when a request does not carry it, so existing clients keep their idempotency. A request carrying both with different keys is refused with `400`. A quoted value, as the draft writes it (`"8e03978e-…"`), is read as a Structured Field String, so a quoted UUID now passes the default validator instead of failing its length check; a bare value is read as before. A header repeated on several lines, or quoted but malformed, is refused with `400` where the first non-empty line used to be read, and so is a quoted empty value (`""`), whatever `KeyHeaderValidate` accepts. Responses stored under the prefix keep their storage keys: a bare key reaches the same entry as before the upgrade. A quoted key that a validator of your own accepted was stored with its quotes and now reaches the unquoted entry, so a retry of such a request after the upgrade runs the handler again.

A request that arrives while the first request with its key still runs is now refused at once with `409 Conflict` (`ErrRequestInProgress`), as the draft asks, instead of waiting for it: the default `Lock` is the new `ConflictLock`, and the retry receives the stored response. `Lock: idempotency.NewMemoryLock()` keeps the waiting. A `*fiber.Error` that a `Locker` returns now reaches the error handler as it is, without the `failed to lock:` prefix. Stored responses are not affected.

The new `Fingerprint` option returns the bytes that identify a request's payload, such as its body. A SHA-256 digest of them, the method and the path and query as the handler sees them is stored with the response, and a request with the same key whose digest differs is refused with `422 Unprocessable Content` (`ErrReusedIdempotencyKey`), as the draft asks, instead of getting the response stored for another request. Only the digest is stored. A response stored under the prefix before the upgrade has no digest and is replayed as before. With `StreamRequestBody`, the middleware reads a streamed body within `BodyLimit` before it calls `Fingerprint` and answers a larger one with `413`, since `c.Request().Body()` reads a stream to its end whatever its size.

The new `RequireKey` option refuses a request the middleware applies to that carries no key with `400 Bad Request` (`ErrMissingIdempotencyKey`), as the draft asks of an operation documented to require the header. The four errors the middleware answers with, `ErrInvalidIdempotencyKey`, `ErrMissingIdempotencyKey`, `ErrRequestInProgress` and `ErrReusedIdempotencyKey`, are `*fiber.Error` values an `ErrorHandler` can match with `errors.Is` to answer with problem details; `ErrInvalidIdempotencyKey` arrives wrapped with the reason.

A request the server refused while reading it, such as one over `BodyLimit`, ends at the middleware when it carries a key or `RequireKey` is set, and keeps the server's refusal. A handler registered with `Use` behind it used to run without the key having been checked.

The new `ReplayHeader` option names a header, such as `Idempotent-Replayed`, that a replayed response carries with the value `true`, so a client can tell it from a first answer without a middleware of its own reading `IsFromCache`.

With a list in `KeepResponseHeaders`, a replay now also carries the headers RFC 9110 requires with the stored body or status: `Content-Encoding`, `Content-Range`, `WWW-Authenticate`, `Proxy-Authenticate`, `Allow`, `Upgrade` and `Connection`. Before, a list that did not name `Content-Encoding` had a compressed body replayed without it, which the client could not decode.

The new `MaxEntries` option bounds the default in-memory storage to that many responses, dropping the one stored longest ago to make room for another, so a client sending many new keys can no longer grow it without limit; a retry with a dropped key runs the handler again. It panics when set together with `Storage`, which bounds itself.

### Deprecation

A new deprecation middleware marks routes as deprecated. It sends the `Deprecation` header ([RFC 9745](https://www.rfc-editor.org/rfc/rfc9745)), the `Sunset` header ([RFC 8594](https://www.rfc-editor.org/rfc/rfc8594)), or both, and can add `Link` relations to the deprecation and sunset documentation, also on their own to publish a policy. See the [deprecation middleware](./middleware/deprecation.md) docs. `New` now also panics on a link that [RFC 3986](https://www.rfc-editor.org/rfc/rfc3986) does not allow because it holds an IPv6 zone identifier, a second `#`, or `[` or `]` outside an IPv6 host. Percent-encode the brackets, as in `?filter%5Bv%5D=1`, and the second `#`.

### EarlyData

- **RFC 8470 §5.1 compliance (behavior change):** `ConfigDefault.IsEarlyData` now treats any `Early-Data` request header as early data, including `Early-Data: 0`, empty or other non-`"1"` values and repeated lines, instead of matching only `"1"`. `DefaultHeaderTrueValue` is deprecated accordingly. Deployments whose clients or proxies send `Early-Data: 0` can restore the previous exact-value check with a custom `IsEarlyData`. It reads only the first `Early-Data` line, so a request that repeats the header with `0` first is not treated as early data again:

  ```go
  app.Use(earlydata.New(earlydata.Config{
      IsEarlyData: func(c fiber.Ctx) bool {
          return c.Get(earlydata.DefaultHeaderName) == "1"
      },
  }))
  ```

### EncryptCookie

- Added support for specifying key length when using `encryptcookie.GenerateKey(length)`. Keys must be base64-encoded and may be 16, 24, or 32 bytes when decoded, supporting AES-128, AES-192, and AES-256 (default).
- Custom encryptor and decryptor callbacks now receive the cookie name. The default AES-GCM helpers bind it as additional authenticated data (AAD) so ciphertext cannot be replayed under a different cookie.
- Every `Set-Cookie` line of a response is encrypted, also when a name repeats or the line was written with `c.Add`, and only its value is replaced, so `Path`, `HttpOnly`, `Secure` and any other attribute are kept as written.
- The cookies of the response a recover middleware in front sends after a panic, and of the response `OnTimeout` of a timeout middleware behind `encryptcookie` writes, are encrypted as well. Cookies set after it returned, by a recover `PanicHandler` or the app's `ErrorHandler`, are not.
- Flash messages and old input of a redirect reach the handlers behind `encryptcookie`. They were lost, because Fiber read their cookie only before it was decrypted. A flash cookie that was never encrypted is dropped, like any other cookie.
- **Breaking change:** Custom encryptor/decryptor hooks now accept the cookie name as their first argument. Update overrides like:

  ```go
  // Before
  Encryptor func(value, key string) (string, error)
  Decryptor func(value, key string) (string, error)

  // After
  Encryptor func(name, value, key string) (string, error)
  Decryptor func(name, value, key string) (string, error)
  ```

### ETag

A streamed response that declares no length is sent without an `ETag` and no longer read to its end to hash it. A stream of known length is tagged only when it delivers that length without an error; a failed read used to be hashed and sent as the body of a `200` with an `ETag`, which `cache` or `idempotency` registered before it then stored.

A `GET` or `HEAD` that carries `If-Match` is answered `412 Precondition Failed`, with the `ETag` and no content, when it names entity tags; the field used to be ignored. The `412` goes out without the freshness the response was given, such as an `Expires` in the future and a `Cache-Control` that holds none of `no-store`, `no-cache` and `private` and gives shared caches freshness, since no cache keys on `If-Match` and a shared cache would store the refusal for every client. What keeps a cache from storing it stays. The comparison is strong and comes before `If-None-Match` ([RFC 9110, Section 13.1.1](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.1) and [Section 13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)): `*` holds for any response the middleware tags, a weak tag for none. Where the `If-Match` holds and the request carries no `If-None-Match`, a response whose `Last-Modified` is no later than its `If-Modified-Since` is answered `304`, since the file server and the cache behind the middleware send the whole response to have the tag made of it. A file it makes no tag of, as one without content or one that a compression middleware between them turns into a stream, is refused with `412` when its `If-Match` names tags, as `SendFile` and the static middleware refuse it without the etag middleware. Other methods pass through as before, since the handler has run by the time there is a tag to judge by.

Every tag the middleware makes is now weak (`W/"13-1831710635"` where it was `"13-1831710635"`). It is the length and a CRC-32 of the body, which two bodies can share, and [RFC 9110, Section 8.8.3](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.3) has a tag that is no strong validator marked as weak. `If-None-Match` compares weakly, so a client that holds the old tag still gets its `304`. `If-Match` compares strongly, so one that names a tag of the middleware is always refused with `412`, and only `If-Match: *` holds. `Config.Weak` has no effect any more and is deprecated, and an explicit `Weak: false` makes weak tags as well. For a strong tag, set an `ETag` of your own in the handler, which the middleware leaves alone. `Generate` returns the strong form as before; use `GenerateWeak` for the tag the middleware sends.

The response to a `PUT` no longer gets an `ETag` from the middleware. The tag was made of what the handler answered, while a client reads it as that of the representation it saved ([RFC 9110, Section 9.3.4](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.4)). An `ETag` the handler sets is sent as before.

The `304` and the `206` that `SendFile` and the static middleware send behind the etag middleware now carry the `ETag` their `200` does ([RFC 9110, Section 15.4.5](https://www.rfc-editor.org/rfc/rfc9110#section-15.4.5) and [Section 15.3.7](https://www.rfc-editor.org/rfc/rfc9110#section-15.3.7)). The tag is made of the whole file, so a `GET` answered with either now reads all of it: into memory for a `304`, as for a `200`, and in blocks that are not kept for a `206`. A `206` is given the tag only if the request carries `If-None-Match`, so that a client that fetches a large file in parts does not have all of it read for each. A `GET` for a file with a `Range` and an `If-None-Match` that names the tag is answered `304` instead of `206` ([Section 13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)). A cache hit behind the etag middleware that is answered `304` for `If-Modified-Since` or `If-None-Match: *` carries the `ETag` as well.

### Favicon

The favicon middleware now caps cached favicon assets with a configurable `MaxBytes` limit (default `1 MiB`) and uses a limited reader to guard against oversized files when loading from disk.
The limit covers an icon passed as `Data` too: an app whose `Data` is larger than 1 MiB has to raise `MaxBytes`, or `New` panics at startup.
A request the server refused while reading it, such as one over `BodyLimit`, gets its error response without the icon's `Cache-Control`, so a shared cache does not store the refusal as the icon.

An icon is served with its own media type instead of always `image/x-icon`: the type comes from `File`'s extension, the bytes of a raster image, or `URL`'s extension, whichever first names an image type, so `File: "./favicon.svg"` is served as `image/svg+xml`, which browsers need to render an SVG icon. An ICO icon is still served as `image/x-icon`. The new `ContentType` setting sets the type outright, for example for an SVG passed as `Data` at a URL with no image extension. See [Favicon](./middleware/favicon.md).

### EnvVar

The `ExcludeVars` field has been removed from the EnvVar middleware configuration. When upgrading, remove any references to this field and explicitly list the variables you wish to expose using `ExportVars`.

### ExpVar and Pprof

Both middlewares answer `GET` and `HEAD` only and refuse any other method with `405 Method Not Allowed`; they used to answer every method. `POST` still works for `/debug/pprof/symbol`, which `go tool pprof` uses. What they serve carries `Cache-Control: no-store`, so a cache in front no longer replays it, and a request the server refused while reading it, such as one over `BodyLimit`, no longer takes a profile or gets its headers.

### Filesystem

The filesystem middleware was removed to reduce confusion with the static middleware.
The static middleware now covers the functionality of both. Review the [static middleware](./middleware/static.md) docs or the [migration guide](#-migration-guide) for the updated usage.

### Healthcheck

The healthcheck middleware has been simplified into a single generic probe handler. No endpoints are registered automatically. Register the middleware on each route you need, and optionally supply a `Probe` function to determine the service's health. The conventional paths are `healthcheck.LivenessEndpoint` (`/livez`), `healthcheck.ReadinessEndpoint` (`/readyz`) and `healthcheck.StartupEndpoint` (`/startupz`). This approach lets you expose any number of health check routes.

Refer to the [healthcheck middleware migration guide](./middleware/healthcheck.md) or the [general migration guide](#-migration-guide) to review the changes.

### HostAuthorization

Over HTTP/2 and HTTP/3, a host that is not allowed is answered `421 Misdirected Request` by default, so that a browser which reused the connection of another host asks again on one of its own. HTTP/1.1 keeps `403 Forbidden`, and so does a request that [CORS](./middleware/cors.md) in front has let through.

IPv6 hosts are compared in their RFC 5952 Section 4 form, in requests and in `AllowedHosts` alike: `[0:0:0:0:0:0:0:1]` matches `[::1]`. `AllowedHostsFunc` receives that form too, so `[64:ff9b::192.0.2.33]` arrives as `64:ff9b::c000:221`. An IPv4-mapped entry such as `[::ffff:127.0.0.1]` admits `127.0.0.1`. A request host with brackets around anything but an IPv6 address, such as `[allowed.com]`, is refused, and so is one the middleware would have to convert to match it, which `app.Domain` would not match: an IPv4-mapped address in brackets, or a byte outside ASCII, such as an IDN sent in UTF-8 rather than Punycode or a full-width letter.

An `AllowedHosts` entry no request could match now panics in `New()` instead of loading as a rule that never matches: a URL (`http://localhost:3000`), a `%` such as a zoned `[fe80::1%25eth0]`, a port that is not numeric, brackets around anything but an IPv6 address, another colon that is not part of an IPv6 address, and a `*.` entry holding an IP address (`*.127.0.0.1`). An entry that is not a valid hostname, such as `*` or `my_service`, is logged as a warning and ignored. Write an entry as `host`, `host:port` or `[IPv6]:port`. See [Host Normalization](./middleware/hostauthorization.md#host-normalization).

### IPFilter

The new IPFilter middleware admits or refuses a request by its client IP address, against lists of IP addresses and CIDR prefixes. A `DeniedIPs` entry refuses the request, then an `AllowedIPs` entry admits it, then `AllowedIPsFunc` decides, and a non-empty `AllowedIPs` refuses any other address. It judges `c.IP()`, so it follows the app's proxy settings. With `UseRemoteIP` it judges the connecting peer instead. A request whose client address cannot be judged is refused, such as one whose `c.IP()` is the whole `X-Forwarded-For` chain because `EnableIPValidation` is off.

```go
app.Use("/admin", ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"10.0.0.0/8", "2001:db8::/32"},
}))
```

See [IP Filter](./middleware/ipfilter.md).

### KeyAuth

The keyauth middleware was updated to introduce a configurable `Realm` field for the `WWW-Authenticate` header.
The old string-based `KeyLookup` configuration has been replaced with an `Extractor` field. Use the helpers of the shared [`extractors`](#-extractors-package) package, such as `extractors.FromHeader`, `extractors.FromAuthHeader`, or `extractors.FromCookie`, to define where the key should be retrieved from. Multiple sources can be combined with `extractors.Chain`. See the migration guide below.
New `Challenge`, `Error`, `ErrorDescription`, `ErrorURI`, and `Scope` fields allow customizing the `WWW-Authenticate` header, returning Bearer error details, and specifying required scopes. `ErrorURI` values are validated as absolute, a default `ApiKey` challenge is emitted when using non-Authorization extractors, Bearer `error` values are validated, credentials must conform to RFC 7235 `token68` syntax, and `scope` values are checked against RFC 6750's `scope-token` format. The header is also emitted only after the status code is finalized, and the Bearer `error`, `error_description`, `error_uri`, and `scope` parameters are left out when the request carried no credentials, `Bearer` with no token after it, or an Authorization scheme other than Bearer, as RFC 6750 section 3.1 asks, unless the extractor failed with an error other than `extractors.ErrNotFound`.

A custom `ErrorHandler` that answers the status RFC 6750 pairs with the configured `Error`, `403` for `insufficient_scope` and `400` for `invalid_request` ([Section 3.1](https://www.rfc-editor.org/rfc/rfc6750#section-3.1)), keeps the Bearer challenge. The challenge used to be sent with `401` and `407` alone, so a handler that returned `fiber.ErrForbidden` for `Error: keyauth.ErrorInsufficientScope` answered without the `WWW-Authenticate` field a resource server must include when a token gives no access ([Section 3](https://www.rfc-editor.org/rfc/rfc6750#section-3)); it now answers `403` with `Bearer realm="Restricted", error="insufficient_scope", scope="read"`. The default `ErrorHandler` still answers `401` whatever the code. A Bearer token that was presented and refused is also told why when `Error` is left empty: the challenge carries `error="invalid_token"`, where it was a bare `Bearer realm="Restricted"`. A request without credentials, or with `Bearer` and no token after it, still gets the challenge without an error, unless the extractor fails for it with an error other than `extractors.ErrNotFound`. An `extractors.Chain` fails with the last error it met, so the error of a custom extractor in one counts only when no child after it fails; have it return `extractors.ErrNotFound` when the request carries nothing it reads.

An empty key that a custom extractor returns without an error counts as missing: the `ErrorHandler` gets `ErrMissingOrMalformedAPIKey`, and the `Validator` is not called.

Characters that [RFC 6750 section 3](https://www.rfc-editor.org/rfc/rfc6750#section-3) does not allow in `error_description` and `error_uri` are percent-encoded: a `"` in `ErrorDescription` or `ErrorURI` is sent as `%22`, where it was sent as `\"`, and non-ASCII characters are no longer sent as they are.

### Logger

The logger middleware has a new helper function, `LoggerToWriter`, that lets you use 3rd party loggers such as `logrus` or `zap` with the Fiber logger middleware without an extra adapter. For example, you can use `zap` with Fiber logger middleware like this:

Logger configuration now uses `Stream` instead of `Output` for the destination writer, so update your logger middleware configuration when migrating to v3.

Custom logger integrations should update any `LoggerFunc` implementations to the new signature that receives a pointer to the middleware config: `func(c fiber.Ctx, data *logger.Data, cfg *logger.Config) error`.

<details>
<summary>Example</summary>

```go
package main

import (
    fiberzap "github.com/gofiber/contrib/v3/zap"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/log"
    "github.com/gofiber/fiber/v3/middleware/logger"
)

func main() {
    // Create a new Fiber instance
    app := fiber.New()

    // Create a new zap logger which is compatible with Fiber AllLogger interface
    zap := fiberzap.NewLogger(fiberzap.LoggerConfig{
        ExtraKeys: []string{"request_id"},
    })

    // Use the logger middleware with zerolog logger
    app.Use(logger.New(logger.Config{
        Stream: logger.LoggerToWriter(zap, log.LevelInfo),
    }))

    // Define a route
    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    // Start server on http://localhost:3000
    app.Listen(":3000")
}
```

</details>

For a request the timeout middleware gave up on, `${status}`, `${bytesSent}`, `${resBody}`, `${respHeader:}` and the default format report the timeout response the client receives. Tags that read the request, such as `${cookie:}`, `${query:}`, `${reqHeader:}` or `${body}`, and behind a trusted proxy `${ip}`, log nothing, since the timed-out handler may still read or change it. The logger returns the timeout error for such a request instead of `nil`, so `cache`, `compress`, `etag` or `idempotency` registered before it no longer store or rewrite the timed-out handler's response. An error-handling middleware registered before the logger now receives that error too and should check `c.IsAbandoned()` before it writes. `${method}`, `${path}`, `${url}`, `${protocol}`, `${host}` and the default format log the request line as it reached the logger, and tags registered with `RegisterContextTag` log nothing for such a request.

A request is logged once when a handler behind the logger or the `ErrorHandler` calls `c.RestartRouting()`; it used to get one more line for every restart. A handler that restarts the routing now gets the error of the restarted handlers, as it does without the logger, so `cache` behind the logger no longer stores the error page as that handler's response. A request the server refused while reading it, such as one over `BodyLimit`, is logged with the status it was refused with, whatever the middleware answered, and the logger leaves its `ErrorHandler` run to Fiber.

Tags that log a request-derived value, such as `${ua}`, `${referer}`, `${path}`, `${reqHeader:}` or `${error}`, now escape `"` and `\` with a backslash, so a value cannot end a quoted field of formats like `CombinedFormat` or `JSONFormat`. A logged `\` now appears as `\\`. `${body}`, `${resBody}`, `${respHeader:}` and the default format are unchanged.

`JSONFormat` and `ECSFormat` write valid JSON: a tab in a value is logged as `\t`, bytes that are not valid UTF-8 are replaced with U+FFFD, and the lines are never colorized, not even with `ForceColors`.

`LoggerToWriter` hands the logger a copy of each line, so a logger that keeps the message no longer sees it overwritten by the next request. A logger shared by several apps answers an error with the `ErrorHandler` of the app that serves the request, not the one that served the first request.

:::note
The deprecated `TagHeader` constant was removed. Use `TagReqHeader` when you need to log request headers.
:::

#### Logging Middleware Values (e.g., Request ID)

In Fiber v3, middleware (like `requestid`) now stores values in the request context using unexported keys of custom types. This follows Go's context best practices and prevents key collisions between packages.

As a result, directly accessing these values using string keys with `c.Locals("your_key")` or in the logger format string with `${locals:your_key}` (e.g., `${locals:requestid}`) will no longer work for values set by such middleware.

**Recommended Solution: `CustomTags`**

To include these middleware-specific values in your logs, use the `CustomTags` option in the logger middleware configuration. It takes a custom function that retrieves the value from the context.

<details>
<summary>Example: Logging Request ID with CustomTags</summary>

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/logger"
    "github.com/gofiber/fiber/v3/middleware/requestid"
)

func main() {
    app := fiber.New()

    // Ensure requestid middleware is used before the logger
    app.Use(requestid.New())

    app.Use(logger.New(logger.Config{
        CustomTags: map[string]logger.LogFunc{
            "requestid": func(output logger.Buffer, c fiber.Ctx, data *logger.Data, extraParam string) (int, error) {
                // Retrieve the request ID using the middleware's specific function
                return output.WriteString(requestid.FromContext(c))
            },
        },
        // Use the custom tag in your format string
        Format: "[${time}] ${ip} - ${requestid} - ${status} ${method} ${path}\n",
    }))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    app.Listen(":3000")
}
```

</details>

**Alternative: Manually Copying to `Locals`**

If you have existing logging patterns that rely on `c.Locals` or prefer to manage these values in `Locals` for other reasons, you can manually copy the value from the context to `c.Locals` in a preceding middleware:

<details>
<summary>Example: Manually setting requestid in Locals</summary>

```go
app.Use(requestid.New()) // Request ID middleware
app.Use(func(c fiber.Ctx) error {
    // Manually copy the request ID to Locals
    c.Locals("requestid", requestid.FromContext(c))
    return c.Next()
})
app.Use(logger.New(logger.Config{
    // Now ${locals:requestid} can be used, but CustomTags is generally preferred
    Format: "[${time}] ${ip} - ${locals:requestid} - ${status} ${method} ${path}\n",
}))
```

</details>

The same template/tag mechanism is also available for application logs emitted through `log.WithContext`. This keeps request logging and handler logging consistent without hard-coding middleware-specific values into the `log` package:

```go
app.Use(requestid.New())

// The requestid middleware automatically registers the ${requestid} tag.
log.MustSetContextTemplate(log.ContextConfig{Format: "[${requestid}] "})

app.Get("/", func(c fiber.Ctx) error {
    // Pass c so middleware values stored on Fiber's request context can be read.
    log.WithContext(c).Info("handling request")
    return c.SendString("OK")
})
```

`SetContextTemplate` configures Fiber's built-in default logger. Custom loggers registered with `log.SetLogger` keep control over their own `WithContext` behavior.

#### Breaking change: `WithContext(ctx any)`

The signature of `log.WithContext`, `baseLogger.WithContext`, and `AllLogger[T].WithContext` changed from `WithContext(ctx context.Context)` to `WithContext(ctx any)`. The wider parameter type is what allows the same call site to receive `fiber.Ctx`, `*fasthttp.RequestCtx`, or a standard `context.Context` and still resolve middleware-stored values via `Value` / `UserValue`. Adapter packages that implement `AllLogger[T]` directly (for example community Zap, Zerolog, or Logrus integrations) must update their `WithContext` method signature accordingly. Direct call sites that already pass a `context.Context` or a `fiber.Ctx` continue to compile.

#### New API surface

The `log` and `middleware/logger` packages now expose the following exported symbols:

- `log.SetContextTemplate(ContextConfig) error` / `log.MustSetContextTemplate(ContextConfig)`: configure the active context template.
- `log.RegisterContextTag(name string, fn ContextTagFunc) error` / `log.MustRegisterContextTag`: register a global context tag.
- `log.ContextConfig`, `log.ContextData`, `log.ContextTagFunc`, `log.Buffer`: supporting types.
- `log.DefaultFormat`, `log.RequestIDFormat`, `log.KeyValueFormat`, `log.TagContextValue`: built-in format and tag constants.
- `logger.RegisterTag(name string, fn LogFunc) error` / `logger.MustRegisterTag`: register a global access-log tag (in addition to per-instance `Config.CustomTags`).
- `logger.RegisterContextTag(name string, extract func(ctx any) string)`: convenience helper that registers a string-valued tag in **both** the access-log registry and the `log.RegisterContextTag` registry, so middleware authors do not have to maintain two parallel renderers.
- `logger.ErrUnknownTag` (sentinel) and `logger.UnknownTagError` (typed): replace the older `ErrTemplateParameterMissing` sentinel that was never exported in a stable release. `New(Config{})` panics with `*UnknownTagError` when the format references a tag that has no registered renderer; `errors.As` retrieves the offending tag name.

The `requestid`, `basicauth`, `keyauth`, `csrf`, and `session` middlewares automatically register their respective context tags (`${requestid}`, `${request-id}`, `${username}`, `${api-key}`, `${csrf-token}`, `${session-id}`) on first `New(...)`. Empty stubs for the same names are pre-registered at package init, so a logger format that references one of them compiles even when the corresponding middleware has not been initialized. For `log.WithContext`, later registration rebuilds the active context template. For `middleware/logger` access logs, construct the producing middleware (or call `logger.RegisterTag`) before `logger.New(...)`; existing logger instances keep the function chain compiled at construction time and do not retroactively pick up later registrations.

The `Skip` is a function to determine if logging is skipped or written to `Stream`.

<details>
<summary>Example Usage</summary>

```go
app.Use(logger.New(logger.Config{
    Skip: func(c fiber.Ctx) bool {
        // Skip logging HTTP 200 requests
        return c.Response().StatusCode() == fiber.StatusOK
    },
}))
```

```go
app.Use(logger.New(logger.Config{
    Skip: func(c fiber.Ctx) bool {
        // Only log errors, similar to an error.log
        return c.Response().StatusCode() < 400
    },
}))
```

</details>

#### Predefined Formats

Logger provides predefined formats that you can use by name or directly by specifying the format string.
<details>

<summary>Example Usage</summary>

```go
app.Use(logger.New(logger.Config{
    Format: logger.CombinedFormat,
}))
```

See more in [Logger](./middleware/logger.md#predefined-formats)
</details>

### Limiter

The limiter middleware uses a new Fixed Window Rate Limiter implementation.

Custom limiter algorithms should now implement the updated `limiter.Handler` interface, whose `New` method receives a pointer to the active config: `New(cfg *limiter.Config) fiber.Handler`.

`limiter.FixedWindow` and `limiter.SlidingWindow` give a field their config leaves unset the default `limiter.New` would, when you call their `New` method yourself: `MaxFunc` and `ExpirationFunc` return `Max` and `Expiration`, and a `nil` config selects the default config. Their `New` works on a copy of the config, which is left as it is; a change to it after the call does not reach the handler.

`SkipFailedRequests` and `SkipSuccessfulRequests` judge the status a request ends with, errors included: a handler that returns a `*fiber.Error` counts with that error's status code, and one that returns any other error counts as a `500` unless it already set an error status. In v2 both options read the response status alone, which is still `200` when a handler returns an error; such a request now counts as failed. A request that is sent no final response counts under both options: the handler ended it with `c.Drop()`, or hijacked the connection with `HijackSetNoResponse(true)`, after a `1xx` such as a WebSocket upgrade, or after a `2xx` to `CONNECT`. A hijack after any other final response counts by its status.

`limiter.AtomicFixedWindow` counts exactly across instances that share a storage. It counts each hit with one atomic increment of a storage that implements the new optional `fiber.IncrementStorage` interface, and is `FixedWindow` otherwise. The other strategies serialize a key within one limiter only, so several instances sharing a storage can admit up to about `Max` each.

The default key of an IPv6 client is now the `/64` network of `c.IP()`, such as `2001:db8:1:2::/64`, instead of the address. One IPv6 customer can send from every address of a `/64`, so a key per address never limited them. Clients in one `/64` now share a window, as IPv4 clients behind one NAT do, and an IPv4-mapped address is keyed by the IPv4 address it holds. An entry that a custom `Storage` still holds under an IPv6 address is not read again. To limit every address by itself, return `c.IP()` from a `KeyGenerator`; one that adds a path or the like to the client's key should build on `limiter.ConfigDefault.KeyGenerator(c)`. See the limiter's [note on its default key](./middleware/limiter.md#examples).

Limiter logs a warning, once per limiter, the first time its default key is not one IP address. That happens when `c.IP()` is the raw `ProxyHeader`: with `TrustProxy` and `ProxyHeader` set and `EnableIPValidation` off, behind a proxy that appends to `X-Forwarded-For`, a client gets a new bucket with every value it sends. A second warning covers a key that names no address, which such requests share as one bucket: an empty `c.IP()`, or the `0.0.0.0` it answers for a peer on a Unix socket when no trusted proxy names the client. A third covers a `c.IP()` that falls back to a trusted proxy because its `ProxyHeader` names the client in a way that is not an IP address, such as with a port. The new `RequireClientIP` option (default `false`) refuses such a request with `limiter.ErrNoClientIP`, `403 Forbidden` by the default `ErrorHandler`, and does not count it. See the limiter's [reverse proxy note](./middleware/limiter.md#examples).

Limiter now redacts request keys in error paths by default. A new `DisableValueRedaction` boolean (default `false`) lets you reveal the limiter key, as the storage sees it, if diagnostics require it.

A custom `Storage` keeps an entry under `limiter:` followed by the key the `KeyGenerator` returned, so a key a client controls cannot reach an entry another middleware keeps in the same storage. Building that key copies it, one allocation per request: the key can point into request memory that fasthttp reuses, and the storage may keep it. The built-in store copies the keys it keeps, so nothing changes there. Counters stored by an earlier version are not read after the upgrade, so every window starts over once.

For a request the timeout middleware gave up on, the limiter leaves the response alone, since the timed-out handler may still be writing it: the timeout response carries no `X-RateLimit-*` headers, and `SkipFailedRequests` and `SkipSuccessfulRequests` judge the timeout response's status.

With `SkipFailedRequests` or `SkipSuccessfulRequests`, a request the limiter refuses with `429` no longer counts as a hit. In v2 every refusal counted, so a client that kept retrying past the limit extended its own lockout, most visibly in the sliding window, and with `SkipSuccessfulRequests` a client refused while its successful requests were still running stayed locked for the window. A refusal that a custom `LimitReached` answers with another status counts by that status: below `400` it still counts with `SkipFailedRequests`, and `400` or above it still counts with `SkipSuccessfulRequests`.

A custom `LimitReached` runs with the response status already set to `429`, so one that only writes a body, such as `c.SendFile("./toofast.html")`, no longer answers a refused request with `200`. One that lets the request through with `c.Next()` has to set the status itself.

With `limiter.SlidingWindow`, `Retry-After` now says when the refused client's next request passes, if every request on its key has the same limit and expiration and nothing else is counted against the key in between. It used to be the time left in the window, as it is for the fixed window, but the sliding window still counts a window once it has ended, refused requests included unless `SkipFailedRequests` or `SkipSuccessfulRequests` leaves them out: a client that waited exactly as told was refused again, with `Max: 1` every time, where the field is how long to wait before a follow-up request ([RFC 9110, Section 10.2.3](https://www.rfc-editor.org/rfc/rfc9110#section-10.2.3)). The value now runs to the second at which the hits have faded far enough for one more request, at the latest the end of the window after the open one, so with a fixed expiration it can be up to twice the `Expiration`; where the window before is what put the client over the limit, it can also be shorter than it was. A negative limit from `MaxFunc` lets no request through, however long the client waits, and the client is told that latest end. `limiter.FixedWindow` sends what it did.

:::note
Deprecated fields `Duration`, `Store`, and `Key` have been removed in v3. Use `Expiration`, `Storage`, and `KeyGenerator` instead.
:::

### Monitor

Monitor middleware is migrated to the [Contrib package](https://github.com/gofiber/contrib/tree/main/v3/monitor) with [PR #1172](https://github.com/gofiber/contrib/pull/1172).

### OpenAPI [Beta] {#openapi}

Fiber v3 introduces an `openapi` middleware that generates an OpenAPI specification from the registered routes and serves it with a Swagger UI page. It supports OpenAPI 3.0.x, 3.1.x (default 3.1.0) and 3.2.x: `OpenAPIVersion` takes any such release, such as `"3.0.3"`, and writes it to the document as given, and `New` panics on any other value. Each operation gets a summary and a default response (`200`, or `204 No Content` for `DELETE`).

- **Documenting a route**: wrap a registration in `openapi.Doc` and chain the helpers on the `*openapi.RouteDoc` it returns: `openapi.Doc(app.Get("/users/:id", getUser)).Summary("Get a user").Returns(fiber.StatusOK, User{})`. `Doc` takes the result of any registration (`app.Get`, `group.Post`, `app.Domain(...).Put`, `app.RouteChain(...).Get`) and panics on anything else. Since it returns its own builder, call `Name` before wrapping. The documentation types (`RouteParameter`, `RouteParameterModel`, `RouteMediaType`, `RouteResponse`, `RouteRequestBody`, `ParamLocation` and the `ParamIn*` constants) live in package `openapi`, and `openapi.OperationOf(route)` returns a route's `*openapi.Operation`.
- **Inference**: what a route does not declare is inferred from the router: the summary from the handler's function name (`listUsers` becomes `List users`), the tags from the enclosing group, and the response media type from `Config.DefaultProduces` (`application/json` by default), with `Config.DefaultConsumes` for a request body. Explicit metadata always wins, and each inference can be switched off. `Route.GroupPrefix()` and `Route.GroupName()` expose the group a route was registered through, which the tag inference reads.
- **Documenting from types**: `Accepts(CreateUser{})`, `Returns(201, User{})` and `Params(openapi.ParamInQuery, ListFilter{})` on a `RouteDoc` reflect a struct into the request body, a response and the parameters of one location. Named struct types are emitted once under `components.schemas` and referenced with `$ref`, `validate` tags become schema constraints, and any helper that takes a schema accepts a Go value instead (so the schema fields of `RouteParameter`, `RouteMediaType`, `RouteResponse` and `RouteRequestBody` are `any`). Parameters and forms are described as the binder reads them. A nested struct in the query is one `deepObject` parameter; in a header or a cookie, when it is tagged for it, each of its fields is a parameter with a dotted name. The `required` and `default:` options of the binder tags are documented too. A document generated by v3.8.0 changes where it named such fields otherwise, so regenerate the clients made from it. The model also supports `openapi:"readOnly"`, `"writeOnly"` and `"deprecated"` field tags and object-level examples assembled from field examples.
- **Middleware documents itself**: `keyauth`, `basicauth` and `contrib/jwt` on a route's path add the matching security scheme, requirement and `401`; `csrf` the parameter it reads its token from and a `403`; `requestid`, `limiter`, `etag` and `cache` the headers and responses they produce; and a configured `StructValidator` a `400` on routes that bind input, all described through `Config.ErrorProduces` and `ErrorSchema`. Set `RequestIDHeader`, `CacheHeader`, `CSRFHeader` or `RateLimitHeaders` if a proxy in front renames one of these headers. Middleware registered through a domain router is recognised too: `Route.InnerHandlers()` keeps the chain as registered after the router wraps each handler in a host check, and `Route.Domains()` exposes a route's host patterns.
- **Domain routers**: registered on an `app.Domain(...)` router, its groups and `RouteChain` chains, or in a sub-app mounted on a domain, the middleware serves only for that host. Routes of several domains sharing a path and method are described once, with every host in the operation's `servers`. A route behind two `Domain` patterns, such as a sub-app with its own `Domain` routes mounted on a `Domain` router, is described for the one pattern both reduce to, and `Route.Domains()` returns every pattern.
- **Shaping the document**: `Config.Filter` keeps only some routes, so one app can serve several documents; `openapi.Generate(app, cfg)` returns the document without serving it; `Extensions`, `InfoExtensions` and `Transform` add `x-` fields and edit the finished document; `Defaults` supplies tags, security, parameters and responses for the routes under a path prefix; `PathItems` adds a summary, description and parameters to a path; `DocumentGetBodies` documents `GET` and `HEAD` bodies.
- **Schemas**: the `openapi` tag gains `default`, `pattern`, `title`, `multipleOf`, `uniqueItems`, `nullable` and `x-` extensions, a blank `_` field describes the struct itself, `openapi:"-"` hides a field from every document, and the `validate` tag adds `eq`, `ne`, `unique`, `port`, `startswith`, `endswith`, `contains` and the validator's string patterns. The tag is read with the validator's syntax: a rule with alternatives, such as `eq=red|eq=blue`, used to be documented as one value and is now left out. A type can describe itself with `SchemaProvider` or `Config.TypeSchemas`, `OneOf`, `AnyOf`, `AllOf` and `WithDiscriminator` document polymorphic types, `Config.SchemaName` names components, and `xml` tags describe XML bodies.
- **Typed routes**: `openapi.Typed` registers a route from its request and response types (`Empty` for no body), documents its parameters, request body and response from them, takes its summary from the name of the handler passed to `Typed`, and returns its `*openapi.RouteDoc` for further helpers; a request body schema leaves out the fields bound only from the query, path, headers or cookies, and a route that binds a body or parameters documents the `400` it answers to a request that does not bind, with or without a `StructValidator`. A field tagged for the path and for another source, such as `uri:"id" json:"id"`, takes the path's value on a route that has the parameter, a `0` too, where a value in the body used to win. Parameters bind by the rules of `c.Bind()`. A `required` form field is now enforced for a request without a body too, and a route documented as a form with such a field takes forms only: it answers `415` to a JSON, XML, CBOR or MessagePack body, also to one that used to fill the field. To take several formats, check the field with a `StructValidator` instead. A route with a `json` tag on a body field is documented as JSON and still takes both. A `*multipart.FileHeader` field is filled from a form only, and a strict JSON body that names it answers `400`. `WithProduces` negotiates the response media type from `Accept` (JSON, XML, CBOR or MessagePack, with a documented `406`), `WithStrictBody` rejects unknown JSON fields and documents `additionalProperties: false`, `WithStrict` also rejects undeclared query parameters, `WithStatus(200, 201)` documents several statuses (a response implementing `StatusCoder` picks one per request), and `RequestTransformer`/`ResponseTransformer` or `WithRequestTransform`/`WithResponseTransform` change the request before validation and the response before encoding.
- **Error responses**: `RouteDoc.Errors(404, 409)` and `ErrorsFrom(ErrUserNotFound)` (or `WithErrors`/`WithErrorsFrom` on a typed route) document error responses by status or from the errors a route returns: a `*fiber.Error`'s code and message, a `ProblemError`'s status and title, or what an `ErrorDocProvider` lists, with the configured error media type and schema.
- **Learned requests and responses**: call `openapi.Learn(app)` during setup, on the root app, and routes are documented from what their handlers read and answer, without any declaration on the route. See [Learned at run time](./middleware/openapi.md#learned-at-run-time).
  - A value that a handler reads by name becomes a parameter or a form field. `fiber.Query[int](c, "page")` documents an optional integer in the query, `c.Get("X-Tenant")` a header, `fiber.Params[int](c, "id")` the type of a path parameter, and `c.FormFile("avatar")` a multipart body with a file. Headers that every client sends are left out, and so is anything `Config.InferParameter` rejects.
  - A struct bound with `c.Bind()` is documented the way the route helpers would do it: a parameter bind like `Params`, a body like `Accepts`, and `All` split by tags like the request of a typed route. The binds of a `Use` handler cover the routes under its prefix, and a bind with auto handling documents its `400`.
  - Every response is documented as it was sent. `c.Status(201).JSON(user)` documents a `201` with the user's schema. A `fiber.Map` or an `any` field is described by the keys and types it held, and a status, text, a file or a redirect by its status, media type and `Location`. `Config.InferKey` leaves out keys of such a map, such as those that a client chose. This includes errors from the default error handler and from typed routes. Refusals by your own middleware are documented on the route the request was for.
  - What the route declares takes precedence, followed by `Defaults` and `Config.Middleware`. What they leave open, such as the body of `Response(201, "Created")`, is filled in. The binds of a typed route are not learned, because it documents its request itself.
  - Everything is stored per route and within fixed limits, so clients cannot make it grow. The served document is rebuilt when something new is learned and does not depend on the order of the requests, `App.RoutesRevision()` does not change, and `openapi.Generate` leaves out what was learned.
  - The document shows every struct the app binds and every type it sends, including internal fields, and the key names of untyped maps, but no values. Tag the fields that clients must not see with `openapi:"-"`.
- **Typed event streams**: `openapi.TypedSSE` registers a Server-Sent Events route on the `sse` middleware, reads its request as a typed route does, documents each event's data as an item of the `text/event-stream` response, and gives the handler an `SSESender` that names events by the type of their data.
- **Problem details**: `openapi.ProblemErrorHandler` answers errors with RFC 9457 `application/problem+json` documents, `openapi.ProblemError` lets a handler set the problem type, detail and extension members, and error responses are documented with the matching `Problem` schema if the app uses that handler or `Config.ProblemDetails` is set. A request that fails validation is a `400` that lists each field under `errors`, named as the client sends it (`address.street`, `items[1].sku`, a parameter's name) with where it is read from, the rule and a short detail.
- **Operations**: `OperationID`, `Callback` and `OperationServer` set an operation's id, callbacks and servers directly.
- **Documentation pages**: `DisableUI` serves only the document, and `OAuth2RedirectPath` serves the redirect page Swagger UI needs for the OAuth2 authorization code flow. A request for the document or a page whose `If-Match` does not name its `ETag` is answered with `412 Precondition Failed`.
- **OpenAPI 3.2**: routes of custom HTTP methods (and `CONNECT`) are written as `additionalOperations`, `RouteMediaType.ItemSchema` documents the items of a stream as `itemSchema`, and `Tag` has `Summary`, `Parent` and `Kind`.
- **Middleware**: `timeout`, `idempotency`, `responsetime`, `cors`, `compress`, `recover`, `session`, `healthcheck`, `earlydata`, `ipfilter`, `deprecation` and `paginate` are recognized next to the authentication, CSRF, request ID, limiter, ETag and cache middleware. A route behind `deprecation` is marked `deprecated` once its date has passed, and a route behind `paginate` documents its query parameters. `Config.Middleware` describes your own middleware. It takes up to 44 entries, because each recognized middleware uses one of the 64 slots. `InferMiddleware` opts a route out and `KeyAuthLookup` documents a `keyauth` that reads its key from a header, a query parameter or a cookie. Fiber's middleware is now documented the way it is configured on each route, and a route behind two instances shows what both of them do. `keyauth` gets one security scheme for each source of its extractor. `csrf` and `session` show where they read their token or ID, `requestid`, `cache`, `responsetime` and `idempotency` use their own header names, and `healthcheck` uses its format. `limiter` respects its `DisableHeaders`, and `csrf.NewCrossOriginProtection` documents no token. You only need the matching settings of `openapi.Config`, such as `RequestIDHeader`, to document a different name. They still win. The conditional `required_*` validate rules become `if`/`then` schemas in 3.1+ documents.
- **Security**: `Security()` with no argument documents a route that needs no authentication (`security: []`) and, like any explicit `Security(...)`, stops authentication being inferred for it.
- **Media types**: a route's `Consumes` now decides the media type of a body declared without one, and `Config.DisableDefaultMediaTypes` turns off the default media types. A CBOR body is described as `github.com/fxamacker/cbor/v2` writes it, with a component of its own (`Alert_cbor`) for a struct with a type that CBOR writes in another way than JSON, such as `time.Time` (Unix time, an integer), `net.IP` (a byte string) or a number with a `MarshalText`, and a struct with the `toarray` option is described as an array, which a typed route now reads as well. A MessagePack body is described as `github.com/shamaton/msgpack/v3` writes it, which ignores `MarshalJSON` and `MarshalText` too and writes a `time.Time` as an extension type. An XML body is described as `encoding/xml` writes it: `MarshalJSON` does not count, a `[]byte` is a plain text instead of base64, and the fields of an embedded struct are part of the outer one whatever its `xml` tag says besides `-`. The `example` of a whole struct is left out of the component of a format whose names or types it does not have. Regenerate the clients made from such a document.
- **Route metadata**: through `openapi.Doc`, routes can attach descriptions, parameters, request bodies, custom responses and request and response media types, and new helpers let parameters, request bodies and responses carry schema references and examples (including `$ref` targets under `components/schemas`). Path parameters are typed from the route pattern's constraints (`:id<int>` becomes `{"type": "integer"}`), and `RouteParameter.Content` describes a parameter by media type instead of by schema.
- **Breaking changes**: the `openapidoc` generator and the handler documentation registry it wrote to (`RegisterHandlerDocs`, `HandlerDocOf` and `HandlerDoc`) are removed. Delete the generated `openapi_docs_gen.go`, the `//go:generate` line that ran `openapidoc` and any CI step that runs `openapidoc -check`, then set on the route what the doc comments gave, with `openapi.Doc(...)` and its `Summary`, `Description`, `OperationID`, `Tags` and `Deprecated` helpers; a route that sets no summary still takes one from its handler's name. The served document also changes when you upgrade. It is titled after the app's `AppName` unless `Title` is set. A route outside a group is tagged with the first static segment of its path that another operation shares, such as `users` for `/users` and `/users/:id`, unless `DisablePathTags` or `DisableGroupTags` is set. An app whose `ErrorHandler` is `ProblemErrorHandler` documents problem details without setting `ProblemDetails`. `keyauth`, `basicauth`, `limiter` and `timeout` send some refusals themselves, so the error handler never sees them and they stay text. Middleware that does not use its defaults is documented with its actual settings. For example, a `keyauth` that reads `X-API-Key` used to be documented as a bearer token and is now an API key in that header, so clients generated from the document have to be generated again. A `keyauth` that reads its key only from a form, a path parameter or a custom extractor was also documented as a bearer token. OpenAPI cannot say where such a key goes, so these routes now only have the `401` and no security requirement. Give them a `Security`, for example `bearerAuth` if a custom extractor parses the `Authorization` header itself. `Title` and the header names of recognized middleware are now empty in `ConfigDefault`. A typed route that binds a body or parameters documents the `400` it answers when binding fails, with or without a `StructValidator` and also with `DisableValidationResponses: true`, which removes only the validator's `400`: this one is not a validation response. Header parameters are now told apart case-insensitively on every route, as HTTP compares header names: `X-Tenant` and `x-tenant` are one header, under the spelling of the declaration that wins, also among `Defaults` entries. Query, path and cookie parameter names stay case-sensitive.

Fiber core gains no documentation methods of its own. The middleware stores what `openapi.Doc` records through a generic seam: `Annotate(key, update)` on `App`, `Group`, the domain router and `RouteChain` replaces a value stored on the routes of the latest registration, and `Route.Annotation(key)` reads it back; every copy of the route shares a stored value, which is never modified in place. `Annotate`, `Route.Annotation`, `Route.GroupPrefix()`, `GroupName()`, `Domains()`, `IsMiddleware()`, `IsAutoHead()` and `InnerHandlers()` and `App.RoutesRevision()` are documented in the [`App` API](./api/app.md#annotate).

### Paginate

Fiber now includes a [paginate middleware](./middleware/paginate.md) that reads page, offset or cursor pagination and sorting from the query string and stores them in the request context as a `PageInfo`.

A handler that sets the number of items with `SetTotal` gets the links of the pages around the current one: `Links` returns the `first`, `prev`, `next` and `last` URLs, and `SetLinkHeader`, or the `LinkHeader` option after a 2xx response, adds them to the `Link` header ([RFC 8288](https://www.rfc-editor.org/rfc/rfc8288)). A page has a `next` link only when the total or `HasMore` says a later page exists, so a crawler that follows them stops. The targets are built from the path and query of the request's target and name no scheme or host, so they lead to the same origin whatever the request line held; RFC 8288 Section 3.1 has recipients resolve them against the request's URL, and `LinkPrefix` puts an absolute URL before them. A character a URI path may not hold, such as `|` or `[`, is percent-encoded in them, so without `UnescapePath` a route parameter that reads `a|b` on one page reads `a%7Cb` on the linked one.

`Strict` answers `400 Bad Request` for a page, limit or offset that is not an integer or out of range, and for a sort field outside `AllowedSorts`, where the middleware otherwise falls back to the defaults. `PreviousCursorKey` adds a cursor that pages backward, set with `SetPreviousCursor` and linked as `prev`, and `CursorSecret` signs cursors with HMAC-SHA256, so a client cannot forge or edit one.

A cursor link now uses the configured `CursorKey` and `LimitKey` and drops the cursor under any other key the middleware reads, such as the `CursorParam` alias, which brought a client following the link back to the same page. The URL helpers keep a query parameter that holds `;` or a `%` that starts no escape, which they used to drop, and a sort field named twice counts once.

### Proxy

To follow Go naming conventions, the `TlsConfig` field in the proxy middleware's configuration struct has been renamed to `TLSConfig`. The `WithTlsConfig` method has also been removed; configure TLS directly via the `TLSConfig` property within the `Config` struct.

The new `KeepConnectionHeader` option (default `false`) drops the `Connection` header unless explicitly enabled to retain it.

`c.Response().StreamBodyIf`, set with `c.Response().StreamBody`, chooses which upstream responses the proxy streams and which it buffers. Both stay set when an exchange fails, so a second try streams as well.

The headers a request lists in `Connection` are removed before it is forwarded, and a request whose `Connection` fields list more than 32 names is answered with `431 Request Header Fields Too Large`; an upstream response that does is answered with `502 Bad Gateway`. Under `DisableHeaderNormalizing`, further spellings of a removed name count toward the same limit; `Balancer`, `Forward`, `DomainForward` and `BalancerForward` also answer `431` to a request that spells `X-Real-IP` in more than 32 further ways, and `DoRedirects` fails a redirect with `431` when the fields it drops are spelled in more than 32 further ways. See [hop-by-hop header stripping](./middleware/proxy.md#rfc-9110-hop-by-hop-header-stripping) and [redirect method and body](./middleware/proxy.md#redirect-method-and-body).

`proxy.Balancer` takes its `proxy.Config` as an optional variadic argument, like the other middleware constructors. `Servers` (or a custom `Client` with `Clients`) is required, so `proxy.Balancer()` without a config panics at startup, as `proxy.Balancer(proxy.Config{})` does, and so does a `Client` without `Clients`. A server without a port is dialed on the port of its scheme, and each server is reached with its own scheme, so an `https` upstream works behind a plain-HTTP listener.

The proxy is secure by default. Upstreams that resolve to loopback, private, link-local, multicast, unspecified, CGNAT or other special-use addresses (IPv6 transition forms included) are refused, and so are schemes other than `http` and `https` and HTTPS-to-HTTP redirects. Every request is bounded: `Balancer` takes at most `MaxResponseBodySize` of an upstream response, 100 MiB unless set, whether it buffers the body or streams it (a negative value lifts the bound; a `Config.Client` keeps the bounds of its own clients for the bodies they buffer, and a `MaxResponseBodySize` you set holds the body it streams, which fasthttp does not bound), and the client behind `Do`, `DoRedirects`, `Forward`, `DomainForward` and `BalancerForward` gives each request, and each redirect hop, 30 seconds for the whole exchange, connect and body included, unless `DoTimeout` or `DoDeadline` set the request's own bound, and takes at most 100 MiB of a response, one set to stream included, until `proxy.WithClient` replaces it; a client of your own that streams is held to its `MaxResponseBodySize`. The time an exchange has also holds the read of a request body the server streams (`StreamRequestBody`): a client that stops sending fails the request with `fasthttp.ErrTimeout` when it runs out, where it used to keep the upstream connection for as long as it kept its own. A client that stops reading a streamed response no longer keeps that connection either: it is closed when that time has passed again. A streamed body that declares more than the bound is refused before any of it is sent, and one that passes it without declaring its length ends the response early. Hop-by-hop headers are stripped, and `Balancer`, `Forward`, `DomainForward` and `BalancerForward` overwrite `X-Real-IP` with `c.IP()`; with `Do`, `DoTimeout`, `DoDeadline` and `DoRedirects` you set it yourself. The trailer section of a chunked request is dropped instead of reaching the upstream as header lines, the trailer section of an upstream's chunked response is dropped instead of reaching the client as header lines, whether the client buffers the response or streams it, and a forwarding header sent on several lines keeps them in the order they were received; a request carrying more than 64 forwarding lines, the `X-Real-IP` line the proxy writes included, is refused with `431 Request Header Fields Too Large`. To proxy to an internal host, relax the policy with `proxy.WithSecurityPolicy` (or `Config.SecurityPolicy` for `Balancer`), for example `proxy.SecurityPolicy{AllowPrivateIPs: true}`, before you build `DomainForward` or `BalancerForward`: they check their upstreams when the handler is built and panic on a rejected one. Keep the policy installed while they serve: `Forward`, `DomainForward` and `BalancerForward` read it on every request, whereas `Balancer` reads it once, when it is built. See [Security](./middleware/proxy.md#security).

The upstream's response replaces the whole response, as before, and the docs now say so: headers a handler or middleware set before the proxy ran, such as `Cache-Control: no-store`, `Vary` or a `Set-Cookie`, go out only if the upstream sends them too, so set them again in `ModifyResponse` or after `Do` returns. A value read from one of them before the proxy ran keeps what was read.

`ErrUpstreamHostUnresolvable` is new: a name that cannot be resolved, or that resolves to no address, is rejected with an error that matches it and `ErrUpstreamHostBlocked` both, and `errors.As` finds the `*net.DNSError` of the lookup. The text of both errors names the host alone, not the address it resolved to or the resolver, as the default error handler sends it to the client. The error for a connection that failed gives the reason without an address; `errors.As` still finds the `*net.OpError`. A host with only IPv6 addresses and `DialDualStack` off fails with an error that matches neither, where it matched `ErrUpstreamHostBlocked` before. An address `net/url` cannot parse is rejected with `ErrUpstreamHostInvalid` and the `*url.Error` wrapped beside it. Since the address may hold credentials, the address that error would quote is replaced by `[redacted]`, and its cause, which can quote a part of the address, by `malformed address`. The time `DoTimeout`, `DoDeadline` or `Config.Timeout` allows bounds the lookup, the connects and the TLS handshake of the request as well, except the connects of a client with its own `Dial`, which fasthttp calls without that time; a connect that nothing bounds has five seconds, as before, and of a name with more than two addresses the third and later are tried only within five seconds of the dial, and no more than 32 in all. An upstream whose host is longer than 254 bytes, or whose port is above 65535 or has more than five digits, is rejected with `ErrUpstreamHostInvalid`. A lookup of `DoTimeout` or `DoDeadline` that runs out of that time fails with `fasthttp.ErrTimeout`, not as a host that does not resolve.

A request fasthttp cannot write, one without a `Host` on `Balancer` or a `multipart/form-data` body the server parsed into a form whose boundary RFC 2046 does not allow, is answered `400 Bad Request` before an upstream connection is taken for it, and a `Host` listed in `Connection` is no longer removed. The clients the proxy builds retry a request only after the connection failed, not after any error fasthttp would retry an idempotent method on.

`Balancer`, `DomainForward` and `BalancerForward` forward the path the router matched, `c.Path()`, followed by the query as the client sent it, instead of the request line as it arrived. For `DomainForward` and `BalancerForward`, enabling `SecurityPolicy.AllowQueryMerge` preserves a query on the upstream base URL and sends it before the client's query (joined with `&`); a key present in both is sent twice, with the base value first, so the upstream's first-or-last rule decides which value wins (the default `false` keeps the previous behavior where the client's query replaces it). Spellings such as `/public/..%2Fadmin/secret` and `//admin/secret`, which fasthttp's normalization of the raw request line turned into `/admin/secret` on the way to the upstream, are answered with `400 Bad Request`, since an upstream that decodes `%2F` or merges `//` before it matches routes would still serve a path no middleware matched; the new `SecurityPolicy.AllowAmbiguousSlashes` forwards them exactly as the router matched them, for an upstream that keeps both. A path parameter, a `;` in any segment, is answered with `400` as well: servlet containers such as Tomcat and Jetty strip the parameters from every segment before they match routes, so `/admin;x/secret`, `/admin;/secret` and `/;/admin/secret` are `/admin/secret` there. The new `SecurityPolicy.AllowPathParameters` forwards them, for an upstream that relies on `;jsessionid`; a client can also send a literal `;` as `%3B`. A path holding a backslash, a dot segment carrying parameters (`..;`), or an escape of an unreserved character, which only a stray `%` can forge, is answered with `400` regardless. A path with dot segments is forwarded resolved. A byte a path may not carry raw, such as `|` or a byte of UTF-8, and a `%` that begins no escape reach the upstream only as their escapes (`/%C3%BCber`, `/100%25`): the router keeps the raw spelling apart as another path, so a request that spells one raw is answered with `400` unless `UnescapePath` is set, and a middleware that guards such a name is mounted on the escaped spelling. Every entry in `Config.Servers` must be a scheme and host only; an entry with a path, userinfo, query or fragment panics at startup with `ErrUpstreamNotOrigin`. `Balancer` answers `400 Bad Request` for an absolute-form request, such as `GET http://public.example/x`, whose `Host` header names another host or is missing: `c.Host()`, `app.Domain` and `hostauthorization` went by the host of the request line, the upstream by the `Host` header ([RFC 9112 Section 3.2.2](https://www.rfc-editor.org/rfc/rfc9112#section-3.2.2)). The two are compared without regard to case or to a default port, and only a host name or an IP address, with an optional port, can match. An application that sets the `Host` header in a middleware before `Balancer` now gets `400` for an absolute-form request whose line names another host than the one it set, and an HTTP/1.0 absolute-form request without `Host` is refused before `ModifyRequest` runs; set the upstream `Host` in `ModifyRequest` instead. `DomainForward` and `BalancerForward` keep the escapes of the routed path and of their upstream URL's path as written, so `%3B` behind `http://backend/my%20app` is no longer sent as `;`. `Balancer` also answers `400 Bad Request` for a request whose `Host` header carries userinfo and for a routed target fasthttp would read as an authority rather than a path (one that begins with `//` and holds `://`, or one beginning with `//` on a request without a `Host` header). A path override without a leading slash is forwarded rooted. Every `*fasthttp.HostClient` in a custom `Client` gets `DisablePathNormalizing` set, and behind any other `BalancingClient` a target that normalization would change is answered with `400`. Path normalization is also disabled on the default client, on a client registered with `WithClient` and on every host client a per-call client creates once the proxy has it. See [Request target](./middleware/proxy.md#request-target).

`DomainForward` answers a `Host` that is another spelling of its hostname, such as `example.com.` or an IPv6 address written in another way, with `421 Misdirected Request`. Such a request was passed on to the next handler.

`Balancer`, `Forward`, `DomainForward` and `BalancerForward` no longer forward a request the server refused while reading it, such as one over `BodyLimit`: the client is answered with the refusal, and the upstream used to run a copy of the request without its body. A request that `ModifyRequest` ends with `c.Drop()` or `c.End()` is not forwarded either.

An upstream response that fails once its header section has been read, with a body past the size bound, a timeout or a broken connection, no longer goes out with the error: the proxy leaves the response empty, where the error used to carry the upstream's header fields, unstripped, and the part of the body that had arrived. The error for a header or trailer section that cannot be read no longer quotes a part of it; `errors.As` still finds fasthttp's own error. The response is emptied as well when a `ModifyResponse` hook reads a streamed body, the read fails and the hook returns an error of its own. An upstream that answers `101 Switching Protocols` or with a status below 100 is answered with `502 Bad Gateway`: the proxy does not tunnel. So is one whose status is past 599, which no status class covers, and one that answers a `CONNECT` request with a `2xx`, which announces a tunnel as a `101` does. A request holding a field name that is not a token, such as `X Y`, is answered with `400 Bad Request`, and `Balancer`, `Forward`, `DomainForward` and `BalancerForward` drop the spellings of `X-Real-IP` with `_` or other punctuation for a `-` (`X_Real_IP`, `X.Real.IP`) that a CGI upstream reads as the one they write. A `TRACE` request has its `Max-Forwards` counted down, and one with `Max-Forwards: 0` is answered with `501 Not Implemented` rather than forwarded.

`DoRedirects` rewrites the request for each hop as RFC 9110 §15.4 describes: a `303` turns every method but `GET` and `HEAD` into `GET`, a `301` or `302` turns `POST` into `GET`, and a `307` or `308` repeats the request. When the method changes, the body goes with it, and the fields that framed, described or expected it, for that hop: the request your handler holds keeps its method, body and credentials. A hop sent as a copy keeps the request timeout, the user values and the body of a multipart form the server parsed ahead of the handler. A redirect that would repeat the body of a streamed request is followed when the first hop left all of it in memory, as it does for a body of known length up to 8 KiB, and fails with `fasthttp.ErrRedirectBodyStream` for a chunked or a longer one. A `DoRedirects` that fails while following the chain, `fasthttp.ErrTooManyRedirects` included, leaves the response empty, where it used to keep the redirect it stopped at, `Location` and `Set-Cookie` included. `Authorization`, `Cookie` and the related credential headers are dropped when a redirect leaves the origin ([RFC 6454](https://www.rfc-editor.org/rfc/rfc6454)): another scheme now counts as leaving it, as another host or port did, and a default port spelled out in `Location`, `http://example.com/` to `http://example.com:80/`, no longer does. Every other header the request still carries is forwarded, application-defined credentials such as `X-Api-Key` included; the new `SecurityPolicy.RedirectSensitiveHeaders` lists extra names to drop on such a redirect, and is empty by default, so nothing changes until it is set. See [Headers on a cross-origin redirect](./middleware/proxy.md#headers-on-a-cross-origin-redirect) and [Redirect method and body](./middleware/proxy.md#redirect-method-and-body).

A hop that `DoRedirects` sends as a `GET` without the body also goes without `Content-Range`, `Last-Modified`, `Content-Digest` and `Repr-Digest`, in any spelling, beside the fields it dropped before: they describe, date and vouch for content that is no longer sent ([RFC 9110, Section 15.4](https://www.rfc-editor.org/rfc/rfc9110#section-15.4)).

`DoRedirects` adds a bare `no-store`, `private` or `no-cache` and the `Vary` names of each redirect it follows to the response the chain ends with, or `Vary: *` when the redirects name more than 64 fields. No other directive is carried, `max-age` included. A field that a CDN reads in place of `Cache-Control`, such as `CDN-Cache-Control`, `Surrogate-Control` or `X-Accel-Expires`, is removed from that response when a directive is carried, or reduced to its own `no-store` or `private`; an `X-Accel-Expires: 0` stays. A `Surrogate-Control` with directives other than those on freshness keeps them and gets `no-store`. `Access-Control-Allow-Credentials` goes out only if every redirect followed sent it too, for the same origin.

The response of an upstream goes out in the proxy's own HTTP version. The status line used to carry the version the upstream answered in, which an intermediary must not forward ([RFC 9112, Section 2.3](https://www.rfc-editor.org/rfc/rfc9112#section-2.3)): behind an `HTTP/1.0` upstream a client took every response for the last on its connection, and one that streams read the chunk sizes of a body the proxy sent chunked as part of it. `c.Response().Header.Protocol()` now reads `HTTP/1.1` in `ModifyResponse` and after `Do`, `Forward` and `DoRedirects`.

An `OPTIONS` request has its `Max-Forwards` counted down as a `TRACE` request has, and one with `Max-Forwards: 0` is no longer forwarded. An intermediary must check and update the field for both methods, and at zero answer as the final recipient ([RFC 9110, Section 7.6.2](https://www.rfc-editor.org/rfc/rfc9110#section-7.6.2)); the proxy used to pass an `OPTIONS` on with the field as received, so a client could not address a hop of the chain with it. The proxy now answers such a request itself with `200 OK`, `Content-Length: 0` and an `Allow` header that lists the app's [`RequestMethods`](./api/fiber.md#requestmethods), whatever routes are registered. A `TRACE` with `Max-Forwards: 0` is answered with `501 Not Implemented`, as before. Once the exchange is over the request carries the field as it was received again. It used to keep the value counted down, so a handler that called `Do` again after an error counted it down twice, and answered an `OPTIONS` with `Max-Forwards: 1` itself on the second try.

A `TRACE` request that carries content is answered with `400 Bad Request` and not forwarded, since a client must not send content in one ([RFC 9110, Section 9.3.8](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.8)), and a `Max-Forwards` too large for an `int` is counted down as well, to the largest value the proxy supports, where it used to be forwarded as received. An `Early-Data` header reaches the upstream also when the client names it in `Connection` ([RFC 8470, Section 5.1](https://www.rfc-editor.org/rfc/rfc8470#section-5.1)).

`Proxy-Connection` is stripped with the other hop-by-hop headers, from the request before it is forwarded and from the upstream's response. It is one of the fields an intermediary should remove whether or not `Connection` lists them ([RFC 9110, Section 7.6.1](https://www.rfc-editor.org/rfc/rfc9110#section-7.6.1)), and the proxy used to pass it on in both directions. `SecurityPolicy.KeepHopByHopHeaders` keeps it along with the others.

A header that a message carries on several lines keeps its lines in order through the proxy, in both directions, as a proxy must keep them ([RFC 9110, Section 5.3](https://www.rfc-editor.org/rfc/rfc9110#section-5.3)). Removing a header used to move the last header line into its place, and only the forwarding headers of a request were put back: behind an upstream that answers `Connection: keep-alive`, a second `WWW-Authenticate` or `Link` line reached the client ahead of the first, and once a client's `Connection` line was stripped, its `Via` or `Cache-Control` lines could reach the upstream the other way around. fasthttp 1.82 removes a header line without moving the others. See [hop-by-hop header stripping](./middleware/proxy.md#rfc-9110-hop-by-hop-header-stripping).

### Recover

The Recover middleware allows customizing the error it returns. Set a `PanicHandler` in its `Config` to change the default behavior.

### Session

The Session middleware has changed in v3. The v2 methods remain available for backward compatibility, but we now recommend using the new middleware handler for session management.

#### Key Updates

The changes focus on type safety and flexibility.

#### Key Changes

- **Extractor Pattern**: The string-based `KeyLookup` configuration has been replaced with a more flexible and type-safe `Extractor` function pattern.

- **New Middleware Handler**: The `New` function now returns a middleware handler instead of a `*Store`. To access the session store, use the `Store` method on the middleware, or opt for `NewStore` or `NewWithStore` for custom store integration.

- **Manual Session Release**: Session instances are no longer automatically released after being saved. To ensure proper lifecycle management, you must manually call `sess.Release()`.

- **Idle Timeout**: The `Expiration` field has been replaced with `IdleTimeout`, which handles session inactivity. If the session is idle for the specified duration, it will expire. The idle timeout is updated when the session is saved. If you are using the middleware handler, the idle timeout will be updated automatically.

- **Absolute Timeout**: The `AbsoluteTimeout` field has been added. If you need to set an absolute session timeout, you can use this field to define the duration. The session will expire after the specified duration, regardless of activity. The deadline is kept with the values of the session, but `Keys()` of the `Session` and of the `Middleware` list only the keys you set, so clearing a session with `for _, k := range sess.Keys() { sess.Delete(k) }` leaves the deadline in place; it used to list the internal key too and clear the deadline with the rest.

- **Default KeyGenerator**: Changed from `utils.UUIDv4` to `utils.SecureToken`, producing base64-encoded tokens instead of UUID format.

- **Context-Aware Lifecycle Methods**: The `DestroyWithContext`, `RegenerateWithContext`, and `ResetWithContext` methods (on both `Session` and `Middleware`), and `SaveWithContext` (on `Session`, since the middleware saves the session itself), accept a `context.Context` to propagate cancellation and deadlines to the underlying storage I/O, mirroring the existing `Storage` and `SharedState` `WithContext` convention. The non-context variants behave as if called with the context of the request, or with `context.Background()` for a session that has none. A nil context is treated as `context.Background()`.

- **Session ID Write-Back**: When a request already carries a session ID, the ID is written back only through the extractor that supplied it, and only when that extractor is a cookie or a non-Authorization header. An ID from a read-only source (Authorization header, Query, Form, Param, or Custom) is never copied into a cookie or header, which prevents session fixation. A request without an ID gets a server-generated one through every cookie and non-Authorization header extractor of the chain. When the middleware issues a new ID for a request that carried one, because of `Regenerate()`, `Reset()`, or an ID the storage does not know, the new ID goes back through the same cookie or header, or through every such extractor of the chain when the old ID came from a read-only source. An extractor error other than `extractors.ErrNotFound` is passed to `ErrorHandler` instead of being treated as a new visitor.

- **Storage Key Prefix**: Sessions are stored under `session:<session ID>` instead of the bare ID, so a session ID from a request cannot name an entry another middleware keeps in the same `Storage`. `store.GetByID` and `store.Delete` still take the bare ID. Sessions an earlier version stored are not found after the upgrade, so users sign in once more.

- **Logout Holds Against Running Requests**: A request that loaded a session before another request ended it with `Reset()`, `Destroy()` or `Regenerate()`, or before `store.Delete` or `store.Reset`, no longer stores it again or sends its cookie when it finishes, takes back the ID an earlier save of its own already put in the response, even after a `Regenerate()` of its own, which still changes the ID but neither stores nor sends the new one, so a logout is not undone by a request that was still running. A `Regenerate()` of a stored session stores it under the new ID at once, one more storage write, so a `store.Delete` or `store.Reset` that ends it while the request runs holds too, and a `Save()` after `Destroy()` starts the session over under a new ID and absolute deadline instead of writing the destroyed ID again; a later `Save()` of a session the request stored itself does not store it again once `store.Delete` or `store.Reset` removed it. A request that left the session unchanged no longer writes it back over a change another request stored meanwhile either, reads of values it could change in place included, and a `Regenerate()` by such a request carries that change over to the new ID instead of its snapshot; `Set`, `Delete`, `Reset` and a value changed in place through `Get` make a request a writer, and the CSRF middleware with a `Session` stores its token at once and on its own, so its requests are not writers either; there a token is renewed only once less than half of its lifetime is left, so it stays valid for at least half of `IdleTimeout` after its last use rather than the whole of it, and its cookie expires with it. Within one process, saves and deletes of the same session ID are serialized; processes that share one `Storage` are not coordinated, as `fiber.Storage` has no conditional write.

- **Timed-out and Abandoned Requests**: The session of a request the timeout middleware gave up on is neither saved by the middleware nor handed to another request while its handler may still run. The middleware and the session let go of the request, whose context is reused once the handler is done, so a goroutine that still holds the session cannot write into the request that gets that context next. A `Save` that the handler calls itself writes the record and sets no cookie once the session middleware has finished with the request; while the middleware is still in charge, which behind the `timeout` middleware it is for as long as the handler runs, the `Save` does nothing. A panic that unwinds the session middleware leaves the session unsaved; whatever recovers the panic still reaches the middleware and the session, cookies included, until the request ends (a `Save` from there now saves the session and sets its cookie, where it did nothing while the middleware was in charge). The session learns of the unwinding and of the end of the request without waiting for its lock, which a `Destroy` or a `Save` holds while it calls the storage: from the unwinding on it writes its cookie to its own request only, and only while the handlers of that request still run, and once the request has ended it writes to nothing. A goroutine of the handler that still holds the session therefore writes to no other request, even from a call that was under way when the request ended. Its own request is not protected from it: what such a goroutine writes there races with the handlers that are left and with the sending of the response, as any use of a request from two goroutines does, so use a session from the goroutine that serves its request only. A request that is abandoned any other way, as the `sse` middleware does after `c.Abandon()`, is saved when its handler returns, as before, and its middleware and session are no longer handed to the next request while the handler can still use them. The `*session.Middleware` that such a handler holds is finished from then on, and its methods panic: give a goroutine of your own the session ID, not the middleware.

- **Contexts of `net/http` Handlers**: `session.FromContext` returns `nil` for the `r.Context()` that a `net/http` handler, or code given a request by `adaptor.ConvertRequest`, keeps past the end of the request, as it does for a kept `c.Context()`.

- **Several Sessions per Request**: Give each session its own middleware over its own cookie or header and reach it with `Store.FromContext`, for example a short-lived login-flow session next to the session that keeps the user signed in. A store no longer adopts the session ID that a store over other cookies cached on the request, which used to make the second session fail to persist, or alias the first one over a shared storage. Stores that read the same cookie, header, query parameter, form field, route parameter, `Authorization` scheme or custom extractor key still resolve the same session; stores that read different sources no longer share an ID, so a link that carries a session ID in the query string no longer reaches a cookie store behind the store that reads it. An explicit `Save` of the session of an outer middleware is left to that middleware, as it is for the innermost one. `session.FromContext(c)` returns the innermost middleware that is running, and the outer one again once the inner one has finished, where it used to return `nil` from then on. `store.Get(c)` asked again of a store returns the session that store saved, whatever other stores were asked in between, and under the new ID if `Regenerate` or `Reset` gave it one. `csrf` keeps its token in the session of the middleware of the store it is given, where it used the innermost one. A `Store` holds atomic values now, so make it with `NewStore` and pass the pointer: `go vet` reports a copy of one. See [Multiple Sessions per Request](./middleware/session.md#multiple-sessions-per-request).

- **`store.Get` After the Middleware**: A `store.Get(c)` after the session middleware has finished with the request, for example in a middleware in front of it once `c.Next()` returns, reads the session ID from the request again, or finds the session that an earlier `store.Get` of the request saved, as it does for a request the session middleware did not serve. For a visitor who came without a session ID it finds the one the middleware saved. It used to start a new session.

- **`SkipEmptySessions`**: Keeps a new session that holds no data out of the storage and out of the response, so clients that send no cookies, such as health checks and crawlers, stop leaving a record behind with every request. Off by default. See [Skipping Empty Sessions](./middleware/session.md#skipping-empty-sessions).

- **Storage Key Policy**: `StorageKeyPrefix` goes in front of the `session:` namespace and keeps the sessions of applications, environments or stores that share a storage apart (`myapp:session:<id>`), and `HashStorageKeys` stores each session under `session:` and the SHA-256 digest of its ID, so that what a backup or a leaked dump of the storage holds cannot be sent as a session cookie. Both are off by default. Choose prefixes so that none, followed by `session:`, is the start of another, and do not run a hashed and an unhashed store over one storage and prefix. See [Storage Keys](./middleware/session.md#storage-keys).

- **Lifetime Capped by `AbsoluteTimeout`**: Near the end of a session, a save keeps the record and sets the cookie only for the time that is left, never for less than one second, instead of for the full idle timeout. A save made less than a second before the deadline, or after it, therefore keeps them for that one second. The `Max-Age` of the cookie counts whole seconds and is rounded down, so with an `AbsoluteTimeout` equal to the `IdleTimeout` the first cookie of a session says one second less than the idle timeout. A session stored with a deadline keeps it on a store whose `AbsoluteTimeout` was turned off since: once it has passed, the session starts over without a deadline, and `store.GetByID` no longer finds it. Such a session also loads after the application starts again: `NewStore` registers `time.Time` and the key of the deadline with gob whatever `AbsoluteTimeout` is, where it registered them only for a store with the option, and a process without such a store answered every request of that session with a `500`. A `time.Time` value therefore needs no `RegisterType` any more.

- **Startup Checks**: A `Storage` that is a typed nil, such as an unset `*redis.Storage`, panics when the store is created instead of on the first request; a `Storage` next to a `Config.Store` is not used and not checked. A warning is logged for a session cookie that browsers may drop without a word: one whose `CookieDomain` has a port (`localhost:3000`), whose `CookiePath` has a `;`, or whose name in the `Extractor` has a space or a separator such as `:`. A warning is logged for a `__Host-` or `__Secure-` session cookie that breaks the rules browsers enforce for those prefixes; the configuration is still accepted. A warning is also logged when the config of a middleware sets an option the store owns next to a `Config.Store`, unless the store has the same value, since the option is not read from there: `HashStorageKeys`, `StorageKeyPrefix`, `Codec`, and also `Storage`, `Extractor`, `KeyGenerator`, the timeouts and the cookie options, which were ignored without a word before. A warning is logged as well when the config of the middleware leaves `SkipEmptySessions` off while the store has it.

- **Typed Reads and Expiry Getters**: `session.GetAs[V]` reads a value as a given type without a type assertion and accepts a `nil` session. `GetInto(key, &target)` on `Session` and `Middleware` fills a variable of yours instead, which spares a large value a copy, and reports `ErrKeyNotFound` for a missing key. `IdleTimeout()` and `AbsoluteExpiry()` on `Session` and `Middleware` report when a session ends.

- **Faster Sessions of Plain Values**: A session that holds nothing but strings, booleans, `[]byte`, numbers of the predeclared types and `time.Time` values, under keys of those types other than `[]byte`, is read and written without the decoder and the encoder `encoding/gob` builds for every stream, in the format `encoding/gob` writes, so releases with and without this read each other's sessions. A request that loads such a session, changes a value and saves it allocates 11 times instead of 193 and takes about a twelfth of the time. A session that holds a struct, a slice, a map or a value of a type you defined, such as `type UserID int`, is decoded and encoded by `encoding/gob`, as before. See [Custom Types](./middleware/session.md#custom-types).

- **Pluggable Codec**: `Config.Codec` stores each value of a session on its own, encoded by a `session.Codec`, instead of the whole session as one gob stream. A request then decodes only the values it reads, with `GetInto` or `GetAs`, straight into your types, a save encodes only the values that were set, and a type needs no `RegisterType`. `session.JSONCodec{}` uses `encoding/json`, and `session.NewCodec(name, marshal, unmarshal)` makes a codec of the functions of any other library, such as msgpack or CBOR. For a signed-in user with five values, a request that reads one allocates 15 times instead of 281. Off by default, and a store without a codec stores exactly what it stored before. Deploy a release that has it with the option off everywhere before you turn it on, since a release without it answers a record with a `500`. A session that a store without a codec stored is read as before and stays gob until it ends or is reset, so keep `RegisterType` for your types until those sessions have expired; a store that cannot read a record, because its codec differs or it has none, treats it as a session that does not exist and logs one warning; a `Destroy` or `Reset` in the request that named the record deletes it with the session started in its place, unless the session middleware of another store has loaded the record in that request, so a logout that reaches such an instance holds on the others, while a record whose cookie an earlier request replaced stays until it expires. With a codec the keys are strings, `Get` returns the generic form the codec decodes into an `any` (a `float64` for every JSON number), and a value is encoded when it is set. A codec decodes a value every time it is read, so it costs more than gob for a request that reads the same value many times, sets the same key many times, or keeps large strings or arrays of numbers in the session. `csrf.New` panics for a session store with a codec. See [Codecs and Typed Reads](./middleware/session.md#codecs-and-typed-reads).

For more details on these changes and migration instructions, check the [Session Middleware Migration Guide](./middleware/session.md#migration-guide).

### SSE

Fiber now includes an [SSE middleware](./middleware/sse.md) for Server-Sent Events. It handles native
`SendStreamWriter` setup, SSE response headers, event formatting, flushing, heartbeat comments, and
disconnect detection through flush errors while leaving application-level hubs, topics, replay stores, and
pub/sub bridges to user code or recipes.

`Handler` starts when the server begins to send the response body, after the middleware before the route has returned
from `c.Next()`. A stream begins with its `retry` field or, without one, an empty comment, which takes the response
header to the client, so that it sees the stream open before the first event. The server waits for `Handler` and
`OnClose` before it reuses the request. The middleware no longer sets `Connection: keep-alive`: an HTTP/1.1 connection
persists without it, and it went out next to the `Connection: close` the server sends when a connection ends with the
response. A response whose body is never sent, such as the answer to a `HEAD` request or one that another middleware
or the error handler replaced, runs neither, but `OnDiscard`, where work started for the stream can be stopped.

`WriteTimeout` cuts a client that keeps its connection open without reading, which makes a write block instead of
fail: once the server has been writing for that long, the connection is closed and the stream ends with
`sse.ErrWriteTimeout`. It bounds each write, not the wait for the next event, and while the stream is sent it takes
the place of the server's `WriteTimeout`, which bounds the whole response.

A shutdown of the app ends every open stream with `sse.ErrShutdown`, so a handler that watches `Done` or `Context()`
returns, and the shutdown, which waits for every connection to close, no longer waits for the clients to leave. The
middleware learns of it from the new `app.ShutdownSignal()` and from the server, which closes the `Done` channel of its
requests as its own shutdown begins. `KeepOpenOnShutdown` leaves a stream to its handler instead, for one that ends on
its own and that the shutdown should wait for.

`Stream.Event` rejects an `ID` that would not come back in `Last-Event-ID` as it was written, one that is not UTF-8 or
that holds an ASCII control character other than a tab, and like any failed write that ends the stream.
`Stream.ResetLastEventID` writes the empty `id` field that clears the client's last event ID, which an `Event` cannot
express.

### Timeout

The timeout middleware is now configurable. A new `Config` struct allows customizing the timeout duration, defining a handler that runs when a timeout occurs, and specifying errors to treat as timeouts. The `New` function now accepts a `Config` value instead of a duration.

**Behavioral changes:**

- **Status**: The default response for a timed-out handler is `503 Service Unavailable`, not `408 Request Timeout`. The request arrived complete and the handler is what is slow, whereas `408` means the server did not receive a complete request in time ([RFC 9110, Section 15.5.9](https://www.rfc-editor.org/rfc/rfc9110#section-15.5.9)) and tells the client it may send the request again, while the timed-out handler can still be running. Return `fiber.ErrRequestTimeout` (or `fiber.ErrGatewayTimeout` for a handler that waits on an upstream) from `OnTimeout` to keep or choose another status.
- **Immediate return on timeout**: The middleware now returns immediately when a timeout occurs, without waiting for the handler to finish. This is achieved through the new **Abandon mechanism** which marks the context as abandoned so it won't be returned to the pool while the handler is still running.
- **Context propagation**: The timeout context is properly propagated to the handler. Handlers can detect timeouts by listening on `c.Context().Done()` and return early.
- **Panic handling**: Panics in the handler are caught and converted to `500 Internal Server Error` responses.
- **Race-free design**: The implementation uses fasthttp's `TimeoutErrorWithResponse` combined with Fiber's Abandon mechanism to ensure complete race-freedom between the middleware, handler goroutine, and context pooling.
- **HEAD**: The timeout response to a `HEAD` request carries no body, on the default path and the `OnTimeout` path alike, so a client reading the connection does not take a body for the start of the next response.
- **Connection**: The timeout response is sent with `Connection: close`, and the connection is closed after it, so what the timed-out handler still writes there, with `c.End()` or after a hijack, no longer answers the next request on it. A body stream `OnTimeout` sets after the deadline is closed rather than left open.
- **Reclaim**: Once the timed-out handler has finished, the context is released and what the request left open is closed, as fasthttp's reset of a request does, which fasthttp never runs for such a request: the response body stream and multipart temp files are closed, and the `Locals` are removed, those that implement `io.Closer` closed first. The response body stream is closed before the context is released, so the `OnDiscard` of an [SSE](./middleware/sse.md) stream that was never sent still gets its request. If a handler called another app on its request, all of this waits until the handlers of both apps are done, whichever of them timed out. It also waits for a handler that a `fasthttp.TimeoutHandler` gave up on. A request on which a fasthttp route handler called `ctx.TimeoutError` is left to what that handler left running, and the timeout middleware does not answer over a timeout response such a handler sent first. A custom `Ctx` is reclaimed as well, and `ForceRelease` on a custom `Ctx` pools the custom context rather than the `DefaultCtx` it embeds. `ForceRelease` now does nothing for a context the timeout middleware reclaims, or one that is not abandoned. A reclaimed context serves no other request, so an application that releases timed-out contexts itself no longer hands one context to two requests, however late it does.
- **Nesting**: Under an enclosing timeout middleware whose deadline comes no later than its own, such as a shorter timeout on `app.Use`, the middleware runs the handler on the calling goroutine and leaves the timeout to the enclosing one. A shorter deadline set any other way, such as with `c.SetContext`, still times the request out with this middleware's response. Nested timeouts that fire together write one timeout response, from the first to answer. `ScheduleReclaim` may be armed more than once per request; the context is reclaimed once every abandoned goroutine has finished.
- **OnTimeout context**: When the deadline passes while the handler still runs, `OnTimeout` runs on a context of its own that carries the request, its locals, `c.Context()` and the response headers as they were when the handler started, so the timed-out handler can no longer change the response it writes. The request body, the matched route's parameters and `c.Next()` are not available there, and a panic in `OnTimeout` answers `500` as one in the handler does. After a handler that returned a timeout error itself, `OnTimeout` runs on the request's own context, with the response headers reset the same way, except for what keeps the response from caches: a `Cache-Control` such as `private`, and `Vary`.
- **OnTimeout streams**: The response sent in place of a body stream `OnTimeout` set after the deadline no longer carries the `Content-Length`, `Transfer-Encoding` or `Content-Encoding` of that stream, and a `206` without its range is answered with the default `503`. A file `OnTimeout` sends after a handler that returned a timeout error itself answers `HEAD` with the status of the `GET`.
- **Returned error**: When `OnTimeout` writes the response and returns `nil` while the handler still runs, the middleware returns `fiber.ErrServiceUnavailable`, so middleware before it, such as `compress`, `etag`, `cache` or `idempotency`, leaves the response to the timed-out handler. The client still receives the response `OnTimeout` wrote.

**New Ctx methods for the Abandon mechanism:**

- `Abandon()`: Marks the context as abandoned
- `IsAbandoned()`: Returns true if the context was abandoned
- `ForceRelease()`: Releases an abandoned context back to the pool (for advanced use)
- `ScheduleReclaim(handlerDone, cancel)`: Abandons the context and returns it to the pool by itself once the handler goroutine has finished and Fiber has released the context

**Migration:** Replace calls like `timeout.New(handler, 2*time.Second)` with `timeout.New(handler, timeout.Config{Timeout: 2 * time.Second})`.

## 🔌 Addons

In v3, Fiber introduced Addons: additional packages that can be used in Fiber.

### Retry

The Retry addon retries failed operations with exponential backoff and jitter.

A field of `retry.ExponentialBackoff` left at zero takes its default, also on a struct literal, so even the zero value calls the function and waits between the attempts as the default config does. A literal that sets only `MaxRetryCount` used to retry at once; it now waits too.

See the [retry documentation](addon/retry.md) for the current API, configuration and executable examples.

## 📋 Migration guide

To help with upgrades between Fiber versions, the Fiber CLI ships with a
`migrate` command:

```bash
go install github.com/gofiber/cli/fiber@latest
fiber migrate --to v3
```

### Options

- `-t, --to string` migrate to a specific version, e.g. `v3.0.0`
- `-f, --force` force migration even if already on that version
- `-s, --skip_go_mod` skip running `go mod tidy`, `go mod download`, and `go mod vendor`

### Changes Overview

- [🚀 App](#-app-1)
- [🎣 Hooks](#-hooks-1)
- [🚀 Listen](#-listen-1)
- [🗺 Router](#-router-1)
- [🧠 Context](#-context-1)
- [📎 Binding (was Parser)](#-parser)
- [🔄 Redirect](#-redirect-1)
- [🧾 Log](#-log-1)
- [🌎 Client package](#-client-package-1)
- [🛠️ Utils](#utils-migration)
- [🧬 Middlewares](#-middlewares-1)
  - [Important Change for Accessing Middleware Data](#important-change-for-accessing-middleware-data)
  - [BasicAuth](#basicauth-1)
  - [Cache](#cache-1)
  - [CORS](#cors-1)
  - [CSRF](#csrf-1)
  - [Filesystem](#filesystem-1)
  - [EnvVar](#envvar-1)
  - [Favicon](#favicon)
  - [Healthcheck](#healthcheck-1)
  - [Monitor](#monitor-1)
  - [Proxy](#proxy-1)
  - [Session](#session-1)

### 🚀 App

#### Static

Since we've removed `app.Static()`, you need to move methods to static middleware like the example below:

```go
// Before
app.Static("/", "./public")
app.Static("/prefix", "./public")
app.Static("/prefix", "./public", Static{
    Index: "index.htm",
})
app.Static("*", "./public/index.html")
```

```go
// After
app.Get("/*", static.New("./public"))
app.Get("/prefix*", static.New("./public"))
app.Get("/prefix*", static.New("./public", static.Config{
    IndexNames: []string{"index.htm", "index.html"},
}))
app.Get("*", static.New("./public/index.html"))
```

:::caution
You have to put `*` to the end of the route if you don't define static route with `app.Use`. Under a `/prefix*` or `/prefix+` route such as `/static*`, only `/static` and paths below `/static/` are served; `/static-v2/app.js` or `/staticapp.js` are no longer served. A route whose first parameter is a wildcard strips the text before it (`/assets/*.js` serves `app.js` for `/assets/app.js`). After a named parameter, a directory root takes the file name from the trailing wildcard (`/:lang/*` serves `app.js` for `/en/app.js`, and `//app.js` under `/:lang?/*` is `404`), and on a route with a named parameter but no trailing wildcard it serves nothing.
:::

The static middleware opens the name the router matched and does not percent-decode it a second time. Escapes the router keeps encoded, such as `%20`, stay encoded in the file name unless `UnescapePath` is enabled, and an escape of an unreserved character left in the routed path, which only a stray `%` can forge, is answered with `404` rather than decoded into a different file, so `/static/%%370rivate/secret.txt` never opens `private/secret.txt`. A path with an empty first segment, such as `//private/secret.txt` on a root mount, is `404` too, since the router keeps it apart from `/private/secret.txt`; [Static](./middleware/static.md) shows how to collapse a doubled slash for clients that send one. A path segment ending in a dot or a space is `404` as well, on every OS, since Windows and FAT volumes strip both when they open a file, and a path holding a character a case-folding filesystem can open as ASCII or leave out (`ſ`, `ı`, `İ`, the Kelvin sign, `ß`, `ẞ`, the ligatures such as `ﬁ`, U+037E, U+1FEF and default ignorables such as the soft hyphen, the zero-width non-joiner and joiner, and the variation selectors of emoji) or a `~` followed by a digit is `404` too, since a case-folding filesystem or an 8.3 short name opens another entry for it. A handler that changes the path before `static` on the same route no longer moves it off the route's prefix: such a path is `404`. With `StrictRouting`, which keeps `/x` and `/x/` apart, a directory requested without its trailing slash is redirected to it with `302 Found` and a file requested with one is `404`. With `Browse`, a directory listing links below the routed path rather than the request target; on a route whose prefix holds a parameter, such as `/:lang/*`, the file cache is then off for files and listings alike, and a prefix that holds `%`, `\`, `?`, `#` or a control character is `404`. See [Static](./middleware/static.md).

An empty root on disk is refused: `New` panics instead of serving the filesystem root, so an unset variable cannot expose every file the process can read; use `"."` for the working directory, and `FS` for an empty root that means the root of that file system. A directory root on disk is confined: a symbolic link that leaves it, and an absolute link even when it points inside, is handled like a missing file. Set `AllowSymlinksOutsideRoot` to follow such links. A file root, and a root given through `FS`, are not confined.

With `Compress`, the compressed copies are kept in memory. `app.Static()` wrote them next to the files, such as `app.js.fiber.gz` for `app.js`. The middleware neither looks for them nor updates them, so delete them; [Static](./middleware/static.md#serving-pre-compressed-files) has the command.

#### Trusted Proxies

We've renamed `EnableTrustedProxyCheck` to `TrustProxy` and moved `TrustedProxies` to `TrustProxyConfig`.

**Important:** To use proxy headers like `X-Forwarded-For` with `c.IP()`, you must configure **all** of `TrustProxy`, `ProxyHeader`, and a trusted proxy via `TrustProxyConfig`. If the proxy is not trusted (for example, if you set only `ProxyHeader` or only `TrustProxy` without configuring `TrustProxyConfig`), proxy headers are ignored and `c.IP()` will return the peer's address instead. For a header that holds a chain your proxy appends to, such as `X-Forwarded-For`, also enable `EnableIPValidation`: without it, `c.IP()` returns the whole chain, whose leading entries the client wrote, so a limiter or allowlist keyed on it sees a new client whenever the client changes them.

```go
// Before
app := fiber.New(fiber.Config{
    // EnableTrustedProxyCheck enables the trusted proxy check.
    EnableTrustedProxyCheck: true,
    // TrustedProxies is a list of trusted proxy IP ranges/addresses.
    TrustedProxies: []string{"0.8.0.0", "127.0.0.0/8", "::1/128"},
})
```

```go
// After
app := fiber.New(fiber.Config{
    // TrustProxy enables the trusted proxy check
    TrustProxy: true,
    // ProxyHeader specifies which header to read the real client IP from
    ProxyHeader: fiber.HeaderXForwardedFor,
    // Resolve one client IP from the X-Forwarded-For chain instead of the raw header
    EnableIPValidation: true,
    // TrustProxyConfig allows for configuring trusted proxies.
    TrustProxyConfig: fiber.TrustProxyConfig{
        // Proxies is a list of trusted proxy IP ranges/addresses.
        Proxies: []string{"0.8.0.0"},
        // Trust all loop-back IP addresses (127.0.0.0/8, ::1/128)
        Loopback: true,
        // Trust Unix domain socket connections
        UnixSocket: true,
    },
})
```

For detailed proxy configuration guidance, see the [reverse proxy guide](./guide/reverse-proxy.md).

### 🎣 Hooks

`OnShutdown` has been replaced by two hooks: `OnPreShutdown` and `OnPostShutdown`.
Use them to run cleanup code before and after the server shuts down. When handling
shutdown errors, register an `OnPostShutdown` hook and call `app.Listen()` in a goroutine.

```go
// Before
app.OnShutdown(func() {
    // Code to run before shutdown
})
```

```go
// After
app.Hooks().OnPreShutdown(func() error {
    // Code to run before shutdown
    return nil
})
```

### 🚀 Listen

The `Listen` helpers (`ListenTLS`, `ListenMutualTLS`, etc.) were removed. Use
`app.Listen()` with `fiber.ListenConfig` and a `tls.Config` when TLS is required.
Options such as `ListenerNetwork` and `UnixSocketFileMode` are now configured via
this struct. Prefer `TLSConfig` when you need full control, or use `CertFile` and
`CertKeyFile` for quick TLS setup.

```go
// Before
app.ListenTLS(":3000", "cert.pem", "key.pem")
```

```go
// After
app.Listen(":3000", fiber.ListenConfig{
    CertFile:    "./cert.pem",
    CertKeyFile: "./key.pem",
})
```

### 🗺 Router

#### Direct `net/http` handlers

Route registration helpers now accept native `net/http` handlers. Pass an
`http.Handler`, `http.HandlerFunc`, or compatible function directly to methods
such as `app.Get`, `Group`, or `RouteChain` and Fiber will adapt it at
registration time. Manual wrapping through the adaptor middleware is no longer
required for these common cases.

:::note Compatibility considerations
Adapted handlers stick to `net/http` semantics. They do not interact with `fiber.Ctx`
and are slower than native Fiber handlers because of the extra conversion layer. Use
them to ease migrations, but prefer Fiber handlers in performance-critical paths.
:::

Like `adaptor.HTTPHandler`, a directly registered handler, a `fasthttp.RequestHandler`
and a `func(*fasthttp.RequestCtx) error` included, is given the path the router
matched rather than the request line as it arrived, and a routed path with an empty
segment or an escaped slash, such as `//admin/x` or `/admin%2Fx`, or spelled other
than `net/http` would write it back, such as `/R%26D/x` for `/R&D/x`, is answered with
`404 Not Found`, since the handler would decode and clean it into a path no Fiber
middleware ran for. A `net/http` handler is answered with `400 Bad Request` for a path
whose `%` begins no escape, such as `/100%/x`, as `net/http`'s own server answers it.

An adapted handler reads the params of its route with `r.PathValue` and its path as
`r.Pattern`, and its `r.Context()` carries `c.Locals` and the values of `c.Context()`
and ends when the handler returns, rather than being the request's
`*fasthttp.RequestCtx`, which ends when the server shuts down (see the adaptor's
[notes and limitations](./middleware/adaptor.md#notes-and-limitations)).

A panic in an adapted handler no longer reaches the recover middleware, and no longer
takes the process down without it: the adaptor recovers it, logs it with its stack
and hands the `ErrorHandler` an error, which the default one answers with `500`, or
with the status of a `*fiber.Error` the handler panicked with. A
`StackTraceHandler` that reported such panics sees none of them; read the panic value
with `errors.Unwrap` and the stack with the error's `Stack()` method in the
`ErrorHandler` instead (see [Recover](./middleware/recover.md)).

```go
httpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
    if _, err := w.Write([]byte("served by net/http")); err != nil {
        panic(err)
    }
})

app.Get("/", httpHandler)
```

#### Middleware Registration

The signatures for [`Add`](#middleware-registration) and [`Route`](#route-chaining) have been changed.

To migrate [`Add`](#middleware-registration) you must change the `methods` in a slice.

```go
// Before
app.Add(fiber.MethodPost, "/api", myHandler)
```

```go
// After
app.Add([]string{fiber.MethodPost}, "/api", myHandler)
```

#### Mounting

The `Mount` method has been removed. Use the `Use` method instead.

```go
// Before
app.Mount("/api", apiApp)
```

```go
// After
app.Use("/api", apiApp)
```

#### Route Chaining

Refer to the [route chaining](#route-chaining) section for details on the new `RouteChain` helper. The `Route` function now matches its v2 behavior for prefix encapsulation.

```go
// Before
app.Route("/api", func(apiGrp Router) {
    apiGrp.Route("/user/:id?", func(userGrp Router) {
        userGrp.Get("/", func(c fiber.Ctx) error {
            // Get user
            return c.JSON(fiber.Map{"message": "Get user", "id": c.Params("id")})
        })
        userGrp.Post("/", func(c fiber.Ctx) error {
            // Create user
            return c.JSON(fiber.Map{"message": "User created"})
        })
    })
})
```

```go
// After
app.RouteChain("/api").RouteChain("/user/:id?").
    Get(func(c fiber.Ctx) error {
        // Get user
        return c.JSON(fiber.Map{"message": "Get user", "id": c.Params("id")})
    }).
    Post(func(c fiber.Ctx) error {
        // Create user
        return c.JSON(fiber.Map{"message": "User created"})
    })
```

### 🗺 RebuildTree

A new method rebuilds the route tree stack at runtime, so you can add routes while your application is running and make them available for use.

For more details, refer to the [app documentation](./api/app.md#rebuildtree):

#### Example Usage

```go
// Development only: register this route only where clients cannot reach it.
// Rebuilding the tree is not safe while other requests are served.
if os.Getenv("APP_ENV") == "development" {
    app.Get("/define", func(c fiber.Ctx) error {  // Define a new route dynamically
        app.Get("/dynamically-defined", func(c fiber.Ctx) error {  // Adding a dynamically defined route
            return c.SendStatus(http.StatusOK)
        })

        app.RebuildTree()  // Rebuild the route tree to register the new route

        return c.SendStatus(http.StatusOK)
    })
}
```

Note: Use this method with caution. It is **not** thread-safe and can be very performance-intensive, so use it sparingly, primarily in development mode, and never call it concurrently.

#### RemoveRoute

- **RemoveRoute**: Removes route by path

- **RemoveRouteByName**: Removes route by name

- **RemoveRouteFunc**: Removes route by a function having `*Route` parameter

For more details, refer to the [app documentation](./api/app.md#removeroute):

### 🧠 Context

Fiber v3 introduces several new features and changes to the Ctx interface.

- **ParamsInt**: Use `Params` with generic types.
- **QueryBool**: Use `Query` with generic types.
- **QueryFloat**: Use `Query` with generic types.
- **QueryInt**: Use `Query` with generic types.
- **Bind**: Now used for binding instead of view binding. Use `c.ViewBind()` for view binding.
- **SendFile**: The file name is taken literally and is no longer percent-decoded. With `UnescapePath` off, which is the default, a route parameter keeps the escapes the router keeps, so a handler such as `c.SendFile(filepath.Join(dir, c.Params("name")))` that served `my file.txt` for `/files/my%20file.txt`, `über.txt` for `/files/%C3%BCber.txt` or `100%.txt` for `/files/100%25.txt` now looks for the escaped name and answers `404 Not Found`. Enable `UnescapePath`, or decode the parameter with `url.PathUnescape`, and either way serve it through the `FS` option from an `os.OpenRoot` root, which refuses a decoded name that leaves the directory: on Windows, a backslash in the parameter, sent raw or as `%5C`, is a separator to `filepath.Join` (see [`SendFile`](./api/ctx.md#sendfile)). The same holds for `Download`.

In Fiber v3, the `Ctx` parameter in handlers is now an interface, which means the `*` symbol is no longer used. For example:

<details>
<summary>Example</summary>

**Before**:

```go
package main

import (
    "github.com/gofiber/fiber/v2"
)

func main() {
    app := fiber.New()

    // Route Handler with *fiber.Ctx
    app.Get("/", func(c *fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    app.Listen(":3000")
}
```

**After**:

```go
package main

import (
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    // Route Handler without *fiber.Ctx
    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    app.Listen(":3000")
}
```

**Explanation**:

In this example, the `Ctx` parameter in the handler is used as an interface (`fiber.Ctx`) instead of a pointer (`*fiber.Ctx`).

</details>

#### 📎 Parser

The `Parser` methods have changed significantly in Fiber v3.

##### Migration Instructions

1. **BodyParser**: Use `c.Bind().Body()` instead of `c.BodyParser()`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    app.Post("/user", func(c *fiber.Ctx) error {
        var user User
        if err := c.BodyParser(&user); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(user)
    })
    ```

    ```go
    // After
    app.Post("/user", func(c fiber.Ctx) error {
        var user User
        if err := c.Bind().Body(&user); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(user)
    })
    ```

    </details>

2. **ParamsParser**: Use `c.Bind().URI()` instead of `c.ParamsParser()`. The struct tag has also changed from `params` to `uri`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    type Params struct {
        ID int `params:"id"`
    }

    app.Get("/user/:id", func(c *fiber.Ctx) error {
        var params Params
        if err := c.ParamsParser(&params); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(params)
    })
    ```

    ```go
    // After
    type Params struct {
        ID int `uri:"id"`
    }

    app.Get("/user/:id", func(c fiber.Ctx) error {
        var params Params
        if err := c.Bind().URI(&params); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(params)
    })
    ```

    </details>

3. **QueryParser**: Use `c.Bind().Query()` instead of `c.QueryParser()`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    app.Get("/search", func(c *fiber.Ctx) error {
        var query Query
        if err := c.QueryParser(&query); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(query)
    })
    ```

    ```go
    // After
    app.Get("/search", func(c fiber.Ctx) error {
        var query Query
        if err := c.Bind().Query(&query); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(query)
    })
    ```

    </details>

4. **CookieParser**: Use `c.Bind().Cookie()` instead of `c.CookieParser()`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    app.Get("/cookie", func(c *fiber.Ctx) error {
        var cookie Cookie
        if err := c.CookieParser(&cookie); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(cookie)
    })
    ```

    ```go
    // After
    app.Get("/cookie", func(c fiber.Ctx) error {
        var cookie Cookie
        if err := c.Bind().Cookie(&cookie); err != nil {
            return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
        }
        return c.JSON(cookie)
    })
    ```

    </details>

#### 🔄 Redirect

Fiber v3 adds new redirect methods and improves existing ones.

##### Migration Instructions

1. **RedirectToRoute**: Use `c.Redirect().Route()` instead of `c.RedirectToRoute()`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    app.Get("/old", func(c *fiber.Ctx) error {
        return c.RedirectToRoute("newRoute")
    })
    ```

    ```go
    // After
    app.Get("/old", func(c fiber.Ctx) error {
        return c.Redirect().Route("newRoute")
    })
    ```

    </details>

2. **RedirectBack**: Use `c.Redirect().Back()` instead of `c.RedirectBack()`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    app.Get("/back", func(c *fiber.Ctx) error {
        return c.RedirectBack()
    })
    ```

    ```go
    // After
    app.Get("/back", func(c fiber.Ctx) error {
        return c.Redirect().Back()
    })
    ```

    </details>

3. **Redirect**: Use `c.Redirect().To()` instead of `c.Redirect()`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    app.Get("/old", func(c *fiber.Ctx) error {
        return c.Redirect("/new")
    })
    ```

    ```go
    // After
    app.Get("/old", func(c fiber.Ctx) error {
        return c.Redirect().To("/new")
    })
    ```

    </details>

#### 🧾 Log

The `ConfigurableLogger` and `AllLogger` interfaces now use generics. You can specify the underlying logger type when implementing these interfaces. While `any` can be used for maximum flexibility in some contexts, when retrieving the concrete logger via `log.DefaultLogger`, you must specify the exact underlying logger type, for example `log.DefaultLogger[*MyLogger]().Logger()`.

### 🌎 Client package

Fiber v3 introduces a completely rebuilt client package, with new features such as Cookiejar and request/response hooks.

#### New Features

- **Cookiejar**: Manage cookies automatically.
- **Request/Response Hooks**: Customize request and response handling.
- **Improved Error Handling**: Better error management and reporting.

#### Migration Instructions

**Import Path**:

Update the import path to the new client package.

<details>
<summary>Before</summary>

```go
import "github.com/gofiber/fiber/v2/client"
```

</details>

<details>
<summary>After</summary>

```go
import "github.com/gofiber/fiber/v3/client"
```

</details>

**Common migrations**:

1. **Shared defaults instead of per-call mutation**: Move headers and timeouts into the reusable client and override with `client.Config` when needed.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    status, body, errs := fiber.Get("https://api.example.com/users").
        Set("Authorization", "Bearer "+token).
        Timeout(5 * time.Second).
        String()
    if len(errs) > 0 {
        return fmt.Errorf("request failed: %v", errs)
    }
    fmt.Println(status, body)
    ```

    ```go
    // After
    cli := client.New().
        AddHeader("Authorization", "Bearer "+token).
        SetTimeout(5 * time.Second)

    resp, err := cli.Get("https://api.example.com/users")
    if err != nil {
        return err
    }
    defer resp.Close()
    fmt.Println(resp.StatusCode(), resp.String())
    ```

    </details>

2. **Body handling**: Replace `Agent.JSON(...).Struct(&dst)` with request bodies through `client.Config` (or `Request.SetJSON`) and decode the response via `Response.JSON`.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    var created user
    status, _, errs := fiber.Post("https://api.example.com/users").
        JSON(payload).
        Struct(&created)
    if len(errs) > 0 {
        return fmt.Errorf("request failed: %v", errs)
    }
    fmt.Println(status, created)
    ```

    ```go
    // After
    cli := client.New()

    resp, err := cli.Post("https://api.example.com/users", client.Config{
        Body: payload,
    })
    if err != nil {
        return err
    }
    defer resp.Close()

    var created user
    if err := resp.JSON(&created); err != nil {
        return fmt.Errorf("decode failed: %w", err)
    }
    fmt.Println(resp.StatusCode(), created)
    ```

    </details>

3. **Path and query parameters**: Use the new path/query helpers instead of manually formatting URLs.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    code, body, errs := fiber.Get(fmt.Sprintf("https://api.example.com/users/%s", id)).
        QueryString("active=true").
        String()
    if len(errs) > 0 {
        return fmt.Errorf("request failed: %v", errs)
    }
    fmt.Println(code, body)
    ```

    ```go
    // After
    cli := client.New().SetBaseURL("https://api.example.com")
    resp, err := cli.Get("/users/:id", client.Config{
        PathParam: map[string]string{"id": id},
        Param:     map[string]string{"active": "true"},
    })
    if err != nil {
        return err
    }
    defer resp.Close()
    fmt.Println(resp.StatusCode(), resp.String())
    ```

    </details>

4. **Agent helpers**: `Agent.Bytes`, `AcquireAgent`, and `Agent.Parse` have been removed. Reuse a `client.Client` instance (or pool requests/responses directly) and access response data through the new typed helpers.

    <details>
    <summary>Example</summary>

    ```go
    // Before
    agent := fiber.AcquireAgent()
    status, body, errs := agent.Get("https://api.example.com/users").Bytes()
    fiber.ReleaseAgent(agent)
    if len(errs) > 0 {
        return fmt.Errorf("request failed: %v", errs)
    }

    var users []user
    if err := fiber.Parse(body, &users); err != nil {
        return fmt.Errorf("parse failed: %w", err)
    }
    fmt.Println(status, len(users))
    ```

    ```go
    // After
    cli := client.New()
    resp, err := cli.Get("https://api.example.com/users")
    if err != nil {
        return err
    }
    defer resp.Close()

    var users []user
    if err := resp.JSON(&users); err != nil {
        return fmt.Errorf("decode failed: %w", err)
    }
    fmt.Println(resp.StatusCode(), len(users))
    ```

    :::tip
    If you need pooling, use `client.AcquireRequest`, `client.AcquireResponse`, and their corresponding release functions around a long-lived `client.Client` instead of the removed agent pool.
    :::

    </details>

5. **Fiber-level shortcuts**: The `fiber.Get`, `fiber.Post`, and similar top-level helpers are no longer exposed from the main module. Use the client package equivalents (`client.Get`, `client.Post`, etc.) which call the shared default client (or pass your own client instance for custom defaults).

    <details>
    <summary>Example</summary>

    ```go
    // Before
    status, body, errs := fiber.Get("https://api.example.com/health").String()
    if len(errs) > 0 {
        return fmt.Errorf("request failed: %v", errs)
    }
    fmt.Println(status, body)
    ```

    ```go
    // After
    resp, err := client.Get("https://api.example.com/health")
    if err != nil {
        return err
    }
    defer resp.Close()

    fmt.Println(resp.StatusCode(), resp.String())
    ```

    :::note
    The `client.Get`/`client.Post` helpers use `client.C()` (the default shared client). For custom defaults, construct a client with `client.New()` and invoke its methods instead.
    :::

    </details>

#### Complete API Migration Reference

<details>
<summary>Click to expand full v2 → v3 API mapping tables</summary>

##### Core Concepts

| Description | v2 | v3 |
|-------------|----|----|
| Import | `github.com/gofiber/fiber/v2` | `github.com/gofiber/fiber/v3/client` |
| Client Concept | `*fiber.Agent` | `*client.Client` + `*client.Request` |
| Response Concept | `(code int, body []byte, errs []error)` | `(*client.Response, error)` |

##### Client/Agent Creation

| Description | v2 | v3 |
|-------------|----|----|
| Create Agent/Client | `fiber.AcquireAgent()` | `client.New()` |
| Get from pool | `fiber.AcquireAgent()` | `client.AcquireRequest()` |
| Release | `fiber.ReleaseAgent(a)` | `client.ReleaseRequest(req)` |
| With fasthttp.Client | - | `client.NewWithClient(c)` |
| With HostClient | - | `client.NewWithHostClient(hc)` |
| With LBClient | - | `client.NewWithLBClient(lb)` |
| Get Request object | `a.Request()` | `c.R()` |
| Default client | - | `client.C()` |
| Replace default | - | `client.Replace(c)` |

##### HTTP Methods

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| GET | `fiber.Get(url)` | `c.Get(url, cfg...)` | `req.Get(url)` |
| POST | `fiber.Post(url)` | `c.Post(url, cfg...)` | `req.Post(url)` |
| PUT | `fiber.Put(url)` | `c.Put(url, cfg...)` | `req.Put(url)` |
| PATCH | `fiber.Patch(url)` | `c.Patch(url, cfg...)` | `req.Patch(url)` |
| DELETE | `fiber.Delete(url)` | `c.Delete(url, cfg...)` | `req.Delete(url)` |
| HEAD | `fiber.Head(url)` | `c.Head(url, cfg...)` | `req.Head(url)` |
| OPTIONS | - | `c.Options(url, cfg...)` | `req.Options(url)` |
| Custom | - | `c.Custom(url, method, cfg...)` | `req.Custom(url, method)` |

##### URL & Method

| Description | v2 | v3 |
|-------------|----|----|
| Set URL | `req.SetRequestURI(url)` | `req.SetURL(url)` |
| Get URL | `req.URI().String()` | `req.URL()` |
| Set Method | `req.Header.SetMethod(method)` | `req.SetMethod(method)` |
| Set Base URL | - | `c.SetBaseURL(url)` |

##### Request Execution & Response

| Description | v2 | v3 |
|-------------|----|----|
| Parse Request | `a.Parse()` | Not needed |
| Execute (bytes) | `a.Bytes()` → `(code, body, errs)` | `req.Send()` → `(*Response, error)` |
| Execute (string) | `a.String()` | `resp.String()` |
| Execute (struct) | `a.Struct(&v)` | `resp.JSON(&v)` / `resp.XML(&v)` |
| Status Code | Return value `code` | `resp.StatusCode()` |
| Status Text | - | `resp.Status()` |
| Body (bytes) | Return value `body` | `resp.Body()` |
| Response Header | `resp.Header.Peek(key)` | `resp.Header(key)` |
| All Headers | `resp.Header.VisitAll(fn)` | `resp.Headers()` |
| Cookies | - | `resp.Cookies()` |
| Save to file | - | `resp.Save(path)` |
| Close | - | `resp.Close()` |

##### Headers

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| Set Header | `a.Set(k, v)` | `c.SetHeader(k, v)` | `req.SetHeader(k, v)` |
| Add Header | `a.Add(k, v)` | `c.AddHeader(k, v)` | `req.AddHeader(k, v)` |
| Multiple Headers | - | `c.SetHeaders(map)` | `req.SetHeaders(map)` |
| Bytes variants | `a.SetBytesK/V/KV()` | - | - |

##### User-Agent, Referer, Content-Type, Host

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| User-Agent | `a.UserAgent(ua)` | `c.SetUserAgent(ua)` | `req.SetUserAgent(ua)` |
| Referer | `a.Referer(ref)` | `c.SetReferer(ref)` | `req.SetReferer(ref)` |
| Content-Type | `a.ContentType(ct)` | - | `req.SetHeader("Content-Type", ct)` |
| Host | `a.Host(host)` | - | `req.SetHeader("Host", host)` |
| Connection Close | `a.ConnectionClose()` | - | `req.SetHeader("Connection", "close")` |

##### Cookies

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| Set Cookie | `a.Cookie(k, v)` | `c.SetCookie(k, v)` | `req.SetCookie(k, v)` |
| Multiple | `a.Cookies(k1, v1, ...)` | `c.SetCookies(map)` | `req.SetCookies(map)` |
| With Struct | - | `c.SetCookiesWithStruct(v)` | `req.SetCookiesWithStruct(v)` |
| Cookie Jar | - | `c.SetCookieJar(jar)` | - |

:::caution Cookie jar path scoping
`CookieJar.Set(uri, cookies...)` scopes a cookie that carries no usable `Path` attribute to the request URI's [RFC 6265 §5.1.4](https://datatracker.ietf.org/doc/html/rfc6265#section-5.1.4) default-path, matching how a `Set-Cookie` received for that URI is stored. A cookie set against `/a/b` with no `Path` is scoped to `/a`, not to the whole host, so it is no longer sent to `/other`.

Set `Path` explicitly to keep a cookie host-wide:

```go
c := fasthttp.AcquireCookie()
c.SetKey("session")
c.SetValue(token)
c.SetPath("/") // without this, the scope comes from uri's directory
jar.Set(uri, c)
```

`SetByHost`, `SetKeyValue` and `SetKeyValueBytes` take no URI, so they have no request path to derive a scope from and continue to store such cookies at `/`.
:::

##### Query Parameters

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| Query String | `a.QueryString(qs)` | - | - |
| Add Param | - | `c.AddParam(k, v)` | `req.AddParam(k, v)` |
| Set Param | - | `c.SetParam(k, v)` | `req.SetParam(k, v)` |
| With Struct | - | `c.SetParamsWithStruct(v)` | `req.SetParamsWithStruct(v)` |

##### Path Parameters (NEW)

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| Set Path Param | - | `c.SetPathParam(k, v)` | `req.SetPathParam(k, v)` |
| Multiple | - | `c.SetPathParams(map)` | `req.SetPathParams(map)` |
| With Struct | - | `c.SetPathParamsWithStruct(v)` | `req.SetPathParamsWithStruct(v)` |

##### Request Body

| Description | v2 | v3 |
|-------------|----|----|
| Body (bytes) | `a.Body(body)` | `req.SetRawBody(body)` |
| Body (string) | `a.BodyString(body)` | `req.SetRawBody([]byte(body))` |
| Body Stream | `a.BodyStream(r, size)` | - |
| JSON | `a.JSON(v)` | `req.SetJSON(v)` |
| XML | `a.XML(v)` | `req.SetXML(v)` |
| CBOR (NEW) | - | `req.SetCBOR(v)` |

##### Form Data

| Description | v2 | v3 |
|-------------|----|----|
| Create Args | `fiber.AcquireArgs()` | Direct on Request |
| Send Form | `a.Form(args)` | `req.SetFormData(k, v)` |
| Add Form Data | `args.Set(k, v)` | `req.AddFormData(k, v)` |
| With Map | - | `req.SetFormDataWithMap(map)` |
| With Struct | - | `req.SetFormDataWithStruct(v)` |

##### File Upload

| Description | v2 | v3 |
|-------------|----|----|
| Multipart Form | `a.MultipartForm(args)` | Automatic |
| Boundary | `a.Boundary(b)` | `req.SetBoundary(b)` |
| Send File | `a.SendFile(f, field...)` | `req.AddFile(path)` |
| Multiple Files | `a.SendFiles(...)` | `req.AddFiles(files...)` |
| With Reader | - | `req.AddFileWithReader(name, r)` |
| FileData | `a.FileData(files...)` | `req.AddFiles(files...)` |

##### Timeout & TLS

| Description | v2 | v3 (Client) | v3 (Request) |
|-------------|----|----|--------------|
| Timeout | `a.Timeout(d)` | `c.SetTimeout(d)` | `req.SetTimeout(d)` |
| Max Redirects | `a.MaxRedirectsCount(n)` | Via Config | `req.SetMaxRedirects(n)` |
| TLS Config | `a.TLSConfig(cfg)` | `c.SetTLSConfig(cfg)` | - |
| Skip Verify | `a.InsecureSkipVerify()` | Via `tls.Config` (turns certificate checks off; for local testing only) | - |
| Certificates | - | `c.SetCertificates(...)` | - |
| Root Cert | - | `c.SetRootCertificate(path)` | - |

##### JSON/XML Encoder

| Description | v2 | v3 |
|-------------|----|----|
| JSON Encoder | `a.JSONEncoder(fn)` | `c.SetJSONMarshal(fn)` |
| JSON Decoder | `a.JSONDecoder(fn)` | `c.SetJSONUnmarshal(fn)` |
| XML Encoder | - | `c.SetXMLMarshal(fn)` |
| XML Decoder | - | `c.SetXMLUnmarshal(fn)` |
| CBOR (NEW) | - | `c.SetCBORMarshal/Unmarshal(fn)` |

##### Authentication

| Description | v2 | v3 |
|-------------|----|----|
| Basic Auth | `a.BasicAuth(user, pass)` | Via Header (Base64) |

##### Debug & Retry

| Description | v2 | v3 |
|-------------|----|----|
| Debug | `a.Debug(w...)` | `c.Debug()` |
| Disable Debug | - | `c.DisableDebug()` |
| Logger | - | `c.SetLogger(logger)` |
| Retry | `a.RetryIf(fn)` | `c.SetRetryConfig(cfg)` |

##### Reuse & Reset

| Description | v2 | v3 |
|-------------|----|----|
| Reuse Agent | `a.Reuse()` | Use pool |
| Reset Client | - | `c.Reset()` |
| Dest Buffer | `a.Dest(dest)` | - |

##### NEW in v3

| Feature | v3 API |
|---------|--------|
| Request Hooks | `c.AddRequestHook(fn)` |
| Final Request Hooks | `c.AddFinalRequestHook(fn)` |
| Response Hooks | `c.AddResponseHook(fn)` |
| Proxy | `c.SetProxyURL(url)` |
| Context | `req.SetContext(ctx)` |
| Dial Function | `c.SetDial(fn)` |
| Raw Request | `req.RawRequest` |
| Raw Response | `resp.RawResponse` |

##### Key Differences

1. **Architecture**: v2 `Agent` → v3 separate `Client`, `Request`, `Response`
2. **Error Handling**: v2 `[]error` → v3 single `error`
3. **Response**: v2 tuple `(code, body, errs)` → v3 `*Response` object
4. **No Parse()**: v3 auto-initializes requests
5. **Hooks**: v3 adds request/response middleware
6. **Path Params**: v3 native `:param` support
7. **Cookie Jar**: v3 built-in session management
8. **CBOR**: v3 adds CBOR encoding
9. **Context**: v3 native cancellation support
10. **Iterators**: v3 uses `iter.Seq2` for collections
11. **Bytes variants removed**: v2 `*Bytes*` methods gone

</details>

### 🛠️ Utils {#utils-migration}

Fiber v3 removes the in-repo `utils` package in favor of the external [`github.com/gofiber/utils/v2`](https://github.com/gofiber/utils) module.

1. Replace imports:

```go
- import "github.com/gofiber/fiber/v2/utils"
+ import "github.com/gofiber/utils/v2"
```

1. Review function changes:

| v2 function | v3 replacement |
| --- | --- |
| `AssertEqual` | removed; use testing libraries like [`github.com/stretchr/testify/assert`](https://pkg.go.dev/github.com/stretchr/testify/assert) |
| `ToLowerBytes` | `utils.ToLowerBytes` |
| `ToUpperBytes` | `utils.ToUpperBytes` |
| `TrimRightBytes` | `utils.TrimRight` |
| `TrimLeftBytes` | `utils.TrimLeft` |
| `TrimBytes` | `utils.Trim` |
| `EqualFoldBytes` | `utils.EqualFold` |
| `UUID` | `utils.UUID` |
| `UUIDv4` | `utils.UUIDv4` |
| `FunctionName` | `utils.FunctionName` |
| `GetArgument` | `utils.GetArgument` |
| `IncrementIPRange` | `utils.IncrementIPRange` |
| `ConvertToBytes` | `utils.ConvertToBytes` |
| `CopyString` | `utils.CopyString` |
| `CopyBytes` | `utils.CopyBytes` |
| `ByteSize` | `utils.ByteSize` |
| `ToString` | `utils.ToString` |
| `UnsafeString` | `utils.UnsafeString` |
| `UnsafeBytes` | `utils.UnsafeBytes` |
| `GetString` | removed; use `utils.ToString` or the standard library |
| `GetBytes` | removed; use `utils.CopyBytes` or `[]byte(s)` |
| `ImmutableString` | removed; strings are already immutable |
| `GetMIME` | `utils.GetMIME` |
| `ParseVendorSpecificContentType` | `utils.ParseVendorSpecificContentType` |
| `StatusMessage` | `utils.StatusMessage` |
| `IsIPv4` | `utils.IsIPv4` |
| `IsIPv6` | `utils.IsIPv6` |
| `ToLower` | `utils.ToLower` |
| `ToUpper` | `utils.ToUpper` |
| `TrimLeft` | `strings.TrimLeft` |
| `Trim` | `strings.Trim` |
| `TrimRight` | `strings.TrimRight` |
| `EqualFold` | `strings.EqualFold` |
| `StartTimeStampUpdater` | `utils.StartTimeStampUpdater` (new `utils.Timestamp` provides the current value) |

1. Update your code. For example:

```go
// v2
import oldutils "github.com/gofiber/fiber/v2/utils"

func demo() {
    b := oldutils.TrimBytes([]byte(" fiber "))
    id := oldutils.UUIDv4()
    s := oldutils.GetString([]byte("foo"))
}

// v3
import (
    "github.com/gofiber/utils/v2"
    "strings"
)

func demo() {
    s := utils.TrimSpace(" fiber ")
    id := utils.UUIDv4()
    str := utils.ToString([]byte("foo"))
    t := strings.TrimRight("bar  ", " ")
}
```

The `github.com/gofiber/utils/v2` module also introduces new helpers like `ParseInt`, `ParseUint`, `Walk`, `ReadFile`, and `Timestamp`.

### 🧬 Middlewares

#### Important Change for Accessing Middleware Data

**Change:** In Fiber v2, some middlewares set data in `c.Locals()` using string keys (e.g., `c.Locals("requestid")`). In Fiber v3, to follow Go's context best practices and prevent key collisions, these middlewares now store their specific data in the request's context using unexported keys of custom types.

**Impact:** Directly accessing these middleware-provided values via `c.Locals("some_string_key")` will no longer work.

**Migration Action:**
The `ContextKey` configuration option has been removed from all middlewares. Values are no longer stored under user-defined keys. You must update your code to use the dedicated exported functions provided by each affected middleware to retrieve its data from the context.

**Examples of new helper functions to use:**

- `requestid.FromContext(c)`
- `csrf.TokenFromContext(c)`
- `csrf.HandlerFromContext(c)`
- `session.FromContext(c)`
- `basicauth.UsernameFromContext(c)`
- `keyauth.TokenFromContext(c)`

**For logging these values:**
The recommended approach is to use the `CustomTags` feature of the Logger middleware, which allows you to call these specific `FromContext` functions. Refer to the [Logger section in "What's New"](#logger) for detailed examples.

:::note
If you were manually setting and retrieving your own application-specific values in `c.Locals()` using string keys, that functionality remains unchanged. This change specifically pertains to how Fiber's built-in (and some contrib) middlewares expose their data.
:::

#### BasicAuth

The `Authorizer` callback now receives the current request context. Update custom
functions from:

```go
Authorizer: func(user, pass string) bool {
    // v2 style
    return checkCredentials(user, pass) // look up a stored hash, compare in constant time
}
```

to:

```go
Authorizer: func(user, pass string, _ fiber.Ctx) bool {
    // v3 style with access to the Fiber context
    return checkCredentials(user, pass) // look up a stored hash, compare in constant time
}
```

Passwords configured for BasicAuth must now be pre-hashed. If no prefix is supplied the middleware expects a SHA-256 digest encoded in hex or base64. Common prefixes like `{SHA256}` and `{SHA512}` and bcrypt strings are also supported. Plaintext passwords are no longer accepted. Unauthorized responses also include a `Vary: Authorization` header for correct caching behavior.

You can also set the optional `HeaderLimit` and `Charset`
options to further control authentication behavior.

#### KeyAuth

The keyauth middleware was updated to introduce a configurable `Realm` field for the `WWW-Authenticate` header.
The old string-based `KeyLookup` configuration has been replaced with an `Extractor` field, and the `AuthScheme` field has been removed. The auth scheme is now inferred from the extractor used (e.g., `extractors.FromAuthHeader`). Use the helpers of the shared [`extractors`](#-extractors-package) package, such as `extractors.FromHeader`, `extractors.FromAuthHeader`, or `extractors.FromCookie`, to define where the key should be retrieved from. Multiple sources can be combined with `extractors.Chain`.
New `Challenge`, `Error`, `ErrorDescription`, `ErrorURI`, and `Scope` options let you customize challenge responses, include Bearer error parameters, and specify required scopes. `ErrorURI` values are validated as absolute, credentials containing whitespace are rejected, and when multiple authorization extractors are chained, all schemes are advertised in the `WWW-Authenticate` header. The middleware defers emitting `WWW-Authenticate` until a 401 status is final, and `extractors.FromAuthHeader` requires one or more spaces after the scheme and validates the credential as `token68`.

```go
// Before
app.Use(keyauth.New(keyauth.Config{
    KeyLookup: "header:Authorization",
    AuthScheme: "Bearer",
    Validator: validateAPIKey,
}))

// After
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromAuthHeader("Bearer"),
    Validator: validateAPIKey,
}))
```

Combine multiple sources with `extractors.Chain()` when needed.

#### Cache

The deprecated `Store` and `Key` fields were removed. Use `Storage` and
`KeyGenerator` instead to configure caching backends and cache keys.

Defaults also changed: the middleware now emits `Cache-Control` headers, the default `Expiration` increased to `5 minutes` (from `1 minute`), and a new `MaxBytes` limit of `1 MB` (previously unlimited) now caps cached payloads, whether or not you pass a `Config`.

With `StreamRequestBody`, the default key reads the body of every request in `Methods` that declares one, a `GET` included, where it read only the body of a `QUERY`: the handler finds that body in `c.Body()`, and `c.Request().BodyStream()` returns `nil`. A chunked body, or one declaring more than `BodyLimit`, is still left unread and passes the cache by.

To restore v2 behavior:

- Set `DisableCacheControl` to `true` to suppress automatic `Cache-Control` headers.
- Configure `Expiration` to `1*time.Minute`.
- Set `DisableMaxBytes` to `true` (or `MaxBytes` to a higher value) when caching large responses.
- Disable structured key dimensions as needed (for example `DisableQueryKeys: true`), or provide a custom `KeyGenerator`.
- With `StreamRequestBody`, have `Next` skip the routes that read `c.Request().BodyStream()`, or set a `KeyGenerator` that leaves the body out.

Additional v3 cache key options:

- `Methods`: HTTP methods eligible for caching (default `GET`, `HEAD`)
- `DisableQueryKeys`: leave the query string out of keys (default `false`)
- `KeyHeaders`: request header allow-list for key partitioning
- `KeyCookies`: explicit cookie allow-list for key partitioning; the values are hashed in the key
- `KeyCredentialHeaders`: request headers that carry a client's credential; they partition entries like `KeyHeaders`, and hits on them are sent with `Cache-Control: private`
- `DisableVaryHeaders`: disable response `Vary` dimensions in lookup/storage partitioning (default `false`)

#### CORS

The CORS middleware has been updated to use slices instead of strings for the `AllowOrigins`, `AllowMethods`, `AllowHeaders`, and `ExposeHeaders` fields. Update your code as follows:

```go
// Before
app.Use(cors.New(cors.Config{
    AllowOrigins: "https://example.com,https://example2.com",
    AllowMethods: strings.Join([]string{fiber.MethodGet, fiber.MethodPost}, ","),
    AllowHeaders: "Content-Type",
    ExposeHeaders: "Content-Length",
}))

// After
app.Use(cors.New(cors.Config{
    AllowOrigins: []string{"https://example.com", "https://example2.com"},
    AllowMethods: []string{fiber.MethodGet, fiber.MethodPost},
    AllowHeaders: []string{"Content-Type"},
    ExposeHeaders: []string{"Content-Length"},
}))
```

#### Redirect

- **Ordered rules**: `Rules map[string]string` is deprecated in favor of `RuleList []Rule`. A map has no order, so which rule answered a path two rules both matched could not be expressed by the author. Rules in a `RuleList` are tried in the order written and the first match wins, exactly as routes are matched.

```go
// Before
app.Use(redirect.New(redirect.Config{
    Rules: map[string]string{
        "/old":   "/new",
        "/old/*": "/new/$1",
    },
}))

// After
app.Use(redirect.New(redirect.Config{
    RuleList: []redirect.Rule{
        {From: "/old", To: "/new"},
        {From: "/old/*", To: "/new/$1"},
    },
}))
```

`Rules` keeps working for the whole of v3. Its order is now decided by a documented heuristic rather than by analyzing each pattern: most path text pinned before the first `*`, then most path text overall, then fewest asterisks, then the key. Configurations written with path text and `*` are unaffected; rules relying on regular-expression syntax beyond `*` may order differently, and `RuleList` gives exact control. Setting both fields panics.

Fiber now also warns at startup when a rule can never fire because an earlier one matches every path it does.

- **A rule matches the whole path**: both ends of the pattern are anchored, so a rule no longer matches just a suffix of the path, and an alternation such as `/a|/b` cannot match by prefix or suffix alone (#4476).

- **A capture cannot leave the target's path**: a rule whose composed location holds more `.` or `..` segments than its target is skipped for that request, so `{From: "/@*", To: "https://cdn.example.com/public/$1"}` no longer sends `/@../other/x` to `https://cdn.example.com/public/../other/x`.

- **A capture may no longer stand inside a target's authority**, which covers the host, the port and any userinfo: `"https://$1.cdn.example.com/"`, `"https://cdn.example.com:$1"` and `"https://$1"` are refused at startup with a warning, and those rules never fire. Whether such a value was safe depended on percent-decoding, IDNA mapping, numeric labels read as IPv4 addresses, IPv6 brackets and userinfo, and each of those was a way to move the host somewhere the target did not name. A capture in the path, query or fragment is unchanged. Where the destination host genuinely varies, pick it in a handler and use `c.Redirect()`, where the value is yours to validate.

- **A capture is percent-encoded again under `UnescapePath`**: with `UnescapePath` the router decodes the path a rule reads, and what the rule captured was placed in the `Location` decoded, so an escaped `?`, `#` or `%` became the syntax of the URL the client was sent to. `{From: "/old/*", To: "/new/$1"}` redirected `/old/a%3Fb` to `/new/a?b`, and `/old/100%25` to `/new/100%`, which is not a URI reference ([RFC 9110, Section 10.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-10.2.2)). A decoded capture is data, and data is escaped when a URI is produced from it ([RFC 3986, Section 2.4](https://www.rfc-editor.org/rfc/rfc3986#section-2.4)): it is now escaped again before it is placed, each segment as `url.PathEscape` escapes one, and both requests go where they go without `UnescapePath`, to `/new/a%3Fb` and `/new/100%25`. In the query of a target `&`, `=` and `+` are escaped as well, so a capture cannot add a parameter: `{From: "/old/*", To: "/find?q=$1"}` redirects `/old/a%26b=c` to `/find?q=a%26b%3Dc`, where it sent `/find?q=a&b=c`. That part holds without `UnescapePath` too, for `;` as well: `/old/a&b=c` is redirected to `/find?q=a%26b%3Dc` and `/old/c++` to `/find?q=c%2B%2B`, so a target such as `/find?$1` no longer takes a whole query out of the path. A decoded tab, space or backslash is sent as its escape too. Such a byte used to be deleted, trimmed or folded into a slash before the location was checked, so `/api/%09/evil.com` under `{From: "/api/*", To: "/$1"}` now redirects to `/%09/evil.com` and no longer to `/evil.com`, and a request skipped for the `..` segment that byte would have left is redirected to a location that holds the escape. The decoded path does not tell how the client spelled a reserved character, so `!'()*,;` are escaped even where the client sent them as they are.

- **A relative `Location` never starts with a segment that holds a colon**: it gets a `./` in front, as [RFC 3986, Section 4.2](https://www.rfc-editor.org/rfc/rfc3986#section-4.2) requires. `{From: "/r/*", To: "$1"}` redirects `/r/10:30` to `./10:30`, where the `10:30` it sent is no URI reference. What a capture holds that no URI can is percent-encoded as `Redirect().To()` does it: `{From: "/old/*", To: "/new/$1"}` redirects `/old/100%` to `/new/100%25`.

- **The request's query is appended as it was received**: it used to be written back from the parsed arguments, which spelled it anew. `/old?a=1;b=2` was redirected to `/new?a=1%3Bb%3D2`, a `%20` became `+`, an empty parameter was dropped and the hex digits of an escape were upper-cased. A reserved character and its escape do not stand for the same thing ([RFC 3986, Section 2.2](https://www.rfc-editor.org/rfc/rfc3986#section-2.2)), so a query that is signed, or read by other rules than a form's, did not survive the redirect. A change made ahead of the middleware is still carried: through `c.RequestCtx().QueryArgs()` as fasthttp serializes the changed arguments, as the proxy forwards them, and through `c.RequestCtx().URI().SetQueryString()` as set. A handler that only read the arguments, as `c.Query()` does, leaves the query as it was received. Only the bytes a query cannot hold are percent-encoded, as they were before, so that the `Location` stays a URI reference: a `%` that starts no escape, `/old?x=100%` redirecting to `/new?x=100%25`, and bytes such as `|`, `\`, `{`, `[` or `]`.

#### CSRF

- **Field Renaming**: The `Expiration` field in the CSRF middleware configuration has been renamed to `IdleTimeout` to better describe its functionality, and its default value has been reduced from 1 hour to 30 minutes. Update your code as follows:

```go
// Before
app.Use(csrf.New(csrf.Config{
    Expiration: 10 * time.Minute,
}))

// After
app.Use(csrf.New(csrf.Config{
    IdleTimeout: 10 * time.Minute,
}))
```

- **Session Key Removal**: The `SessionKey` field has been removed from the CSRF middleware configuration. The session key is now an unexported constant within the middleware to avoid potential key collisions in the session store.

- **KeyLookup Field Removal**: The `KeyLookup` field has been removed from the CSRF middleware configuration. This field was deprecated and is no longer needed as the middleware now uses a more secure approach for token management.
- **DisableValueRedaction Toggle**: CSRF redacts tokens and storage keys by default; set `DisableValueRedaction` to `true` when diagnostics require the raw values.

- **Default KeyGenerator**: Changed from `utils.UUIDv4` to `utils.SecureToken`, producing base64-encoded tokens instead of UUID format.

```go
// Before
app.Use(csrf.New(csrf.Config{
    KeyLookup: "header:X-Csrf-Token",
    // other config...
}))

// After - use Extractor instead
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.FromHeader("X-Csrf-Token"),
    // other config...
}))
```

- **Cookie Extractor Restriction**: The `csrf.FromCookie` extractor has been removed for security reasons, and `csrf.New` panics when its `Extractor` (or any extractor inside a `Chain`) reads the cookie named by `CookieName`. Using cookie-based extraction for the CSRF cookie defeats the purpose of CSRF protection by making the extracted token always match the cookie value.

```go
// Before - This was a security vulnerability
app.Use(csrf.New(csrf.Config{
    Extractor: csrf.FromCookie("csrf_token"), // ❌ Insecure!
}))

// After - Use secure extractors instead
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.FromHeader("X-Csrf-Token"), // ✅ Secure
}))

// or read the token from a form field
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.FromForm("_csrf"), // ✅ Secure
}))

// Avoid FromQuery and FromParam for CSRF tokens: URLs end up in logs and browser history.
// FromForm also accepts the field from the query string, so it does not keep a token out of URLs.
```

**Security Note**: Rejecting an extractor that reads the CSRF cookie prevents a common misconfiguration that would completely bypass CSRF protection. The middleware uses the Double Submit Cookie pattern, which requires the token to be submitted through a different channel than the cookie to provide meaningful protection.

#### Idempotency

- **DisableValueRedaction Toggle**: The idempotency middleware now hides keys in logs and error paths by default, with a `DisableValueRedaction` boolean (default `false`) to reveal them when needed.
- **KeyScope**: A function that returns the scope a key belongs to, such as the ID of the authenticated user. A response is stored, replayed and locked per scope and key, so a key another user sent or guessed returns nothing stored for you. Without it the key identifies a request whoever sends it, as before.
- **Cookies are not replayed**: `Set-Cookie` and `Set-Cookie2` are left out of the stored response and out of a replay unless `KeepResponseHeaders` names them. Before, a response with `KeepResponseHeaders` unset replayed the cookie of the first client to every request that sent the key. A retry that needs the cookie must now name it, together with `KeyScope`.
- **Invalid key answers 400**: `ErrInvalidIdempotencyKey` is now a `*fiber.Error` with code `400`, so a key the default validator refuses is answered with `400 Bad Request` instead of `500`. `errors.Is(err, idempotency.ErrInvalidIdempotencyKey)` still matches it; an error handler that hid every plain error behind a `500` now shows this one with its status.
- **Default header**: `KeyHeader` defaults to `Idempotency-Key` (`fiber.HeaderIdempotencyKey`), and while it is `Idempotency-Key`, `X-Idempotency-Key` is still read when `Idempotency-Key` is absent. Requests that already send `Idempotency-Key` are now checked: a value the default validator refuses, such as one that is not a UUID, is answered with `400`, and a key sent again gets the stored response. Set `KeyHeader: "X-Idempotency-Key"` to read the old header alone. Code that sends `ConfigDefault.KeyHeader` now sends `Idempotency-Key`.
- **409 for a request in progress**: the default `Lock` is now `NewConflictLock()`, which answers a duplicate that arrives while the first request runs with `409 Conflict` instead of making it wait. Pass `Lock: idempotency.NewMemoryLock()` to wait as before.
- **A key belongs to its method, host and path**: a key sent with another method, to another host or on another path than the request that stored it is refused with `ErrReusedIdempotencyKey` (`422 Unprocessable Content`), where it used to get the response of the first request. A client that reuses one key across routes or hostnames has to send a key per request, and to retry on the host it first used. The path is `c.Path()`, the one the request is routed by, so a trailing slash or another letter case makes another path, while `/pay%6dents` is `/payments`. Responses stored before the upgrade are replayed as before until they expire.
- **Fingerprint**: a function returning the bytes that identify a request's payload. A request whose key was stored for another payload, method, path or query is refused with `422` instead of getting the response stored for another request. Without it, a reused key is replayed as before.
- **RequireKey**: refuses a request that carries no key with `400`. Without it the header stays optional, as before.
- **ReplayHeader**: the name of a header set to `true` on a replayed response. Unset, a replay carries no such header, as before.
- **MaxEntries**: the most responses the default storage keeps, the one stored longest ago dropped first. Unset, the default storage has no limit, as before.

#### Timeout

The timeout middleware now accepts a configuration struct instead of a duration.
Update your code as follows:

```go
// Before
app.Get("/", timeout.New(handler, 2*time.Second))

// After
app.Get("/", timeout.New(handler, timeout.Config{Timeout: 2 * time.Second}))
```

**Important behavioral changes:**

- The middleware now returns immediately on timeout without waiting for the handler (using the new Abandon mechanism).
- Handlers can detect timeouts by listening on `c.Context().Done()` and return early.
- Panics in the handler are caught and converted to `500 Internal Server Error`.

#### Filesystem

The filesystem middleware has been removed from the core. Move to the static middleware instead.

```go
// Before
app.Use(filesystem.New(filesystem.Config{
    Root: http.Dir("./assets"),
}))

app.Use(filesystem.New(filesystem.Config{
    Root:         http.Dir("./assets"),
    Browse:       true,
    Index:        "index.html",
    MaxAge:       3600,
}))
```

```go
// After: a root directory, which unlike os.DirFS refuses symbolic links that
// point outside it
app.Use(static.New("./assets"))

app.Use(static.New("./assets", static.Config{
    Browse:       true,
    IndexNames:   []string{"index.html"},
    MaxAge:       3600,
}))
```

#### EnvVar

The `ExcludeVars` option has been removed. Remove any references to it and use
`ExportVars` to explicitly list environment variables that should be exposed.

#### Healthcheck

Previously, the Healthcheck middleware was configured with a combined setup for liveness and readiness probes:

```go
//before
app.Use(healthcheck.New(healthcheck.Config{
    LivenessProbe: func(c fiber.Ctx) bool {
        return true
    },
    LivenessEndpoint: "/live",
    ReadinessProbe: func(c fiber.Ctx) bool {
        return serviceA.Ready() && serviceB.Ready() && ...
    },
    ReadinessEndpoint: "/ready",
}))
```

In v3, each health check endpoint is configured separately:

```go
// after

// Default liveness endpoint configuration
app.Get(healthcheck.LivenessEndpoint, healthcheck.New(healthcheck.Config{
    Probe: func(c fiber.Ctx) bool {
        return true
    },
}))

// Default readiness endpoint configuration
app.Get(healthcheck.ReadinessEndpoint, healthcheck.New())

// New default startup endpoint configuration
// Default endpoint is /startupz
app.Get(healthcheck.StartupEndpoint, healthcheck.New(healthcheck.Config{
    Probe: func(c fiber.Ctx) bool {
        return serviceA.Ready() && serviceB.Ready() && ...
    },
}))

// Custom liveness endpoint configuration
app.Get("/live", healthcheck.New())
```

#### Monitor

Since v3 the Monitor middleware has been moved to the [Contrib package](https://github.com/gofiber/contrib/tree/main/v3/monitor)

```go
// Before
import "github.com/gofiber/fiber/v2/middleware/monitor"

app.Use("/metrics", monitor.New())
```

You only need to change the import path to the contrib package.

```go
// After
import "github.com/gofiber/contrib/monitor"

app.Use("/metrics", monitor.New())
```

The monitor shows process statistics to anyone who can reach its path, so put authentication in front of it, registered first, or serve it only on an internal listener.

#### Proxy

In previous versions, TLS settings for the proxy middleware were set using the `WithTlsConfig` method. This method has been removed in favor of a more idiomatic configuration via the `TLSConfig` field in the `Config` struct.

#### Before (v2 usage)

```go
proxy.WithTlsConfig(&tls.Config{
    MinVersion: tls.VersionTLS12,
})

// Forward to url
app.Get("/gif", proxy.Forward("https://i.imgur.com/IWaBepg.gif"))
```

#### After (v3 usage)

```go
proxy.WithClient(&fasthttp.Client{
    TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
    // WithClient replaces the default client and its bounds, so set them here
    ReadTimeout:         30 * time.Second,
    WriteTimeout:        10 * time.Second,
    MaxResponseBodySize: 10 << 20, // 10 MiB
})

// Forward to url
app.Get("/gif", proxy.Forward("https://i.imgur.com/IWaBepg.gif"))
```

`proxy.Balancer` also adopts the common middleware signature pattern and now accepts its config as an optional variadic argument, so you can keep passing a single `proxy.Config` value as in v2. `Servers` (or a custom `Client`) is required, so `proxy.Balancer()` without a config panics at startup, as `proxy.Balancer(proxy.Config{})` does.

In v2, `BalancerForward` and `DomainForward` passed `c.OriginalURL()`, the request line as it arrived, to `Do`. In v3, `BalancerForward`, `DomainForward` and `Balancer` forward the path the router matched, and answer `400 Bad Request` for a spelling an upstream could read as another path, such as `/public/..;/admin`, which a servlet container resolves to `/admin` once it strips the parameters. Code that copied the v2 pattern, `proxy.Do(c, server+c.OriginalURL())`, still sends the request line as it arrived: `Do` refuses only the dot segments a servlet container resolves into another path, a dot segment with parameters (`..;`) or a `..` anywhere after an empty segment (`//..`, `/;x/..`), and passes `/admin;x`, `%2F`, `//` and a backslash on, so switch it to `BalancerForward` or `DomainForward`, or build and check the target as described in the [proxy middleware](./middleware/proxy.md#request-target) docs.

#### Rewrite

- **Captures decoded once**: with `UnescapePath` enabled a wildcard capture is escaped again before it is inserted into `To`, so the rewritten path is not decoded a second time. `/files/%252e%252e/secret` rewritten by `/files/*` to `/public/$1` now reaches the handler as `/public/%2e%2e/secret` instead of `/secret`.
- **Ordered rules**: `Rules map[string]string` is deprecated in favor of `RuleList []Rule`. A map has no order, so which rule answered a path two rules both matched was decided by map iteration, which Go randomizes per run: the same request could be rewritten differently from one call to the next. Rules in a `RuleList` are tried in the order written and the first match wins, exactly as routes are matched.

```go
// Before
app.Use(rewrite.New(rewrite.Config{
    Rules: map[string]string{
        "/old":   "/new",
        "/old/*": "/new/$1",
    },
}))

// After
app.Use(rewrite.New(rewrite.Config{
    RuleList: []rewrite.Rule{
        {From: "/old", To: "/new"},
        {From: "/old/*", To: "/new/$1"},
    },
}))
```

`Rules` keeps working for the whole of v3; its keys are ranked most path text before the first `*`, then most path text overall, then fewest asterisks, then the key. Setting both fields panics.

- **A capture cannot leave `To`**: a rewritten path holding more `.` or `..` segments than `To` itself is skipped for that request, so `{From: "/@*", To: "/users/$1"}` no longer rewrites `/@../admin` to `/admin`.
- **A rule is path text**: `From` is no longer compiled as an unescaped regular expression. `*` matches a run of any bytes but a newline and every other byte stands for itself, so `/preis-1.000-euro` rewrites that path and no longer also `/preis-1X000-euro`, and `/faq?` no longer rewrites `/fa`. This also completes the anchoring fix from #4476: `"^" + "/a|/b" + "$"` parsed as `(^/a)|(/b$)`, so a rule could match by prefix or suffix alone. Rules written with path text and `*` are unaffected; a rule relying on regular-expression syntax now matches the literal characters it spells.

#### Session

`session.New()` now returns a middleware handler. When using the store pattern,
create a store with `session.NewStore()` or call `Store()` on the middleware.
Sessions obtained from a store must be released manually via `sess.Release()`.
Also replace the deprecated `KeyLookup` option with extractor
functions from the shared `extractors` package such as `extractors.FromCookie()`
or `extractors.FromHeader()`. Multiple extractors can be combined with
`extractors.Chain()`.

```go
// Before
app.Use(session.New(session.Config{
    KeyLookup: "cookie:session_id",
    Store:     session.NewStore(),
}))
```

```go
// After
app.Use(session.New(session.Config{
    Store: session.NewStore(session.Config{
        Extractor: extractors.FromCookie("session_id"),
    }),
}))
```

A `Store` keeps its own options: `Extractor`, `Storage`, the timeouts and the cookie settings go into the
`Config` of `session.NewStore`. Set on the `Config` of the middleware next to `Store`, they are not used, and a
warning is logged at startup.

`CookieSameSite` is now read the same way as it is for `Ctx.Cookie`:

- **`"Disabled"` omits the attribute.** The session used to ignore
  `CookieSameSiteDisabled` and send `SameSite=Lax`, while `Ctx.Cookie` honored
  it, so one constant meant two things. A session cookie configured this way now
  carries no `SameSite` attribute, which is weaker than what was sent before. Set
  `CookieSameSite: "Lax"` explicitly to keep the old cookie.
- **Any other value panics** during configuration instead of silently falling
  back to `Lax`, matching how `AbsoluteTimeout` is already validated. `Disabled`,
  `Lax`, `Strict` and `None` are accepted case-insensitively.

See the [Session Middleware Migration Guide](./middleware/session.md#migration-guide)
for complete details.
