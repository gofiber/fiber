---
id: ipfilter
---

# IP Filter

IP filter middleware for [Fiber](https://github.com/gofiber/fiber) that admits or refuses a request by its client IP address, against lists of IP addresses and CIDR prefixes. Use it to keep an admin or metrics route to an office network or a VPN, or to refuse address ranges that abuse an API.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/ipfilter"
)
```

Once your Fiber app is initialized, choose one of the following approaches:

### Allow List

```go
app.Use("/admin", ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"10.0.0.0/8", "192.0.2.7", "2001:db8::/32"},
}))

// 10.1.2.3    → next handler
// 203.0.113.9 → 403 Forbidden
```

### Deny List

```go
app.Use(ipfilter.New(ipfilter.Config{
    DeniedIPs: []string{"198.51.100.0/24"},
}))

// 198.51.100.4 → 403 Forbidden
// 203.0.113.9  → next handler
```

### Both Lists

A denied address is refused even when an allowed entry covers it too:

```go
app.Use(ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"10.0.0.0/8"},
    DeniedIPs:  []string{"10.0.13.0/24"},
}))

// 10.0.1.2  → next handler
// 10.0.13.2 → 403 Forbidden, denied
// 11.0.0.1  → 403 Forbidden, not allowed
```

### Dynamic Decisions

`AllowedIPsFunc` decides for an address that no `AllowedIPs` or `DeniedIPs` entry matches, so the static lists stay first:

```go
app.Use(ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"10.0.0.0/8"},
    AllowedIPsFunc: func(ip netip.Addr) bool {
        return isCustomerNetwork(ip) // look the address up in your own data
    },
}))
```

The function receives the client address as a `netip.Addr`, with an IPv4-mapped IPv6 address read as IPv4. Many requests call it at once, so it must be safe for concurrent use.

### Behind a Reverse Proxy

The middleware judges `c.IP()`, so it follows the app's proxy settings. Behind a proxy that appends the client to `X-Forwarded-For`, trust the proxy and set `EnableIPValidation`, so that `c.IP()` is the client's address rather than the whole chain:

```go
app := fiber.New(fiber.Config{
    TrustProxy:         true,
    TrustProxyConfig:   fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}},
    ProxyHeader:        fiber.HeaderXForwardedFor,
    EnableIPValidation: true,
})

app.Use(ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"203.0.113.0/24"},
}))
```

See [Client Address](#client-address) for the setups in which a client can still choose the address it is judged by.

### Judging the Connecting Peer

`UseRemoteIP` judges the address of the peer that opened the connection and ignores `ProxyHeader`. Behind a proxy that peer is the proxy, which suits a route that only your own load balancer or another service may call:

```go
app.Use("/internal", ipfilter.New(ipfilter.Config{
    UseRemoteIP: true,
    AllowedIPs:  []string{"10.20.0.0/16"},
}))
```

A peer on a Unix domain socket has no address, so only `AllowUnixSocket` admits its requests here, and a peer on any other transport but TCP or UDP is refused.

### Skipping Routes

Use `Next` to bypass the filter for some requests:

```go
app.Use(ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"10.0.0.0/8"},
    Next: func(c fiber.Ctx) bool {
        return c.Path() == "/healthz"
    },
}))
```

Use `Next` only to let through requests you know to be public, as above. To filter some routes and not others, mount the filter on their prefix (`app.Use("/admin", ...)`) or on the routes themselves, and do not pick them by path in `Next`. The router matches the normalized path and, by default, ignores letter case and a trailing slash, while [`c.Path()`](../api/ctx.md#path) keeps what the client sent. A `Next` that skips every path not starting with `/admin` therefore lets `/ADMIN/secret` through to the handler of `/admin/secret`.

### Custom Error Response

By default a refused request is answered with `fiber.ErrForbidden`, which the app's `ErrorHandler` writes, so an app that answers errors as JSON or problem details answers this one the same way. Set `ErrorHandler` to answer it yourself. It receives `ErrForbiddenIP` for an address that is denied or not allowed, and `ErrNoClientIP` for a request that names no single client address:

```go
app.Use(ipfilter.New(ipfilter.Config{
    AllowedIPs: []string{"10.0.0.0/8"},
    ErrorHandler: func(c fiber.Ctx, err error) error {
        if errors.Is(err, ipfilter.ErrNoClientIP) {
            return c.Status(fiber.StatusForbidden).SendString("Your address could not be determined")
        }
        return c.Status(fiber.StatusForbidden).SendString("Access from your address is not allowed")
    },
}))
```

:::caution With the cache middleware

Register IPFilter before the [Cache](./cache.md) middleware. A hit is answered without running the middleware registered after the cache, so if IPFilter is registered after it, a page stored for an admitted client is served to clients the filter refuses. A cache in front of the app can do the same, so send `Cache-Control: private` or `no-store` from the routes you filter.

:::

:::caution With middleware that changes the path

Register IPFilter after any middleware that changes the request path, such as [Rewrite](./rewrite.md) or a handler that calls `c.Path(...)`. Routing goes on with the handlers registered after the one that changed the path, so a filter mounted on `/admin` and registered before it does not run for a request rewritten from `/pub` to `/admin/secret`. A filter mounted on every path (`app.Use(ipfilter.New(...))`) or on the route itself runs either way.

:::

## Config

| Property        | Type                      | Description                                                                                                                              | Default                  |
|:----------------|:--------------------------|:-----------------------------------------------------------------------------------------------------------------------------------------|:-------------------------|
| Next            | `func(fiber.Ctx) bool`    | Defines a function to skip this middleware when returned true.                                                                           | `nil`                    |
| AllowedIPs      | `[]string`                | IP addresses and CIDR prefixes that are admitted. When not empty, an address that matches no entry and that `AllowedIPsFunc` does not admit is refused. | `nil`                    |
| DeniedIPs       | `[]string`                | IP addresses and CIDR prefixes that are refused, even when `AllowedIPs` or `AllowedIPsFunc` would admit them.                             | `nil`                    |
| AllowedIPsFunc  | `func(netip.Addr) bool`   | Decides for an address that no `AllowedIPs` or `DeniedIPs` entry matches: `true` admits the request.                                     | `nil`                    |
| ErrorHandler    | `fiber.ErrorHandler`      | Answers a refused request. Receives `ErrForbiddenIP` or `ErrNoClientIP`.                                                                 | returns `fiber.ErrForbidden` |
| UseRemoteIP     | `bool`                    | Judges the address of the peer that opened the connection instead of `c.IP()`.                                                          | `false`                  |
| AllowUnixSocket | `bool`                    | Admits a request that arrived over a Unix domain socket and names no client address.                                                    | `false`                  |

At least one of `AllowedIPs`, `DeniedIPs` and `AllowedIPsFunc` must be set: `New` panics otherwise.

## Default Config

```go
var ConfigDefault = Config{}
```

There is no useful default: set at least `AllowedIPs`, `DeniedIPs` or `AllowedIPsFunc`.

## Matching Order

1. An address that a `DeniedIPs` entry covers is refused.
2. An address that an `AllowedIPs` entry covers is admitted.
3. `AllowedIPsFunc`, when set, decides.
4. Any other address is refused when `AllowedIPs` is not empty, and admitted when only `DeniedIPs` is set.

## Entries

An entry is an IPv4 or IPv6 address (`192.0.2.7`, `2001:db8::1`) or a CIDR prefix (`10.0.0.0/8`, `2001:db8::/32`). An IPv4-mapped entry is read as the IPv4 address or prefix it carries: `::ffff:10.0.0.5` is `10.0.0.5` and `::ffff:10.0.0.0/104` is `10.0.0.0/8`. Entries are read once, by `New`, which panics on an entry that would match addresses other than the ones written:

- an entry that does not parse, such as `10.0.0.0/33`, `localhost` or one with spaces around it;
- a prefix with host bits set: `192.168.1.10/24` panics with a message naming `192.168.1.0/24` for the network and `192.168.1.10` for the one address;
- an address with an IPv6 zone, such as `fe80::1%eth0`;
- an IPv4-mapped prefix shorter than `/96`, which covers more than IPv4 addresses.

IPv4 and IPv6 addresses are matched separately: `0.0.0.0/0` covers every IPv4 address and `::/0` every IPv6 address, so a list meant for every client names both.

An address entry is looked up directly, but every request checks the prefixes one by one, so a list of many thousands of prefixes, such as a provider's or a country's ranges, adds a noticeable cost to each request.

## Client Address

By default the middleware judges `c.IP()`, which follows `TrustProxy`, `TrustProxyConfig`, `ProxyHeader` and `EnableIPValidation` (see [Reverse Proxy](../guide/reverse-proxy.md)). An IPv4-mapped IPv6 client address is judged as the IPv4 address it carries.

A request whose client address cannot be judged is refused with `ErrNoClientIP`, whatever the lists say. That covers:

- a `c.IP()` that is not one IP address, such as the whole `X-Forwarded-For` chain that `c.IP()` returns while `EnableIPValidation` is off;
- an empty `c.IP()`, from a trusted proxy that sent no `ProxyHeader` while `EnableIPValidation` is off. With it on, `c.IP()` is then the proxy's own address, which is judged as for a request the proxy makes itself;
- with `EnableIPValidation`, a `ProxyHeader` entry that is not an IP address, such as `unknown` or the `IP:port` some load balancers write, with nothing but trusted proxies to its right. `c.IP()` stops reading the chain at that entry and falls back to the last trusted proxy it passed, or to the peer, so the address it returns is a proxy's and not the client's. Such an entry left of the client's own address changes nothing: `unknown, 203.0.113.9` is judged as `203.0.113.9`;
- an IPv6 address with a zone;
- a request whose peer is on neither TCP nor UDP and that names no client address, since `c.IP()` reads such a peer as `0.0.0.0`: one over a Unix domain socket, an in-memory pipe or another custom listener. On a Unix socket, trust the socket with `TrustProxyConfig.UnixSocket` and set `ProxyHeader` to judge the client that a proxy on the socket names, or set `AllowUnixSocket` to admit such requests. A connection that reports no peer, as one the client has reset may when it was opened from a file descriptor, is refused the same way, with `UseRemoteIP` as well;
- a `c.IP()` that a custom context overrides to return `0.0.0.0` or `::`, such as an override that returns fasthttp's `RemoteIP`, which reports every peer that is not on TCP, a UDP one included, as `0.0.0.0`.

The first time a middleware refuses a request for one of these causes, it logs a warning that names the cause and, for some of them, what to change. Each cause is logged once, so a harmless first refusal, such as a health check from the proxy, does not hide another cause.

`AllowUnixSocket` admits a request on a Unix socket only when it names no client address: the peer on the socket has none, or a trusted proxy on the socket sent no `ProxyHeader` or, with `EnableIPValidation`, one whose elements are all empty. Any other `ProxyHeader` value that names no client the filter can judge is refused all the same, since the client may have written it: `0.0.0.0`, a zoned address, a value that is not one address while `EnableIPValidation` is off, such as a chain, and a value with no valid address in it while `EnableIPValidation` is on. With `EnableIPValidation`, `c.IP()` reads a chain from the right, past the trusted proxies, and the client it names is judged against the lists. With only `UnixSocket` trusted there is no proxy to skip, so the client is the rightmost entry, the one the proxy on the socket appended; list any proxy in front of that one in `Proxies`.

The middleware can only judge the address the app trusts. With `Private`, `Loopback` or `LinkLocal` trusted, a client in those ranges can supply its own entry. List your proxies in `TrustProxyConfig.Proxies` and have the proxy set or overwrite the header. A trusted proxy that adds no entry for the client it forwards cannot be told from one making a request of its own. With `EnableIPValidation`, `c.IP()` is then the proxy's own address when there is no `ProxyHeader`, and the leftmost entry when the header holds only trusted proxies' addresses. A client behind a proxy that passes the header on unchanged can write that entry itself. Make sure every proxy in front of the app adds the client's address.

In tests, [`app.Test`](../api/app.md#test) connects from `0.0.0.0` over TCP, which is judged like any address, so a route behind an allow list answers `403 Forbidden` there. To reach the route, have the app take the client from the `X-Forwarded-For` the in-memory peer sends (`fiber.Config{TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}}`) and send the client in that header. Do not add `0.0.0.0` to the list instead: behind a proxy that passes the header on unchanged, it admits a client that sends `X-Forwarded-For: 0.0.0.0`.

## OpenAPI

The [OpenAPI](./openapi.md) middleware recognizes this middleware among a route's handlers and documents a `403 Forbidden` response for the route.
