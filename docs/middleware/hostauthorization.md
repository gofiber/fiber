---
id: hostauthorization
---

# Host Authorization

Host authorization middleware for [Fiber](https://github.com/gofiber/fiber) that validates the incoming `Host` header against a configurable allowlist. It protects against [DNS rebinding attacks](https://en.wikipedia.org/wiki/DNS_rebinding), in which an attacker-controlled domain resolves to the application's internal IP and browsers then send requests with a malicious Host header.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/hostauthorization"
)
```

Once your Fiber app is initialized, choose one of the following approaches:

### Basic Usage

```go
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"api.myapp.com"},
}))

app.Get("/users", func(c fiber.Ctx) error {
    return c.JSON(getUsers())
})

// Host: api.myapp.com → 200 OK
// Host: evil.com      → 403 Forbidden
```

### Subdomain Wildcards

A `*.` prefix matches any subdomain but **not** the bare domain itself:

```go
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"*.myapp.com"},
}))

// Host: api.myapp.com  → 200 OK
// Host: www.myapp.com  → 200 OK
// Host: myapp.com      → 403 Forbidden
```

To allow both the bare domain and all subdomains, include both:

```go
AllowedHosts: []string{"myapp.com", "*.myapp.com"},
```

### Internationalized Domain Names (IDN)

Browsers always transmit the `Host` header in ASCII (Punycode) form, so IDN entries in `AllowedHosts` are converted to Punycode at startup. You can configure entries in either form; the two are equivalent:

```go
AllowedHosts: []string{"münchen.example.com"}                 // Unicode
AllowedHosts: []string{"xn--mnchen-3ya.example.com"}          // Punycode (what the browser sends)
```

Both match an incoming request whose Host header is `xn--mnchen-3ya.example.com`. A request `Host` that holds a byte outside ASCII, such as `münchen.example.com` sent raw, or a full-width letter, is rejected instead of being converted: [`app.Domain`](../api/app.md#domain) matches the host as sent, so a guard registered there would not run for the name it converts to.

### Skipping Health Checks

Use `Next` to bypass host validation for specific paths:

```go
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"myapp.com", "*.myapp.com"},
    Next: func(c fiber.Ctx) bool {
        return c.Path() == "/healthz"
    },
}))

// Host: evil.com GET /healthz → 200 OK (skipped)
// Host: evil.com GET /users   → 403 Forbidden
```

### Dynamic Validation

Use `AllowedHostsFunc` for hosts that can't be known at startup:

```go
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHostsFunc: func(host string) bool {
        // Look up tenant domains from database, cache, etc.
        return isRegisteredTenant(host)
    },
}))
```

`AllowedHostsFunc` is only called when static `AllowedHosts` don't match, so you can combine both:

```go
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"myapp.com", "*.myapp.com"},
    AllowedHostsFunc: func(host string) bool {
        return isRegisteredCustomDomain(host)
    },
}))
```

### Custom Error Response

The default response is 403 Forbidden, and 421 Misdirected Request ([RFC 9110 §15.5.20](https://www.rfc-editor.org/rfc/rfc9110#section-15.5.20)) [over HTTP/2 and HTTP/3](#proxy-support). 421 is semantically closer for "wrong host for this server", and CDNs like Cloudflare and Fastly use it for this case. Over HTTP/1.1 either is reasonable. Over HTTP/2 and HTTP/3, a browser asks the right server only after a 421:

```go
// The default status with a JSON body
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"myapp.com"},
    ErrorHandler: func(c fiber.Ctx, err error) error {
        status := fiber.StatusForbidden
        isLetThrough := c.Get(fiber.HeaderOrigin) != "" && c.GetRespHeader(fiber.HeaderAccessControlAllowOrigin) != ""
        if p := c.Protocol(); (p == "HTTP/2" || p == "HTTP/3") && !isLetThrough {
            status = fiber.StatusMisdirectedRequest
        }
        return c.Status(status).JSON(fiber.Map{
            "error": "unauthorized host",
        })
    },
}))

// 421 Misdirected Request — closer to the RFC-defined semantics
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"myapp.com"},
    ErrorHandler: func(c fiber.Ctx, _ error) error {
        return c.SendStatus(fiber.StatusMisdirectedRequest) // 421
    },
}))
```

### Combined with Domain() Router

`hostauthorization` rejects requests for hosts that are not allowed, and [`Domain()`](https://docs.gofiber.io/api/app#domain) routes the allowed ones to their handlers:

```go
// Security layer — reject anything not from our hosts
app.Use(hostauthorization.New(hostauthorization.Config{
    AllowedHosts: []string{"myapp.com", "*.myapp.com"},
    Next: func(c fiber.Ctx) bool {
        return c.Path() == "/healthz"
    },
}))

// Routing layer — direct allowed hosts to the right handlers
app.Domain("api.myapp.com").Get("/users", listUsers)
app.Domain(":tenant.myapp.com").Get("/dashboard", tenantDashboard)
app.Get("/healthz", healthCheck)
```

## Config

| Property         | Type                          | Description                                                                                       | Default |
|:-----------------|:------------------------------|:--------------------------------------------------------------------------------------------------|:--------|
| Next             | `func(fiber.Ctx) bool`        | Defines a function to skip this middleware when returned true.                                     | `nil`   |
| AllowedHosts     | `[]string`                    | List of permitted hosts. Supports exact match and subdomain wildcard (`*.example.com`).            | `nil`   |
| AllowedHostsFunc | `func(string) bool`           | Dynamic validator called only when no static AllowedHosts rule matches. Receives the normalized hostname: port stripped, trailing dot removed, IPv6 brackets removed, lowercased, IPv6 written in its canonical form. The string is only valid during the call; copy it to keep it.  | `nil`   |
| ErrorHandler     | `fiber.ErrorHandler`          | Called when a request is rejected. Receives `ErrForbiddenHost` as the error.                      | 403, or 421 over HTTP/2 and HTTP/3 |

Either `AllowedHosts` or `AllowedHostsFunc` (or both) must be provided. The middleware panics at startup if neither is set.

## Default Config

```go
var ConfigDefault = Config{}
```

There is no useful default: you must provide at least `AllowedHosts` or `AllowedHostsFunc`.

## Host Matching

The middleware matches hosts in this order:

1. Exact match: case-insensitive, with the port and trailing dot stripped and IDN labels in Punycode form
2. Subdomain wildcard: `"*.myapp.com"` matches `api.myapp.com` but not `myapp.com`
3. `AllowedHostsFunc`: called only if no static rule matched

The first match wins. If nothing matches, `ErrorHandler` is called.

## Host Normalization

Before matching, the host of each request is normalized, and the `AllowedHosts` entries are normalized once at startup:

- Port is stripped (`example.com:8080` → `example.com`)
- Trailing dot removed (`example.com.` → `example.com`)
- IPv6 brackets removed (`[::1]` → `::1`)
- IPv6 addresses written in their RFC 5952 Section 4 form (`[0:0:0:0:0:0:0:1]` → `::1`, `[2001:0db8::0001]` → `2001:db8::1`), so every spelling of one IPv6 address matches. `AllowedHostsFunc` receives this canonical form. An embedded IPv4 part is written in hex (`[64:ff9b::192.0.2.33]` → `64:ff9b::c000:221`), not in the mixed notation RFC 5952 Section 5 recommends
- An IPv4-mapped entry is the IPv4 address it maps: `[::ffff:10.0.0.5]` in `AllowedHosts` admits `10.0.0.5`. A request host in that form (`[::ffff:7f00:1]`) is rejected, since `app.Domain` would not see it as the IPv4 host
- An IPv6 literal never matches a `*.` subdomain rule
- Lowercased
- IDN labels of an entry converted to ASCII/Punycode (`münchen.example.com` → `xn--mnchen-3ya.example.com`); a request host outside ASCII is rejected
- RFC 1035 length limits enforced at startup: ≤253 chars total, ≤63 chars per label (panic on violation)

An entry in the leading-dot form some other tools use (`.myapp.com`) also panics at startup; write `*.myapp.com` instead. So does any other entry no request could match: a URL (`https://myapp.com`, `http://localhost:3000`), a `%` such as a zoned `[fe80::1%25eth0]`, a port that is not numeric (`allowed.com:http`, `example.com:`), brackets around anything but an IPv6 address (`[allowed.com]`, `[127.0.0.1]:80`, `[allowed.com:443]`), another colon that is not part of an IPv6 address (`[2001:db8::g]`, `a:b:c`), and a `*.` entry holding an IP address (`*.127.0.0.1`, `*.[::1]`, `*.[::ffff:1.2.3.4]`).

An entry that is not a valid hostname is logged as a warning and ignored, and the other entries still apply: a `*` anywhere but in the `*.` prefix (`*`, `api.*.com`), characters other than letters, digits, hyphens and dots (`my_service`, `example.com/api`), an empty label (`a..b`), and an entry without a name (`:3000`).

For a byte outside ASCII, a `<`, `>` or `"`, or a zoned IPv6 address in the `Host` header itself, Fiber answers `400 Bad Request` before the middleware or its `ErrorHandler` runs. The middleware refuses them in `X-Forwarded-Host`. The `Host` header of an absolute-form request (`GET http://example.com/ HTTP/1.1`) is ignored and not checked. For a `CONNECT` request, the middleware checks the host its request line names instead of the `Host` header, unless the target is a path. A trusted proxy's `X-Forwarded-Host` comes before either.

A request host that is not a well-formed authority is rejected with `ErrorHandler` before matching, so `AllowedHostsFunc` never sees it. That covers an empty or missing `Host`, userinfo in `X-Forwarded-Host` (`allowed.com:443@attacker.example`), a port that is empty, not numeric or above 65535, malformed IPv6 brackets, brackets around anything but an IPv6 address (`[allowed.com:443]`) or an IPv6 literal without brackets, a zoned IPv6 address (`fe80::1%eth0`), an IPv4-mapped address in brackets (`[::ffff:127.0.0.1]`), any byte outside ASCII (`münchen.example.com` sent raw), and a hostname with an empty label (`a..b`), a label that starts or ends with a hyphen or is longer than 63 characters, a name longer than 253 bytes, or any character besides letters, digits, hyphens and dots (underscores included).

fasthttp answers some of these requests itself, before routing: an HTTP/1.1 request with a missing or empty `Host`, and any request whose `Host` it cannot parse (for example a space or `/` in the name, a port that is not numeric, unbalanced IPv6 brackets, an IPv6 literal without brackets, anything but an IPv6 address in brackets, or a zone not written as `%25`), gets `400 Bad Request`. Fiber still runs the `Use` middleware for such a request, so `ErrorHandler` is called, but the app's `ErrorHandler` then writes the final response over it: with the default one the client receives the `400`. The `ErrorHandler` response reaches the client for an HTTP/1.0 request without `Host`, for a `Host` that fasthttp and Fiber accept and the middleware rejects (`a..b`, an empty port, a port above 65535, an underscore, or an IPv4-mapped address in brackets) and for a malformed `X-Forwarded-Host`. For a request target in the absolute form (`GET http://example.com/ HTTP/1.1`), fasthttp takes the host from the target and never parses the `Host` header, so a `Host` it could not parse is not answered with `400` then. A missing or empty one still is.

fasthttp also answers any request whose `Host` header holds userinfo (`allowed.com:443@attacker.example`) with `400 Bad Request`, whatever the form of the target. The middleware still runs, as for the other requests fasthttp refuses, and checks what follows the last `@`, here `attacker.example`, or the host of an absolute-form target, unless a trusted proxy sent an `X-Forwarded-Host`. Its `ErrorHandler` is called if that host is not allowed, but the app's `ErrorHandler` writes the final response either way. The [error handling guide](../guide/error-handling.md#errors-before-a-handler-runs) lists the exceptions for requests refused before routing: a method `GETOnly` rejects runs no middleware, and a timeout response written on the way is the one sent.

## Filtering by Client IP

This middleware filters by the `Host` *header*, not by the client's source IP. [`TrustProxy` / `TrustProxyConfig`](https://docs.gofiber.io/whats_new#trusted-proxies) do not filter clients either: they only decide which peers may supply forwarded headers such as `X-Forwarded-For` and `X-Forwarded-Host`. To restrict access by client IP, use the [IP filter](./ipfilter.md) middleware, or filter in the proxy or firewall.

## Proxy Support

The middleware reads the host with `c.Host()`, which uses the first non-empty value of `X-Forwarded-Host` when [`TrustProxy`](https://docs.gofiber.io/api/fiber#trustproxy) is enabled and the request comes from a proxy listed in `TrustProxyConfig`. When `TrustProxy` is disabled (the default), `X-Forwarded-Host` is ignored and the raw `Host` header is used. Either value goes through the same validation, so a malformed `X-Forwarded-Host` is rejected too.

Over [HTTP/2](../api/fiber.md#http2), the host is the `:authority` pseudo-header, which `c.Host()` returns. A browser uses one HTTP/2 connection for all hosts that the certificate names and that resolve to the same address, so a request can reach an app that does not serve its host. The default answer over HTTP/2 is therefore `421 Misdirected Request`: the browser then asks again on a connection of its own. The same holds for HTTP/3 behind [`adaptor.FiberApp`](./adaptor.md). With [`SkipUnmatchedRoutes`](../api/fiber.md#skipunmatchedroutes) or [`GETOnly`](../api/fiber.md#getonly), the app answers some of these requests with `404` or `405` before the middleware runs, and the browser asks nobody else.

Register the middleware in front of [CORS](./cors.md), which otherwise answers a preflight request for the other app, and the browser takes the policy of this app for the one of that app. Behind CORS, the default answer to a request that the policy has let through stays `403`: the browser would send it to the other app without asking for a policy again.

## RFC Compliance

- RFC 9110 Section 7.2: host and port are separate components, and the port is stripped before matching
- RFC 9110 Section 7.4: a server decides whether it is configured to process requests for the target URI, and may reject a misdirected one
- RFC 9112 Section 3.2: an HTTP/1.1 request without a Host header is answered with `400 Bad Request`; fasthttp does this before the middleware's response is sent
- RFC 1035: `AllowedHosts` entries are validated against the 253-char total / 63-char per-label limits
- Returns 403 Forbidden (not 400), or 421 over HTTP/2 and HTTP/3, for a host that is not allowed, because the request is syntactically valid but semantically unauthorized. The same `403` is the default for an HTTP/1.0 request without `Host` and for a malformed host that fasthttp and Fiber accept. An HTTP/1.1 request with a missing or empty `Host`, or with a `Host` fasthttp cannot parse, gets `400 Bad Request` from fasthttp before routing, which is what RFC 9112 Section 3.2 asks for (a `Host` it cannot parse is ignored for an absolute-form target, see above). The middleware's `ErrorHandler` runs for it, but the app's `ErrorHandler` decides the final response (see [Host Normalization](#host-normalization))

:::note
RFC 9110 §15.5.20 defines 421 Misdirected Request as a semantically closer response for host mismatches ("the request was directed at a server unable or unwilling to produce an authoritative response for the target URI"). CDNs like Cloudflare and Fastly use 421 for this case. To use 421 instead of 403 over HTTP/1.1 too, set a custom `ErrorHandler`:

```go
ErrorHandler: func(c fiber.Ctx, err error) error {
    return c.SendStatus(fiber.StatusMisdirectedRequest) // 421
},
```

:::
