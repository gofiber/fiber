---
id: fiber
title: 📦 Fiber
description: Fiber represents the fiber package where you start to create an instance.
sidebar_position: 1
---

import Reference from '@site/src/components/reference';

## Server start

### New

This method creates a new `App` instance. You can pass optional [config](#config) when creating a new instance.

```go title="Signature"
func New(config ...Config) *App
```

```go title="Example"
// Default config
app := fiber.New()

// ...
```

### Config

You can pass an optional Config when creating a new Fiber instance.

```go title="Example"
// Custom config
app := fiber.New(fiber.Config{
    CaseSensitive: true,
    StrictRouting: true,
    ServerHeader:  "Fiber",
    AppName: "Test App v1.0.1",
})

// ...
```

#### Config fields

| Property                                                                              | Type                                                            | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | Default                                                                |
|---------------------------------------------------------------------------------------|-----------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------|
| <Reference id="appname">AppName</Reference>                                           | `string`                                                        | Sets the application name, which is shown in the startup message, passed to the [`OnListen`](./hooks.md#onlisten) hooks as `ListenData.AppName`, and used in the default [`SharedState`](./state.md#sharedstate-prefork-safe) key prefix. It does not set the `Server` header; use `ServerHeader` for that.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `""`                                                                   |
| <Reference id="bodylimit">BodyLimit</Reference>                                       | `int`                                                           | Sets the maximum allowed size for a request body. Zero or negative values fall back to the default limit, `fiber.DefaultBodyLimit`. If the size exceeds the configured limit, it sends `413 - Request Entity Too Large` response. This limit also applies when running Fiber through the adaptor middleware from `net/http`, when decoding compressed request bodies via [`Ctx.Body()`](./ctx.md#body), when parsing multipart form data via [`Ctx.MultipartForm()`](./ctx.md#multipartform), and when copying an uploaded file with [`Ctx.SaveFileToStorage()`](./ctx.md#savefiletostorage). If [`DecompressedBodyLimit`](#decompressedbodylimit) is set, that one bounds what a compressed body or form is decompressed to, and an uploaded file if it is higher.                                                                                                                                                                                                                                                                              | `4 * 1024 * 1024`                                                      |
| <Reference id="casesensitive">CaseSensitive</Reference>                               | `bool`                                                          | When enabled, `/Foo` and `/foo` are different routes. When disabled, `/Foo` and `/foo` are treated the same. A file server opens the name the router matched, so on a case-insensitive filesystem middleware mounted on `/private` does not cover `/PRIVATE` when this is enabled; see [Static](../middleware/static.md).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | `false`                                                                |
| <Reference id="cbordecoder">CBORDecoder</Reference>                                   | `utils.CBORUnmarshal`                                           | Lets you use another CBOR library for decoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `binder.UnimplementedCborUnmarshal`                                   |
| <Reference id="cborencoder">CBOREncoder</Reference>                                   | `utils.CBORMarshal`                                             | Lets you use another CBOR library for encoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `binder.UnimplementedCborMarshal`                                     |
| <Reference id="colorscheme">ColorScheme</Reference>                                   | [`Colors`](https://github.com/gofiber/fiber/blob/main/color.go) | You can define custom color scheme. They'll be used for startup message, route list and some middlewares. The fields are `Black`, `Red`, `Green`, `Yellow`, `Blue`, `Magenta`, `Cyan`, `White` and `Reset`, each an ANSI escape sequence; a field left empty falls back to its `DefaultColors` value.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | [`DefaultColors`](https://github.com/gofiber/fiber/blob/main/color.go) |
| <Reference id="compressedfilesuffixes">CompressedFileSuffixes</Reference>             | `map[string]string`                                             | The suffixes of files that you compressed ahead, such as `.gz` for an `app.js.gz` next to `app.js`. The [static](../middleware/static.md#serving-pre-compressed-files) middleware and [SendFile](./ctx.md#sendfile) send them with `Compress`. No file is written under a suffix, and none is looked for under the defaults. Only the `gzip`, `br` and `zstd` keys are allowed; missing or empty entries get the defaults. Any other key, a suffix that is only whitespace or contains a path separator or `..`, or two suffixes that are equal case-insensitively make `New` panic.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | `{"gzip": ".fiber.gz", "br": ".fiber.br", "zstd": ".fiber.zst"}`       |
| <Reference id="concurrency">Concurrency</Reference>                                   | `int`                                                           | Maximum number of concurrent connections. Zero or negative values fall back to the default, `fiber.DefaultConcurrency`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `256 * 1024`                                                           |
| <Reference id="decompressedbodylimit">DecompressedBodyLimit</Reference>               | `int`                                                           | Sets how large a request body that is sent compressed may get once [`Ctx.Body()`](./ctx.md#body), a [binder](./bind.md) or a form method has decompressed it. A larger one is refused like one past `BodyLimit`: with `413 - Request Entity Too Large`, or if it is a form, as described for [`Form`](./bind.md#form), [`MultipartForm`](./ctx.md#multipartform) and [`FormValue`](./ctx.md#formvalue). A small body can hold a thousand times its size, all of which a binder then works through, so set a lower limit if your clients send no large compressed bodies. It may also be higher than `BodyLimit`. Under [`StreamRequestBody`](#streamrequestbody), a compressed form is bounded by it alone, as it is decompressed while it arrives: neither what is sent nor what it decompresses to may be larger. With a negative value nothing is decompressed: a request with such a `Content-Encoding` is refused with `415 - Unsupported Media Type` and `Accept-Encoding: identity` ([RFC 9110 §12.5.3](https://www.rfc-editor.org/rfc/rfc9110#section-12.5.3)), [`FormValue`](./ctx.md#formvalue) finds no value in its body, and [`Ctx.BodyRaw()`](./ctx.md#bodyraw) still returns the body as it was sent, within `BodyLimit`. | `BodyLimit`                                                            |
| <Reference id="disabledefaultcontenttype">DisableDefaultContentType</Reference>       | `bool`                                                          | When true, omits the default Content-Type header from the response.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | `false`                                                                |
| <Reference id="disabledefaultdate">DisableDefaultDate</Reference>                     | `bool`                                                          | When true, omits the default `Date` header from the response. A `Date` that a handler sets is sent then, and over [HTTP/2](#http2) always; otherwise the default one replaces it.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `false`                                                                |
| <Reference id="disableflashmessages">DisableFlashMessages</Reference>                 | `bool`                                                          | Disables redirect flash messages: `Redirect().With` and `WithInput` set no cookie, `Messages` and `OldInput` report nothing, and the scan of every request's headers for an incoming `fiber_flash` cookie is skipped. Flash messages travel in that cookie, so only clients that keep cookies across a redirect (browsers, typically) ever receive them; deployments whose clients do not can turn them off. | `false`                                                                |
| <Reference id="disableheadautoregister">DisableHeadAutoRegister</Reference>           | `bool`                          | Prevents Fiber from automatically registering `HEAD` routes for each `GET` route so you can supply custom `HEAD` handlers; manual `HEAD` routes still override the generated ones. A mounted sub-app that sets this option, or that leaves `HEAD` out of its `RequestMethods`, gets no generated `HEAD` routes for its routes, even when the app it is mounted on generates them for its own. | `false`                                                                |
| <Reference id="disableheadernormalizing">DisableHeaderNormalizing</Reference>         | `bool`                                                          | By default all header names are normalized: conteNT-tYPE -&gt; Content-Type                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | `false`                                                                |
| <Reference id="disablekeepalive">DisableKeepalive</Reference>                         | `bool`                                                          | Disables keep-alive connections so the server closes each connection after the first response.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `false`                                                                |
| <Reference id="disablepreparsemultipartform">DisablePreParseMultipartForm</Reference> | `bool`                                                          | Will not pre parse Multipart Form data if set to true. This option is useful for servers that desire to treat multipart form data as a binary blob, or choose when to parse the data. Always in effect with `StreamRequestBody`, over [HTTP/2](#http2) and behind [`adaptor.FiberApp`](../middleware/adaptor.md): the form is then parsed on demand by [`Ctx.MultipartForm()`](./ctx.md#multipartform), within `BodyLimit`, or within `DecompressedBodyLimit` if it is sent with `gzip`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `false`                                                                |
| <Reference id="enableipvalidation">EnableIPValidation</Reference>                     | `bool`                                                          | If set to true, `c.IP()` and `c.IPs()` will validate IP addresses before returning them. Also, `c.IP()` will return a single validated IP rather than the raw header value, which for `X-Forwarded-For` may be a comma-separated chain: the chain is walked from right to left, past the proxies `TrustProxyConfig` names (`Proxies`, `Loopback`, `Private` or `LinkLocal`); when it names none, as when only `UnixSocket` is trusted, the rightmost entry is returned (see [`Ctx.IP`](ctx.md#ip)). Enable it whenever `c.IP()` is used as a single client identifier and the header can carry a chain, for example by the [limiter](../middleware/limiter.md) or [ipfilter](../middleware/ipfilter.md) middleware.<br /><br />**WARNING:** There is a small performance cost to doing this validation. It is not needed when your reverse proxy overwrites this header with a single client IP or you use a single-IP header such as `X-Real-IP`; keep it disabled there if speed is your main concern.                                                                                                                                                                                                                                                                                                                                                                         | `false`                                                                |
| <Reference id="enablesplittingonparsers">EnableSplittingOnParsers</Reference>         | `bool`                                                          | Splits query, body, and header parameters on commas when enabled.<br /><br />For example, `/api?foo=bar,baz` becomes `foo[]=bar&foo[]=baz`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `false`                                                                |
| <Reference id="errorhandler">ErrorHandler</Reference>                                 | `ErrorHandler`                                                  | ErrorHandler is executed when an error is returned from fiber.Handler, and for a request fasthttp refuses before routing. Mounted fiber error handlers are retained by the top-level app and applied on requests under a literal mount prefix; see [`App.ErrorHandler`](./app.md#errorhandler).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `DefaultErrorHandler`                                                  |
| <Reference id="getonly">GETOnly</Reference>                                           | `bool`                                                          | Rejects every method except GET and HEAD if set to true. This option is useful as anti-DoS protection for servers accepting only GET requests. It refuses methods only: the body of a `GET` or `HEAD` request is still read up to [`BodyLimit`](#bodylimit), so lower that as well to bound it. A rejected request is answered `405 Method Not Allowed` with `Allow: GET, HEAD` by the error handler, without running middleware registered with `Use`, which would otherwise carry out the rejected method.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `false`                                                                |
| <Reference id="idletimeout">IdleTimeout</Reference>                                   | `time.Duration`                                                 | The maximum amount of time to wait for the next request when keep-alive is enabled. If IdleTimeout is zero, the value of ReadTimeout is used.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `0`                                                                    |
| <Reference id="immutable">Immutable</Reference>                                       | `bool`                                                          | When enabled, all values returned by context methods are immutable. By default, they are valid until you return from the handler; see issue [\#185](https://github.com/gofiber/fiber/issues/185). Values that [`Bind`](./bind.md) writes into a struct or map are not covered: copy them before you keep them.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `false`                                                                |
| <Reference id="inlinecompression">InlineCompression</Reference>                       | `bool`                                                          | Compresses the gzip, deflate and brotli responses of the [compress](../middleware/compress.md) middleware on the goroutine serving the request, instead of handing them to a worker goroutine. That saves two goroutine switches per response, which shows on a server with idle CPUs and not on a saturated one. In exchange, a connection's goroutine may keep a larger stack for as long as the connection lives, so measure memory first on a server with many idle keep-alive connections. Streamed bodies, `zstd`, and the files that `SendFile` and the [static](../middleware/static.md) middleware compress are not affected, nor are requests over [HTTP/2](#http2) or an app served by a `net/http` server through [`adaptor.FiberApp`](../middleware/adaptor.md).                                                                                                                                          | `false`                                                                |
| <Reference id="jsondecoder">JSONDecoder</Reference>                                   | `utils.JSONUnmarshal`                                           | Lets you use another JSON library for decoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `json.Unmarshal`                                                       |
| <Reference id="jsonencoder">JSONEncoder</Reference>                                   | `utils.JSONMarshal`                                             | Lets you use another JSON library for encoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `json.Marshal`                                                         |
| <Reference id="maxranges">MaxRanges</Reference>                                       | `int`                                                           | Sets the maximum number of ranges parsed from a `Range` header. Zero or negative values fall back to the default limit, `fiber.DefaultMaxRanges`. If the limit is exceeded, the request is rejected with `416 - Requested Range Not Satisfiable` and `Content-Range: bytes */<size>`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `16`                                                                   |
| <Reference id="msgpackdecoder">MsgPackDecoder</Reference>                             | `utils.MsgPackUnmarshal`                                        | Lets you use another MsgPack library for decoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `binder.UnimplementedMsgpackUnmarshal`                                 |
| <Reference id="msgpackencoder">MsgPackEncoder</Reference>                             | `utils.MsgPackMarshal`                                          | Lets you use another MsgPack library for encoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `binder.UnimplementedMsgpackMarshal`                                   |
| <Reference id="passlocalstocontext">PassLocalsToContext</Reference>                   | `bool`                                                          | Controls whether `StoreInContext` also propagates values into the request `context.Context` for Fiber-backed contexts. `StoreInContext` always writes to `c.Locals()`. `ValueFromContext` for Fiber-backed contexts always reads from `c.Locals()`. | `false`                                                                |
| <Reference id="passlocalstoviews">PassLocalsToViews</Reference>                       | `bool`                                                          | PassLocalsToViews Enables passing of the locals set on a fiber.Ctx to the template engine. See our Template Middleware for supported engines.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `false`                                                                |
| <Reference id="proxyheader">ProxyHeader</Reference>                                   | `string`                                                        | Specifies the header name to read the client's real IP address from when behind a reverse proxy. Common values: `fiber.HeaderXForwardedFor`, `"X-Real-IP"`, `"CF-Connecting-IP"` (Cloudflare). <br /><br />**Important:** This setting **requires** `TrustProxy` to be enabled; `TrustProxyConfig` controls which proxy IPs are trusted for reading this header. Without `TrustProxy`, this setting has no effect and `c.IP()` will always return the peer's address. <br /><br />**Behavior note:** `X-Forwarded-For` often contains a comma-separated chain of IP addresses. With the default `EnableIPValidation = false`, `c.IP()` will return the raw header value (the whole chain) rather than a single parsed client IP. With `EnableIPValidation = true`, `c.IP()` walks the chain from **right to left**, skips every IP that matches the proxy IPs or ranges in `TrustProxyConfig`, and returns the first non-trusted IP; with only `UnixSocket` trusted there are no proxy IPs to skip, so the rightmost entry is returned (see [`Ctx.IP`](ctx.md#ip)). Enable it whenever `c.IP()` is used as a single client identifier and the header can carry a chain, for example by the [limiter](../middleware/limiter.md) or [ipfilter](../middleware/ipfilter.md) middleware. Your reverse proxy should still overwrite or sanitize this header based on the real client connection, or provide a single-IP header such as `"X-Real-IP"` or a provider-specific header like `"CF-Connecting-IP"`; with a single address in the header, validation is not required to get a usable client IP. <br /><br />**Security Warning:** Headers can be easily spoofed. Always configure `TrustProxyConfig` to validate the proxy IP address, otherwise malicious clients can forge headers to bypass IP-based access controls.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `""`                                                                   |
| <Reference id="readbuffersize">ReadBufferSize</Reference>                             | `int`                                                           | per-connection buffer size for requests' reading. This also limits the maximum header size: a request whose headers do not fit is answered `431 Request Header Fields Too Large`. Increase this buffer if your clients send multi-KB RequestURIs and/or multi-KB headers \(for example, BIG cookies\). Zero or negative values fall back to the default, `fiber.DefaultReadBufferSize`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `8192`                                                                 |
| <Reference id="readtimeout">ReadTimeout</Reference>                                   | `time.Duration`                                                 | The amount of time allowed to read the full request, including the body. A new connection that sends nothing within it is closed without a response. The default timeout is unlimited.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | `0`                                                                    |
| <Reference id="reducememoryusage">ReduceMemoryUsage</Reference>                       | `bool`                                                          | Aggressively reduces memory usage at the cost of higher CPU usage if set to true. See [Many Idle Keep-Alive Connections](../guide/faster-fiber.md#many-idle-keep-alive-connections) for the trade-off.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | `false`                                                                |
| <Reference id="regexhandler">RegexHandler</Reference>                                 | `any`                                                           | Configures the compiler used for `regex()` route constraints. Assign `regexp.MustCompile` or `coregex.MustCompile` directly to switch engines. It must be a function of the form `func(string) T`, where `T` has a `MatchString(string) bool` method; `fiber.New` panics for anything else. Fiber reuses the compiled matcher across requests, so the returned value must be safe for concurrent use. Fiber may invoke `RegexHandler` more than once per route while parsing raw and normalized route patterns during registration. When an app starts, the routes of the apps mounted on it are compiled again after its router lock is released, so the handler may call methods such as `GetRoutes` or `RegisterCustomConstraint`; the same holds for the `Analyze` method of a custom constraint.                                                                                                                                                                                                                                                                                                                                                                                | `regexp.MustCompile`                                                   |
| <Reference id="requestmethods">RequestMethods</Reference>                             | `[]string`                                                      | RequestMethods provides customizability for HTTP methods. You can add/remove methods as you wish. The order is the one [`App.Stack`](./app.md#stack) reports. `DefaultMethods` holds GET, HEAD, POST, PUT, DELETE, CONNECT, OPTIONS, TRACE, PATCH and QUERY. Registering a route for a method that is not listed panics, and a request with such a method is answered `501 Not Implemented`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `DefaultMethods`                                                       |
| <Reference id="serverheader">ServerHeader</Reference>                                 | `string`                                                        | Enables the `Server` HTTP header with the given value.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | `""`                                                                   |
| <Reference id="services">Services</Reference> | `[]Service` | Services that Fiber starts, in order, while `fiber.New` creates the app, and terminates in reverse order after shutdown. `fiber.New` panics when a service is `nil`, shares the name its `String()` method returns with another service, or fails to start. See [Services](./services.md). | `nil` |
| <Reference id="servicesshutdowncontextprovider">ServicesShutdownContextProvider</Reference> | `func() context.Context` | Returns the context that Fiber passes to the `Terminate` method of each service when it shuts the services down. | A provider that returns `context.Background()` |
| <Reference id="servicesstartupcontextprovider">ServicesStartupContextProvider</Reference> | `func() context.Context` | Returns the context that Fiber passes to the `Start` method of each service, and to its `State` method when it prints the startup message. | A provider that returns `context.Background()` |
| <Reference id="sharedstateprefix">SharedStatePrefix</Reference> | `string` | Prefix of the keys that [`SharedState`](./state.md#sharedstate-prefork-safe) writes to `SharedStorage`. When it is empty, Fiber uses `gofiber-shared-state-`, followed by the `AppName` and a hyphen if `AppName` is set. | `""` |
| <Reference id="sharedstorage">SharedStorage</Reference> | `Storage` | Storage behind [`SharedState`](./state.md#sharedstate-prefork-safe), which prefork workers and other processes can share when the storage itself is shared. The `SharedState` methods return `ErrSharedStorageNotConfigured` while it is `nil`. Fiber closes it on shutdown, after the services are terminated. | `nil` |
| <Reference id="skipunmatchedroutes">SkipUnmatchedRoutes</Reference>                   | `bool`                                                          | When enabled, requests whose path and method match no registered route are answered with `404` (or `405` when the path exists for other methods) before the middleware chain runs, avoiding work on requests to unregistered paths (bots, scanners, bad URLs). Warning: middleware never runs for skipped requests, so Use-based responders on unregistered paths (catch-all 404 pages, static, proxy, healthcheck, rewrite/redirect middleware) and logger/metrics visibility stop working for them. Rate limiters are in the same position: requests to unregistered paths are neither counted nor throttled, and leave no trace in the access log. CORS preflight requests are exempt so cors middleware keeps working. Customize the responses via `ErrorHandler`. With more than 64 entries in `RequestMethods` the option has no effect and requests go through the normal router.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | `false`                                                                |
| <Reference id="streamrequestbody">StreamRequestBody</Reference>                       | `bool`                                                          | StreamRequestBody enables request body streaming, and calls the handler sooner when given body is larger than the current limit. Only [`Ctx.BodyStream()`](./ctx.md#bodystream) reads such a body: [`Ctx.Body()`](./ctx.md#body), [`Ctx.FormValue()`](./ctx.md#formvalue), the [body binders](./bind.md), `net/http` handlers and the [pprof](../middleware/pprof.md) middleware still refuse one larger than [`BodyLimit`](#bodylimit). Only a compressed form that is read as a form is held to [`DecompressedBodyLimit`](#decompressedbodylimit) instead. A multipart form is not parsed before the handlers run, as if `DisablePreParseMultipartForm` were set. A `fasthttp.RequestHandler` registered as a route gets the stream unread and is not held to `BodyLimit`: its `ctx.PostBody()`, `ctx.PostArgs()`, `ctx.FormValue()` and `ctx.MultipartForm()` read it whatever its size.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `false`                                                                |
| <Reference id="strictrouting">StrictRouting</Reference>                               | `bool`                                                          | When enabled, the router treats `/foo` and `/foo/` as different, for parametric routes such as `/users/:id/` as well. Otherwise, the router treats `/foo` and `/foo/` as the same. Prefixes are exempt: middleware registered with `Use` on `/foo/` also runs for `/foo`, which routes below it such as `/foo/:id?` and `/foo/*` answer, except for the wildcard prefixes [Routing](../guide/routing.md#parameters) names.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | `false`                                                                |
| <Reference id="structvalidator">StructValidator</Reference>                           | `StructValidator`                                               | If you want to validate header/form/query... automatically when to bind, you can define struct validator. Fiber doesn't have default validator, so it'll skip validator step if you don't use any validator.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | `nil`                                                                  |
| <Reference id="trustproxy">TrustProxy</Reference>                                     | `bool` | Enables trust of reverse proxy headers. When enabled, Fiber will check if the request is coming from a trusted proxy (configured in `TrustProxyConfig`) before reading values from proxy headers. <br /><br />**Required for**: Using `ProxyHeader` to read client IP from headers like `X-Forwarded-For`. <br /><br />**Behavior when enabled:** If the remote IP is trusted (matches `TrustProxyConfig`), then `c.IP()` reads from `ProxyHeader` (when configured; otherwise it uses the peer's address), `c.Scheme()` first checks standard proxy scheme headers (`X-Forwarded-Proto`, `X-Forwarded-Protocol`, `X-Forwarded-Ssl`, `X-Url-Scheme`) and falls back to the actual connection scheme if none are set, and `c.Hostname()` prefers `X-Forwarded-Host` but falls back to the request Host header when the proxy header is not present. If the remote IP is NOT trusted, these methods ignore proxy headers and use the actual connection values instead. <br /><br />**Security:** This prevents header spoofing by validating the proxy's IP address. Always configure `TrustProxyConfig` when enabling this option and set `ProxyHeader` if you want `c.IP()` to use a specific header. | `false`                                                                |
| <Reference id="trustproxyconfig">TrustProxyConfig</Reference>                         | `TrustProxyConfig`                                              | Configures which proxy IP addresses or ranges to trust. Only effective when `TrustProxy` is enabled. <br /><br />**Fields:** <br />• `Proxies`: List of trusted proxy IPs or CIDR ranges (e.g., `[]string{"10.10.0.58", "192.168.0.0/24"}`); `fiber.New` logs a warning for an entry it cannot parse and does not trust it <br />• `Loopback`: Trust loopback addresses (127.0.0.0/8, ::1/128) <br />• `Private`: Trust all private IP ranges (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7) <br />• `LinkLocal`: Trust link-local addresses (169.254.0.0/16, fe80::/10) <br />• `UnixSocket`: Trust Unix domain socket connections <br /><br />**Example:** For an app behind Nginx at 10.10.0.58, use `TrustProxyConfig{Proxies: []string{"10.10.0.58"}}` or `TrustProxyConfig{Private: true}` if using private network IPs, which lets every host in those ranges, not only the proxy, set the client IP.                                                                                                                                                                                                                                                                                                                                                | `{}` (`DefaultTrustProxyConfig`)                                      |
| <Reference id="unescapepath">UnescapePath</Reference>                                 | `bool`                                                          | The router always normalizes the request path before matching, as [RFC 3986 Section 6.2.2](https://www.rfc-editor.org/rfc/rfc3986#section-6.2.2) describes: percent-encoded unreserved characters (letters, digits, `-`, `.`, `_`, `~`) are decoded, every other escape keeps its encoding with uppercase hex digits, and `.` and `..` segments are removed, so `/%70rivate` and `/x/../private` both match `/private` while `/a%2Fb` and `//private` stay as sent. When enabled, every escape is decoded, so that routing, `ctx.Path()` and `ctx.Params()` work with the fully decoded path. Only `%XX` escapes are decoded: a `+` stays a `+`, as it is an ordinary path character, and a malformed escape is left as it is                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `false`                                                                |
| <Reference id="views">Views</Reference>                                               | `Views`                                                         | Views is the interface that wraps the Render function. See our Template Middleware for supported engines.     A nil value, a typed nil pointer included, means that no view engine is configured.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `nil`                                                                  |
| <Reference id="viewslayout">ViewsLayout</Reference>                                   | `string`                                                        | Views Layout is the global layout for all template render until override on Render function. See our Template Middleware for supported engines.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `""`                                                                   |
| <Reference id="writebuffersize">WriteBufferSize</Reference>                           | `int`                                                           | Per-connection buffer size for responses' writing. Zero or negative values fall back to the default, `fiber.DefaultWriteBufferSize`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `8192`                                                                 |
| <Reference id="writetimeout">WriteTimeout</Reference>                                 | `time.Duration`                                                 | The maximum duration before timing out writes of the response. The default timeout is unlimited.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `0`                                                                    |
| <Reference id="xmldecoder">XMLDecoder</Reference>                                     | `utils.XMLUnmarshal`                                            | Lets you use another XML library for decoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `xml.Unmarshal`                                                        |
| <Reference id="xmlencoder">XMLEncoder</Reference>                                     | `utils.XMLMarshal`                                              | Lets you use another XML library for encoding.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `xml.Marshal`                                                          |

## Server listening

### Config

You can pass an optional ListenConfig when calling the [`Listen`](#listen) or [`Listener`](#listener) method.

```go title="Example"
// Custom config
app.Listen(":8080", fiber.ListenConfig{
    EnablePrefork: true,
    DisableStartupMessage: true,
})
```

#### Config fields

| Property                                                                | Type                          | Description                                                                                                                                                                                                                                                                                                                  | Default            |
|-------------------------------------------------------------------------|-------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------|
| <Reference id="beforeservefunc">BeforeServeFunc</Reference>             | `func(app *App) error`        | Allows customizing and accessing fiber app before serving the app. If it returns an error, `Listen` and `Listener` return that error without serving, and `Listen` closes the listener it created. It is not called when `EnablePrefork` is enabled.                                                                                                                                                                                                                                                           | `nil`              |
| <Reference id="certclientfile">CertClientFile</Reference>               | `string`                      | Path of the CA bundle used to verify client certificates, for mTLS on the `CertFile`/`CertKeyFile` path. Ignored when `TLSConfig` is set: that config is served as supplied and this field does not modify it, so a client certificate is required only if its `ClientAuth` is a Require mode, verified against its `ClientCAs`. Fiber logs a warning when both are supplied.             | `""`               |
| <Reference id="certfile">CertFile</Reference>                           | `string`                      | Path of the certificate file. If you want to use TLS, you must enter this field together with `CertKeyFile`; setting only one of them makes `Listen` return `fiber.ErrCertFileAndKeyRequired` instead of silently serving plaintext HTTP.                                                                                    | `""`               |
| <Reference id="certkeyfile">CertKeyFile</Reference>                     | `string`                      | Path of the certificate's private key. If you want to use TLS, you must enter this field together with `CertFile`.                                                                                                                                                                                                          | `""`               |
| <Reference id="disablestartupmessage">DisableStartupMessage</Reference> | `bool`                        | When set to true, it will not print out the «Fiber» ASCII art and listening address.                                                                                                                                                                                                                                         | `false`            |
| <Reference id="enableprefork">EnablePrefork</Reference>                 | `bool`                        | When set to true, this will spawn multiple Go processes listening on the same port.                                                                                                                                                                                                                                          | `false`            |
| <Reference id="enableprintroutes">EnablePrintRoutes</Reference>         | `bool`                        | If set to true, will print all routes with their method, path, name, and handlers.                                                                                                                                                                                                                                                  | `false`            |
| <Reference id="gracefulcontext">GracefulContext</Reference>             | `context.Context`             | Field to shutdown Fiber by given context gracefully. A context that is already done, or is canceled while `Listen` / `Listener` is still starting up, shuts the app down too; see [Server Shutdown](#server-shutdown). With `EnablePrefork`, the master stops its children too; see [Prefork](#prefork).                                                                                                                                                                              | `nil`              |
| <Reference id="listenconfig-http2">HTTP2</Reference>                    | `bool`                        | Serves HTTP/2 as well, on the same TLS port. See [HTTP/2](#http2).                                                                                                                                                                                                                                                           | `false`            |
| <Reference id="maxconcurrentstreams">MaxConcurrentStreams</Reference>   | `int`                         | How many requests a client can run at once on one HTTP/2 connection. Zero or negative values fall back to the default.                                                                                                                                                                                                       | `100`              |
| <Reference id="ShutdownTimeout">ShutdownTimeout</Reference>             | `time.Duration`               | Specifies the maximum duration to wait for the server to gracefully shutdown, not counting a `ShutdownDelay`. When the timeout is reached, the shutdown stops waiting, without closing the connections that are still active, and the `context.DeadlineExceeded` error is passed to the `OnPostShutdown` callback. A zero value applies the default; set a negative value to disable the timeout and wait indefinitely. | `10 * time.Second` |
| <Reference id="shutdowndelay">ShutdownDelay</Reference>                 | `time.Duration`               | How long the server keeps serving after a shutdown begins, before it stops accepting connections. This gives a load balancer time to see the readiness check fail and stop sending requests; see [Shutdown behind a load balancer](#shutdown-behind-a-load-balancer). The delay does not count toward `ShutdownTimeout`. With `EnablePrefork`, each child waits for its own delay; see [Prefork](#prefork). | `0` (no delay)     |
| <Reference id="listeneraddrfunc">ListenerAddrFunc</Reference>           | `func(addr net.Addr)`         | Called with the `net.Addr` of the listener that `Listen` creates, for example to read the port the OS picked for `:0`; with prefork, once in each child process. `Listener` does not call it.                                                                                                                                                                                                                                                                             | `nil`              |
| <Reference id="listenernetwork">ListenerNetwork</Reference>             | `string`                      | Known networks are "tcp" (`fiber.NetworkTCP`), "tcp4" (`fiber.NetworkTCP4`, IPv4-only), "tcp6" (`fiber.NetworkTCP6`, IPv6-only), "unix" (`fiber.NetworkUnix`, Unix Domain Sockets). WARNING: When prefork is set to true, only "tcp4" and "tcp6" can be chosen. `Listen` returns an error for "unix".                                                                                                                                                  | `tcp4`             |
| <Reference id="preforkrecoverinterval">PreforkRecoverInterval</Reference> | `time.Duration`             | Delays the respawn of a crashed child process by this duration, but by at least 100 milliseconds. Only applies when prefork is enabled.                                                                                                                                                                                                                        | `0` (respawn after 100 milliseconds) |
| <Reference id="preforkrecoverthreshold">PreforkRecoverThreshold</Reference> | `int`                      | Defines the maximum number of child process restarts after crashes before the prefork master exits with an error. Only applies when prefork is enabled.                                                                                                                                                                        | `max(1, runtime.GOMAXPROCS(0) / 2)` |
| <Reference id="preforkshutdowngraceperiod">PreforkShutdownGracePeriod</Reference> | `time.Duration`      | How long the child processes have to exit once the shutdown of the prefork master has reached its time limit. The master kills the ones that take longer. A child whose app does not react to the shutdown has as long after it, and then exits on its own. Only applies when prefork is enabled; see [Prefork](#prefork).                                                                                                                 | `5 * time.Second`  |
| <Reference id="preforklogger">PreforkLogger</Reference>                 | `PreforkLogger`      | Sets a custom logger for the prefork process manager. It is any value with a `Printf(format string, args ...any)` method that is safe for concurrent use, such as a `*log.Logger`. Only applies when prefork is enabled.                                                                                                                                                                                                                                  | Fiber logger       |
| <Reference id="unixsocketfilemode">UnixSocketFileMode</Reference>       | `os.FileMode`                 | FileMode to set for Unix Domain Socket (ListenerNetwork must be "unix"). It has no effect on a Linux abstract socket, an address that starts with `@`, which has no file: any local process in the same network namespace can connect to it.                                                                                 | `0770`             |
| <Reference id="tlsconfigfunc">TLSConfigFunc</Reference>                 | `func(tlsConfig *tls.Config)` | Allows customizing `tls.Config` as you want, for example its `MaxVersion`, `CipherSuites` or `CurvePreferences`; see [TLS versions and cipher suites](#tls-versions-and-cipher-suites). Ignored when `TLSConfig` is set.                                                                                                                                                                                                                                                | `nil`              |
| <Reference id="tlsconfig">TLSConfig</Reference>                         | `*tls.Config`                 | Recommended base TLS configuration (cloned). Use for external certificate providers via `GetCertificate`. When set, other TLS fields are ignored.                                                                                                                                                                             | `nil`              |
| <Reference id="autocertmanager">AutoCertManager</Reference>             | `*autocert.Manager`           | Manages TLS certificates automatically using the ACME protocol. Enables integration with Let's Encrypt or other ACME-compatible providers. Combining it with `CertFile` or `CertKeyFile` makes `Listen` return `fiber.ErrAutoCertWithCertFile`, unless `TLSConfig` is set, which makes Fiber ignore the other TLS fields.                                                                                                                                                                                   | `nil`              |
| <Reference id="tlsminversion">TLSMinVersion</Reference>                 | `uint16`                      | Sets the minimum TLS version. Only `tls.VersionTLS12` and `tls.VersionTLS13` are accepted; `Listen` panics for any other value. Ignored when `TLSConfig` is set. Fiber checks only this field: a `MinVersion` set in `TLSConfigFunc` or `TLSConfig` reaches `crypto/tls` unchanged, even TLS 1.0 or 1.1.                                                                                                                                                                                                                                                                                  | `tls.VersionTLS12` |

### Listen

Listen serves HTTP requests from the given address.

```go title="Signature"
func (app *App) Listen(addr string, config ...ListenConfig) error
```

```go title="Basic Listen usage"
// Listen on port :8080
app.Listen(":8080")

// Listen on port :8080 with Prefork
app.Listen(":8080", fiber.ListenConfig{EnablePrefork: true})

// Custom host
app.Listen("127.0.0.1:8080")
```

#### Prefork

Prefork spawns multiple Go processes that listen on the same port. This can be useful for scaling across multiple CPU cores.

```go title="Prefork listener"
app.Listen(":8080", fiber.ListenConfig{EnablePrefork: true})
```

Depending on the operating system, prefork can distribute incoming connections between the spawned processes and allow more requests to be handled simultaneously.

On Linux, prefork typically relies on the `SO_REUSEPORT` socket option for kernel-assisted load distribution across workers. On Windows, Fiber falls back to `SO_REUSEADDR`; this is not a functional equivalent to Linux `SO_REUSEPORT` as it lacks native load balancing and may allow other processes to bind to the same port. Operators should validate this behavior against their security and availability requirements.

##### Shutdown

To stop a prefork app, shut down its master, with a `GracefulContext` or one of the `Shutdown*` methods. The master stops its children too. It does not matter whether the stop signal reaches only the master, as on Kubernetes and with `docker stop`, or every process, as with Ctrl+C and `systemd`. The app has to handle the signal, though: a child whose master is gone exits immediately, without finishing its requests.

1. The `OnPreShutdown` hooks of the master run. From now on, the master replaces no child that exits.
2. The master tells its children to shut down. Each child then does so as if its own `GracefulContext` were canceled, even if it has none: it runs its hooks, waits for its `ShutdownDelay` and lets its running requests finish. A child that is still starting up shuts down once it calls `Listen`.
3. `Listen` returns in the child, and the child exits once its `main` function has ended.
4. When all children are gone, or the time limit is reached, the `OnPostShutdown` hooks of the master run. `Listen` returns `nil` in the master once no child is left.

A child that gets the signal itself may begin to shut down before its master tells it to, even while the hooks of the master still run. Its own hooks run only once in any case, and any other shutdown of the child waits for them. A hook may still call a `Shutdown*` method itself, but it must not wait for such a call in another goroutine.

The shutdown of the master has the same time limit as any other: `ShutdownTimeout` if a `GracefulContext` started it, or else what you pass to the `Shutdown*` method. The limit applies to the children. A timeout starts when the master tells them to shut down and does not include their `ShutdownDelay`. A context includes it. Once the limit is reached, the children wait neither for the rest of the delay nor for their requests any longer, and the `Shutdown*` call returns an error. Wait for `Listen` to return as well before the master exits, because its children exit with it. The master kills the ones that have still not exited after `PreforkShutdownGracePeriod`, 5 seconds by default. `Shutdown` has no limit, so it waits until all children have exited on their own.

`main` itself may wait for the signal, for example to call `Shutdown` then. A child that has not got the signal would wait forever. So the child sends itself `SIGTERM` if the app has neither called a `Shutdown*` method nor canceled its `GracefulContext` one second after the child has shut down for its master. A call in a shutdown hook does not count. If the app does neither on `SIGTERM`, for example because it handles only `os.Interrupt`, the child exits after `PreforkShutdownGracePeriod`, even if `main` is still cleaning up. That is always the case on Windows, which has no `SIGTERM`.

A shutdown in a child, for example in a request handler, stops only that child. The master replaces it like a child that has crashed. But once more children than `PreforkRecoverThreshold` have exited, for either reason, the master stops the others too, and `Listen` returns an error.

A `Shutdown*` method called in the master while no `Listen` is running there is kept for the next `Listen`, whose master returns at once, without spawning children; see [Server Shutdown](#server-shutdown).

##### Security Considerations

Prefork changes the port-ownership model from strict single-owner binding to an intentional multi-listener setup. In shared hosts, a local co-resident attacker with sufficient privileges may be able to race for shared binds or receive a portion of traffic, depending on platform behavior and user boundaries.

- Run prefork only within a trusted boundary (same deployment unit / same trust domain).
- Use a dedicated service account for Fiber workers; avoid broad shared-user deployments.
- Prefer container or VM isolation and avoid shared host namespaces for unrelated workloads.
- If strict single-owner port semantics are required, run Fiber without prefork.

#### TLS

Prefer `TLSConfig` for TLS configuration so you can fully control certificates and settings. When `TLSConfig` is set, Fiber ignores `CertFile`, `CertKeyFile`, `CertClientFile`, `TLSMinVersion`, `AutoCertManager`, and `TLSConfigFunc`.

TLS serves HTTPs requests from the given address using certFile and keyFile paths as TLS certificate and key file.

```go title="TLS with cert and key files"
app.Listen(":443", fiber.ListenConfig{CertFile: "./cert.pem", CertKeyFile: "./cert.key"})
```

#### TLS with client CA certificate

`CertClientFile` only configures the client CA for mTLS when using `CertFile`/`CertKeyFile`. If `TLSConfig` is set, `CertClientFile` is ignored, so configure client CAs in the provided `tls.Config` instead.

```go title="TLS with client CA certificate"
app.Listen(":443", fiber.ListenConfig{
    CertFile:       "./cert.pem",
    CertKeyFile:    "./cert.key",
    CertClientFile: "./ca-chain-cert.pem",
})
```

#### TLS AutoCert support (ACME / Let's Encrypt)

Provides automatic access to certificates management from Let's Encrypt and any other ACME-based providers.

```go title="AutoCert (ACME) configuration"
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

#### Precedence and conflicts

- `TLSConfig` is preferred and ignores `CertFile`/`CertKeyFile`, `CertClientFile`, `AutoCertManager`, `TLSMinVersion`, and `TLSConfigFunc`.
- `AutoCertManager` cannot be combined with `CertFile`/`CertKeyFile`: `Listen` returns `fiber.ErrAutoCertWithCertFile`.

#### TLS with external certificate provider

Use `TLSConfig` to supply a base `tls.Config` that can fetch certificates at runtime. `TLSConfig` is cloned and used as-is.

```go title="TLSConfig with dynamic certificate provider"
app.Listen(":443", fiber.ListenConfig{
    TLSConfig: &tls.Config{
        GetCertificate: func(info *tls.ClientHelloInfo) (*tls.Certificate, error) {
            return myProvider.Certificate(info.ServerName)
        },
    },
})
```

#### Mutual TLS with TLSConfig

Use `TLSConfig` to configure mutual TLS by setting `ClientAuth` to a Require mode and `ClientCAs` to the roots it verifies against. This replaces `CertClientFile` when you manage TLS configuration directly.

```go title="TLSConfig with client CA pool"
certPEM := []byte(certPEMString)
keyPEM := []byte(keyPEMString)
caPEM := []byte(caPEMString)

cert, err := tls.X509KeyPair(certPEM, keyPEM)
if err != nil {
    log.Fatal(err)
}

clientCAs := x509.NewCertPool()
if ok := clientCAs.AppendCertsFromPEM(caPEM); !ok {
    log.Fatal("failed to append client CA")
}

app.Listen(":443", fiber.ListenConfig{
    TLSConfig: &tls.Config{
        Certificates: []tls.Certificate{cert},
        ClientAuth:   tls.RequireAndVerifyClientCert,
        ClientCAs:    clientCAs,
    },
})
```

Load certificates from memory or environment variables and provide them via `TLSConfig`.

```go title="TLSConfig with in-memory certificate"
certPEM := []byte(certPEMString)
keyPEM := []byte(keyPEMString)

cert, err := tls.X509KeyPair(certPEM, keyPEM)
if err != nil {
    log.Fatal(err)
}

app.Listen(":443", fiber.ListenConfig{
    TLSConfig: &tls.Config{
        Certificates: []tls.Certificate{cert},
    },
})
```

```go title="TLSConfig with certificate from environment"
certPEM := []byte(os.Getenv("TLS_CERT_PEM"))
keyPEM := []byte(os.Getenv("TLS_KEY_PEM"))

cert, err := tls.X509KeyPair(certPEM, keyPEM)
if err != nil {
    log.Fatal(err)
}

app.Listen(":443", fiber.ListenConfig{
    TLSConfig: &tls.Config{
        Certificates: []tls.Certificate{cert},
    },
})
```

#### TLS versions and cipher suites

When Fiber builds the `tls.Config` from `CertFile`/`CertKeyFile` or `AutoCertManager`, it sets only the minimum version, the certificates, the ALPN protocol and, for mTLS, the client CA settings. The ALPN protocol is `http/1.1`, the one the server speaks, beside `h2` with [`HTTP2`](#http2) and `acme-tls/1` for AutoCert: it is selected for a client that offers it, a client that offers only others fails the handshake with `no_application_protocol` ([RFC 7301, Section 3.2](https://www.rfc-editor.org/rfc/rfc7301#section-3.2)), and one that sends no ALPN extension is served. Set `NextProtos` in `TLSConfigFunc` to change the list. A `TLSConfig` is served as supplied, except that `HTTP2` adds `h2` to its `NextProtos`. Every other field keeps the default of Go's `crypto/tls` unless you set it in `TLSConfigFunc`, in `TLSConfig`, or on the listener you pass to [`Listener`](#listener).

- `TLSMinVersion` sets the minimum version: `tls.VersionTLS12` (the default) or `tls.VersionTLS13`. Fiber has no field for the maximum version; set `MaxVersion` on the `tls.Config`. Capping it at TLS 1.2 also turns off [post-quantum key exchange](#post-quantum-key-exchange), which needs TLS 1.3.
- Fiber does not check a `MinVersion` set in `TLSConfigFunc` or `TLSConfig`, and `crypto/tls` accepts TLS 1.0 and 1.1 when asked to. Keep it at `tls.VersionTLS12` or higher.
- `CipherSuites` lists the cipher suites allowed for TLS 1.0 to 1.2, and Go ignores its order. As of Go 1.26, the TLS 1.3 cipher suites (`TLS_AES_128_GCM_SHA256`, `TLS_AES_256_GCM_SHA384` and `TLS_CHACHA20_POLY1305_SHA256`) cannot be configured, so the list has no effect on TLS 1.3 connections.

```go title="Choose the TLS 1.2 cipher suites"
app.Listen(":443", fiber.ListenConfig{
    CertFile:    "./cert.pem",
    CertKeyFile: "./cert.key",
    TLSConfigFunc: func(cfg *tls.Config) {
        // Used for TLS 1.2 only. Go skips suites that do not match the certificate's key type.
        cfg.CipherSuites = []uint16{
            // ECDSA certificates
            tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
            tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
            // RSA certificates
            tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
            tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
        }
    },
})
```

#### Post-quantum key exchange

Go's `crypto/tls` uses hybrid post-quantum key exchanges by default, so a Fiber server offers them without any configuration. As of Go 1.26, which Fiber requires, the default key exchange groups include `X25519MLKEM768`, `SecP256r1MLKEM768` and `SecP384r1MLKEM1024`, which combine ML-KEM with a classical elliptic-curve exchange. This protects recorded traffic against later decryption by a quantum computer. Certificates and handshake signatures stay classical: as of Go 1.26, `crypto/tls` has no post-quantum signature schemes.

A connection uses one of these groups only when it negotiates TLS 1.3 and the client offers the group. Other clients fall back to a classical group such as `X25519`. The `GODEBUG` setting `tlsmlkem=0` turns off all three groups, and `tlssecpmlkem=0` turns off `SecP256r1MLKEM768` and `SecP384r1MLKEM1024`. Both can be set in the `GODEBUG` environment variable or with a `godebug` directive in your application's `go.mod`, where `godebug default=go1.25` implies `tlssecpmlkem=0`.

To require a post-quantum key exchange, allow only TLS 1.3 and these groups. `CurvePreferences` is an allow-list: Go ignores its order and refuses clients that offer none of its groups.

```go title="Require a post-quantum key exchange"
cert, err := tls.LoadX509KeyPair("./cert.pem", "./cert.key")
if err != nil {
    log.Fatal(err)
}

app.Listen(":443", fiber.ListenConfig{
    TLSConfig: &tls.Config{
        Certificates: []tls.Certificate{cert},
        MinVersion:   tls.VersionTLS13,
        CurvePreferences: []tls.CurveID{
            tls.X25519MLKEM768,
            tls.SecP256r1MLKEM768,
            tls.SecP384r1MLKEM1024,
        },
    },
})
```

To turn post-quantum key exchange off instead, list only classical groups, for example `[]tls.CurveID{tls.X25519, tls.CurveP256}`. A handler can read the group a connection negotiated:

```go title="Read the negotiated key exchange"
app.Get("/", func(c fiber.Ctx) error {
    state := c.RequestCtx().TLSConnectionState()
    if state == nil {
        return c.SendString("not TLS")
    }
    return c.SendString(state.CurveID.String()) // for example "X25519MLKEM768"
})
```

Fiber's [client](../client/rest.md#tls) and the [proxy middleware](../middleware/proxy.md) use the same Go defaults when you do not give them a TLS configuration, so they offer these groups too.

#### HTTP/2

With `HTTP2`, one TLS port serves both HTTP/2 and HTTP/1.1:

```go title="HTTP/2 next to HTTP/1.1"
app.Listen(":443", fiber.ListenConfig{
    CertFile:    "./cert.pem",
    CertKeyFile: "./cert.key",
    HTTP2:       true,
})
```

Go's `net/http` server reads the HTTP/2 requests, and your handlers, limits and timeouts apply to them as usual. `c.Protocol()` returns `HTTP/2`. HTTP/1.1 stays on fasthttp and is as fast as without `HTTP2`; a request over HTTP/2 takes more CPU time.

- WebSockets keep working, because browsers open them over HTTP/1.1. [`c.Hijack`](./ctx.md#hijack) does not work over HTTP/2.
- `ContinueHandler`, `ExpectHandler`, `FormValueFunc` and `MaxRequestsPerConn`, set on [`app.Server()`](#server), hold for HTTP/1.1 only. Go answers `Expect: 100-continue` itself.
- `c.RequestCtx().Done()` does not close when the server shuts down. Watch [`app.ShutdownSignal()`](#shutdownsignal), which closes for both protocols.
- A response does not close the connection, which the client's other requests share, so `Connection: close` has no effect. Clients are told to open another one when the server stops, after any [`ShutdownDelay`](#shutdown-behind-a-load-balancer). A request that is on its way then is not run. Clients send it again on the other connection, but for an upload that they cannot repeat.
- A client can run up to 100 requests at once on one connection, or as many as [`MaxConcurrentStreams`](#maxconcurrentstreams) says. [`Concurrency`](#concurrency) and the `MaxConnsPerIP` of [`app.Server()`](#server) count connections. A request that the client has given up counts until its handler returns, so give work that can block a time limit.
- With [`StreamRequestBody`](#streamrequestbody), read an upload soon or return: once a connection has four of 1 MiB or more that no handler reads, the client's other uploads on it wait.
- Go ends the connection, with every other request on it, when the trailer section of an upload arrives after the app has refused the upload.
- The names of request headers are in lower case with [`DisableHeaderNormalizing`](#disableheadernormalizing), as HTTP/2 sends them.
- A panic that no [recover middleware](../middleware/recover.md) catches is logged and ends the request. Over HTTP/1.1 it ends the process, as one in the callback of [`SendStreamWriter`](./ctx.md#sendstreamwriter) does over both.
- Go refuses some malformed requests by itself, such as one with a `Connection` field or a path like `/100%`. No handler sees them.
- `CipherSuites` that you set yourself need `TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256` or `TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256`, unless `MinVersion` is TLS 1.3. Otherwise `HTTP2` has no effect.
- Without TLS, `HTTP2` has no effect. Behind a proxy that terminates TLS, the [proxy serves HTTP/2](../guide/reverse-proxy.md#enabling-http2).
- A listener passed to [`Listener`](#listener) has to offer HTTP/2 itself, with `NextProtos: []string{"h2", "http/1.1"}` in its `tls.Config`, and so does each config that a `GetConfigForClient` of yours returns.

### Listener

You can pass your own [`net.Listener`](https://pkg.go.dev/net/#Listener) using the `Listener` method. This method can be used to enable TLS/HTTPS with a custom tls.Config.

```go title="Signature"
func (app *App) Listener(ln net.Listener, config ...ListenConfig) error
```

```go title="Examples"
ln, err := net.Listen("tcp", ":3000")
if err != nil {
    log.Fatal(err)
}

cer, err := tls.LoadX509KeyPair("server.crt", "server.key")
if err != nil {
    log.Fatal(err)
}

ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cer}})

log.Fatal(app.Listener(ln))
```

`Listener` serves the listener exactly as supplied. It ignores the TLS fields of the `ListenConfig` (`CertFile`, `CertKeyFile`, `CertClientFile`, `TLSConfig`, `TLSConfigFunc`, `AutoCertManager` and `TLSMinVersion`), `EnablePrefork` and `ListenerAddrFunc`, and it logs a warning when it is given a TLS field or `EnablePrefork`. To serve TLS, wrap the listener with `tls.NewListener` as above; to require client certificates, give that `tls.Config` a `ClientAuth` Require mode and the `ClientCAs` to verify against. `GracefulContext`, `ShutdownTimeout`, `BeforeServeFunc`, `DisableStartupMessage` and `EnablePrintRoutes` work as they do for `Listen`.

## Server

Server returns the underlying [fasthttp server](https://godoc.org/github.com/valyala/fasthttp#Server). Fiber wraps its `ConnState` and `HeaderReceived` callbacks when it starts serving, and keeps calling the ones you set, including ones set in an `OnListen` hook or in `BeforeServeFunc`. Set them before the server serves: a callback assigned while it is serving replaces Fiber's wrapper. Of an [HTTP/2](#http2) connection, `ConnState` hears when it is new and when it is closed, not when it is active or idle.

Fiber reads request bodies itself, so that the memory a body takes grows with the data that has arrived and not with the length a client declares. For this it also turns on the server's own `StreamRequestBody` and wraps its `Handler` and `ExpectHandler` when it starts serving, and keeps calling yours; a handler finds the body in memory, held to [`BodyLimit`](#bodylimit) or to the `MaxRequestBodySize` your `HeaderReceived` returned. With [`StreamRequestBody`](#streamrequestbody) in the config, or set on the server before it starts, the body is left to the handler instead.

```go title="Signature"
func (app *App) Server() *fasthttp.Server
```

```go title="Examples"
func main() {
    app := fiber.New()

    app.Server().MaxConnsPerIP = 1

    // ...
}
```

## Server Shutdown

Shutdown gracefully shuts down the server without interrupting any active connections. Shutdown works by first closing all open listeners and then waits indefinitely for all connections to return to idle before shutting down.

ShutdownWithTimeout stops waiting once the timeout expires and returns `context.DeadlineExceeded`; it does not close connections that are still active.

ShutdownWithContext does the same, bounded by the context instead of a timeout.

If [`ShutdownDelay`](#shutdown-behind-a-load-balancer) is set, all three let the server keep serving for that long before they close the listeners.

Shutdown hooks will still be executed, even if an error occurs during the shutdown process, as they are deferred to ensure cleanup happens regardless of errors.

```go
func (app *App) Shutdown() error
func (app *App) ShutdownWithTimeout(timeout time.Duration) error
func (app *App) ShutdownWithContext(ctx context.Context) error
```

:::info How long does shutdown wait?
`Shutdown` / `ShutdownWithTimeout` / `ShutdownWithContext` wait for **in-flight handlers** (including streaming responses written with `SendStream` / `SendStreamWriter`) until they return or the timeout fires. The timeout is measured from the start of shutdown and does not include a `ShutdownDelay`; if a handler finishes before the deadline, shutdown returns without waiting for the full timeout.

An HTTP/1.1 response written once the shutdown has begun carries `Connection: close` ([RFC 9112, Section 9.6](https://www.rfc-editor.org/rfc/rfc9112#section-9.6)), so the client sends its next request on another connection. Two kinds of response leave it out until the `OnPreShutdown` hooks and any `ShutdownDelay` are done:

- A response that upgrades the connection. After that point it carries the field too, and a handler registered with [`Hijack`](./ctx.md#hijack) is not called for it.
- With `StreamRequestBody` set, the response to an upload that the app did not read to its end. The client may still be sending the body, and could lose the response if the connection were closed. If the body is chunked or the response is a stream, Fiber cannot tell how much was read. It then leaves the field out unless the app read the body with `c.Body()`.

Call `Shutdown*` from a separate goroutine while `Listen` / `Listener` runs, and keep the process alive until `Shutdown*` returns. Set a non-zero `ReadTimeout`: a connection that has not sent its first request yet, such as a browser preconnect, otherwise holds the shutdown until the timeout, or forever with `Shutdown`. Long-lived streams should end once `c.RequestCtx().Done()` is closed.

`ListenConfig.ShutdownTimeout` is applied only when Fiber runs its **built-in** graceful shutdown path (for example with `GracefulContext`). If you call `app.ShutdownWithTimeout` yourself, that argument is the one that applies. On that built-in path `Listen` / `Listener` returns only once the shutdown has finished, so the caller may exit as soon as it returns; an explicit `Shutdown*` call still needs the process kept alive until it returns. That wait includes the `OnPreShutdown` and `OnPostShutdown` hooks, which `ShutdownTimeout` does not bound. The `OnPreShutdown` and `OnPostShutdown` hooks run exactly once per shutdown, whether it was started by the context or by an explicit `Shutdown*` call, and not at all when `Listen` cannot bind its address, even if the `GracefulContext` is already done. When `Listen` fails after that, for example because `BeforeServeFunc` returned an error, they run only if a `GracefulContext` has already started the shutdown.

A `GracefulContext` can also be done before the server serves: canceled while the app is still starting up, or already done when `Listen` / `Listener` is called. The shutdown starts as soon as the app has its listener (`Listen` has bound its address, or `Listener` was handed one) and `Listen` / `Listener` returns once it has finished, so a signal that arrives during startup cannot leave the process serving. The startup still runs to completion, so the `OnListen` hooks, the startup message and `BeforeServeFunc` can run after the shutdown hooks; do not count on services or `SharedStorage` being open in them. Connections are accepted until the `OnPreShutdown` hooks are done, and a server that starts to serve after that point accepts none. There is no `ShutdownDelay` in this case, because only a server that is already serving waits for one.

An explicit `Shutdown*` call can come before the server serves as well: while `Listen` / `Listener` is still starting up, or before either is called, for example when `app.Shutdown()` follows `go app.Listen(":3000")` before that goroutine has started. The shutdown runs its hooks and returns as usual, and it stops every `Listen` / `Listener` call that is running, counting a `Listen` call only once it has bound its address and its `ListenerAddrFunc` has returned; when no call is running, it stops the next call instead. A call stopped this way still runs its startup to completion, as above, and then returns `nil`, or the error of a startup that failed, such as one that `BeforeServeFunc` returned; it accepts connections only while the `OnPreShutdown` hooks are still running. Only a shutdown that finds no call running, neither when it begins nor once its `OnPreShutdown` hooks are done, is kept for the next one, and for one call only, so the app can be served again after a shutdown: a `Listen` / `Listener` call made after a shutdown that stopped a running call serves as usual, and so does a `Listen` call that was still binding its address, or inside its `ListenerAddrFunc`, while that shutdown ran. The call that takes a kept shutdown logs a warning that says so, as its caller may not mean to stop it, for example one that calls `Shutdown` to clean up after a `Listen` that failed to bind and then retries on another address. That call does not watch its `GracefulContext`, as the app is shut down already, so the shutdown hooks run once even when that context is done. A prefork master is the exception to running the startup to completion: it spawns no more children once a shutdown has begun, and does not run the `OnListen` hooks if some are missing. One that takes a kept shutdown returns at once, and runs neither the `OnFork` nor the `OnListen` hooks.

With prefork enabled, a shutdown of the master stops its children too; see [Prefork](#prefork).
:::

### Shutdown behind a load balancer

A load balancer keeps sending requests to an instance until it notices that the instance is shutting down. A server that stops right away refuses the requests that arrive in the meantime. Set `ShutdownDelay` to keep serving them, and let the readiness check fail while [`IsShuttingDown`](#isshuttingdown) is true:

```go title="Example"
package main

import (
    "cmp"
    "context"
    "log"
    "os"
    "os/signal"
    "syscall"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/healthcheck"
)

func main() {
    ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer stop()

    // SHUTDOWN_DELAY=15s in production. Unset in development, Ctrl+C stops the app without a wait.
    delay, err := time.ParseDuration(cmp.Or(os.Getenv("SHUTDOWN_DELAY"), "0s"))
    if err != nil {
        log.Fatal(err)
    }

    app := fiber.New()

    app.Get(healthcheck.ReadinessEndpoint, healthcheck.New(healthcheck.Config{
        Probe: func(c fiber.Ctx) bool {
            return !c.App().IsShuttingDown()
        },
    }))

    err = app.Listen(":3000", fiber.ListenConfig{
        GracefulContext: ctx,
        ShutdownDelay:   delay,            // keep serving
        ShutdownTimeout: 10 * time.Second, // then finish the running requests
    })
    if err != nil {
        log.Fatal(err)
    }
}
```

A shutdown then goes through these steps:

1. `IsShuttingDown` turns true and the readiness check answers `503 Service Unavailable`. The `OnPreShutdown` hooks run.
2. The server keeps serving for `ShutdownDelay`. Clients that hold a connection open move to another instance too, because the responses carry `Connection: close`. Over [HTTP/2](#http2), they move in the next step.
3. The [`ShutdownSignal`](#shutdownsignal) channel closes and the server stops accepting connections. Requests that are still running have `ShutdownTimeout` to finish, minus the time the `OnPreShutdown` hooks took.
4. The `OnPostShutdown` hooks run, and `Listen` returns.

How long the delay has to be depends on what is in front of the app:

- A load balancer with its own health check takes an instance out after a number of failed checks. The delay has to be longer than the check interval times that number. If the check runs every 5 seconds and has to fail twice, that means more than 10 seconds.
- Kubernetes takes a pod out of its Service when it deletes the pod, whatever the readiness probe says, and sends the `SIGTERM` at the same time. The delay covers the time until every node and ingress controller has caught up, usually a few seconds. A `preStop` hook that sleeps gives the same time, but the app gets the signal only after the hook, so it cannot send `Connection: close` in the meantime.

A process that takes too long to stop is killed: by default after 30 seconds on Kubernetes (`terminationGracePeriodSeconds`) and after 10 seconds with `docker stop`. The sum of `ShutdownDelay` and `ShutdownTimeout`, plus the time your shutdown hooks take, has to fit in that time, and so does a `preStop` hook on Kubernetes. With [prefork](#prefork), the `OnPreShutdown` hooks run in the master first and then in the children that have not got the signal themselves, and children that do not exit in time can take `PreforkShutdownGracePeriod` longer.

Do not replace the delay with a `time.Sleep` in an `OnPreShutdown` hook. The time the hooks take counts toward `ShutdownTimeout`. Requests that are still running after the sleep then have less time to finish, or none.

The delay applies to every shutdown of a server that is already serving:

- `Shutdown`, `ShutdownWithTimeout` and the shutdown of a `GracefulContext` all wait for it, and it does not count toward the timeout.
- The context of `ShutdownWithContext` covers the delay too. If its deadline ends within the delay, running requests get no time to finish, and Fiber logs a warning.
- With more than one `Listen` or `Listener` call, the longest delay counts, because the server stops as a whole.
- Overlapping shutdowns share one delay. The server stops once the first of them is done with it, and none of them waits for running requests longer than that one does. To end the delay early, for example on a second signal, call `app.ShutdownWithTimeout(0)`: the server stops as soon as that call's own `OnPreShutdown` hooks are done, and does not wait for running requests.

### IsShuttingDown

`IsShuttingDown` reports whether a shutdown of the app is in progress, however it was started. It turns `true` before the `OnPreShutdown` hooks run and `false` once the `OnPostShutdown` hooks are done. An app that listens again afterwards is ready. In a handler, call it on `c.App()`, which is the app that serves the request, even if the handler belongs to a mounted app.

```go title="Signature"
func (app *App) IsShuttingDown() bool
```

```go title="Example"
app.Get("/readyz", func(c fiber.Ctx) error {
    if c.App().IsShuttingDown() {
        return c.SendStatus(fiber.StatusServiceUnavailable)
    }
    return c.SendStatus(fiber.StatusOK)
})
```

### ShutdownSignal

`ShutdownSignal` returns a channel that is closed while a shutdown of the app runs: from the end of its `OnPreShutdown` hooks and any `ShutdownDelay` until the server has shut down or the shutdown gave up waiting, before its `OnPostShutdown` hooks. A handler that blocks, such as one that streams, can watch it to return in time, as the shutdown waits for every connection. Once no shutdown is in that span, the next call returns a new, open channel, so take it for each request. A shutdown of the server alone, such as `app.Server().Shutdown()`, does not close it.

```go title="Signature"
func (app *App) ShutdownSignal() <-chan struct{}
```

```go title="Example"
app.Get("/next", func(c fiber.Ctx) error {
    select {
    case msg := <-messages:
        return c.SendString(msg)
    case <-c.App().ShutdownSignal():
        return fiber.ErrServiceUnavailable
    }
})
```

## Helper functions

### NewError

NewError creates a new `*fiber.Error` with an optional message. Without one, the message is the standard text of the status code.

```go title="Signature"
func NewError(code int, message ...string) *Error
```

```go title="Example"
app.Get("/", func(c fiber.Ctx) error {
    return fiber.NewError(782, "Custom error message")
})
```

### NewErrorf

NewErrorf creates a new `*fiber.Error` with an optional formatted message. With two or more arguments, the first is the format string.

```go title="Signature"
func NewErrorf(code int, message ...any) *Error
```

```go title="Example"
app.Get("/", func(c fiber.Ctx) error {
    return fiber.NewErrorf(782, "Custom error %s", "message")
})
```

### CopyCtx

CopyCtx copies what a request holds, for work that reads it once the request's handler returned or on another goroutine. A request's own `Ctx` is not to be read then: Fiber reuses it for the next request.

The copy holds the method, the target, the headers, the addresses and the TLS state of the connection, the Locals and the context of `c.Context()`, as they were when it was made. `Ctx` builds a `fiber.Ctx` of its own of the copy and returns the function that gives it back; any number may be built of one copy, at once and on any goroutine. `Release` gives the copy back once every `Ctx` built of it was.

```go title="Signature"
func CopyCtx(c Ctx) *CtxCopy

func (k *CtxCopy) Ctx() (c Ctx, done func())
func (k *CtxCopy) Release()
```

```go title="Example"
app.Post("/report", func(c fiber.Ctx) error {
    cp := fiber.CopyCtx(c)
    go func() {
        defer cp.Release()
        cc, done := cp.Ctx()
        defer done()
        log.Infof("building the report %s asked for from %s", cc.Locals("user"), cc.IP())
    }()
    return c.SendStatus(fiber.StatusAccepted)
})
```

The body, the response and the params of the route are not copied, and a `Ctx` built of a copy is in no chain of handlers: `c.Next` is not for it. What a handler writes to it reaches no client: its response is its own, and its connection carries no bytes. The Locals are the values the request held, not copies of them, so one a middleware changes or releases as the request ends is seen changed. A string Local is copied, and so are a string key and the params `fiber.DomainParam` returns, since one read of the request, as `c.Get` returns it, points into memory the next request reuses, unless the app sets `Immutable`; a string inside another value, such as a field of a struct, a string of a type of its own and a `[]byte` are not: copy them, as with `utils.CopyString`, before storing them. The [session](../middleware/session.md) middleware gives such a `Ctx` no session: `session.FromContext` returns `nil` for it, since the middleware it would return goes back to a pool when the request ends, and `Store.Get` loads the session the copied request names. A `*session.Session` you stored in a Local is left out for the same reason, so that Local is `nil`. A value stored in a Local of such a `Ctx` is not closed when the `Ctx` is given back, as one of a request is when the request ends: close what you store.

The context of `c.Context()` is the request's too, so it is canceled when that is, as the [timeout](../middleware/timeout.md) middleware does once its handler returned: give work that goes on `context.WithoutCancel(cc.Context())`. A context derived from the `Ctx` itself, as `context.WithValue(c, key, value)` is, still reads the Locals of that `Ctx`, by then those of another request. Derive it from `c.Context()` before you pass it to `c.SetContext`. What a copy leaves out of the Locals, such as a `*session.Session`, its context does not return either. It is wrapped for that, so a type assertion on `c.Context()` to a context type of your own fails there: store such a value in the context and read it with `Value`.

The function that gives a `Ctx` back does not wait for a handler that goes on with its request, such as a `net/http` handler that flushed. That handler keeps the request, and no other `Ctx` is built on it.

### IsSameOrigin

IsSameOrigin reports whether the value of an `Origin` header names the origin a request was sent to: its scheme, its host and its port, where a port left out is the scheme's own. It is how the [CSRF](../middleware/csrf.md) middleware tells a request a page of the app itself sent from one a page of another site sent. No origin, `null`, a value that is no URL and one without a host are not the same origin. It compares with the request's own host, so it does not stop DNS rebinding, where a page reaches the app under the attacker's host name and both headers name it: check the host as well, as the [hostauthorization](../middleware/hostauthorization.md) middleware does.

```go title="Signature"
func IsSameOrigin(c Ctx, origin string) bool
```

```go title="Example"
app.Use(func(c fiber.Ctx) error {
    if origin := c.Get(fiber.HeaderOrigin); origin != "" && !fiber.IsSameOrigin(c, origin) {
        return fiber.ErrForbidden // a page of another site sent the request
    }
    return c.Next()
})
```

The scheme and the host are those `c.Scheme()` and `c.Host()` report. Behind a proxy that ends TLS, the app has to trust the proxy, with [`TrustProxy`](#trustproxy), for them to be the ones the browser used.

### NewOriginList

NewOriginList reads a list of origins as the [CORS](../middleware/cors.md) middleware reads its `AllowOrigins`, and `Allows` reports whether the value of an `Origin` header is on it. An entry is an origin as a browser sends it, a scheme and a host without the port of the scheme, such as `"https://app.example.com"`. It may name the subdomains of a host, as `"https://*.example.com"`, and `"*"` names every origin. The scheme may be any, so the origin of an app's own pages, as `"tauri://localhost"`, can be listed. An entry that is none of these is refused with an error that is `ErrInvalidOrigin`, and so is one without a scheme, one whose host is empty or has an empty label, as `"https://.example.com"`, and one with a port that a browser leaves out or writes otherwise, as `"https://app.example.com:443"` or `"https://app.example.com:08443"`, which no request would match.

```go title="Signature"
func NewOriginList(entries ...string) (OriginList, error)

func (l OriginList) Allows(origin string) bool
```

```go title="Example"
allowed, err := fiber.NewOriginList("https://app.example.com", "https://*.example.org")
if err != nil {
    log.Fatal(err)
}

app.Use(func(c fiber.Ctx) error {
    origin := c.Get(fiber.HeaderOrigin)
    if origin != "" && !fiber.IsSameOrigin(c, origin) && !allowed.Allows(origin) {
        return fiber.ErrForbidden
    }
    return c.Next()
})
```

`Allows` compares the origin in whatever letter case it is written. No origin is on no list, and the zero `OriginList` is an empty one.

### IsChild

IsChild determines if the current process is a result of Prefork.

```go title="Signature"
func IsChild() bool
```

```go title="Example"
// Config app
app := fiber.New()

app.Get("/", func(c fiber.Ctx) error {
    if !fiber.IsChild() {
        fmt.Println("I'm the parent process")
    } else {
        fmt.Println("I'm a child process")
    }
    return c.SendString("Hello, World!")
})

// ...

// With prefork enabled, the parent process will spawn child processes
app.Listen(":8080", fiber.ListenConfig{EnablePrefork: true})
```
