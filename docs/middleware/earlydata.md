---
id: earlydata
---

# EarlyData

The Early Data middleware decides which requests [Fiber](https://github.com/gofiber/fiber) takes that came in TLS 1.3 early data ("0-RTT"). When the client and server share a PSK, TLS 1.3 lets the client send data with the first flight and skip the initial round trip.

Fiber's own server accepts no early data, over HTTP/1.1 or [HTTP/2](../api/fiber.md#http2). A reverse proxy in front may, and says so in the `Early-Data` header. An HTTP/3 server in front of [`adaptor.FiberApp`](./adaptor.md) may, too: the middleware knows such a request by its TLS state, without the header and whatever `TrustProxy` is set to.

Enable Fiber's `TrustProxy` option before using this middleware to avoid spoofed client headers.
When `TrustProxy` is disabled (the default) or the remote address is not trusted by your proxy configuration, requests carrying the `Early-Data` header are rejected with the configured `Error` (`425 Too Early` by default) to prevent 0-RTT spoofing from direct clients.

Enabling early data in a reverse proxy (for example, `ssl_early_data on;` in nginx) makes requests replayable. Review these resources before proceeding:

- [datatracker](https://datatracker.ietf.org/doc/html/rfc8446#section-8)
- [trailofbits](https://blog.trailofbits.com/2019/03/25/what-application-developers-need-to-know-about-tls-early-data-0rtt)

By default, the middleware permits early data only for safe methods (`GET`, `HEAD`, `OPTIONS`, `TRACE`, `QUERY`) and rejects other requests before your handler runs. Override this behavior with the `AllowEarlyData` option.

## Signatures

```go
func New(config ...Config) fiber.Handler
func IsEarly(c fiber.Ctx) bool
```

`IsEarly` returns `true` when a request used early data and the middleware allowed it to proceed.

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/earlydata"
)
```

Once your Fiber app is initialized, use the middleware like this:

```go
// Initialize default config
app.Use(earlydata.New())

// Or extend your config for customization
app.Use(earlydata.New(earlydata.Config{
    Error: fiber.ErrTooEarly,
    // ...
}))
```

## Config

| Property       | Type                    | Description | Default                                                |
|:---------------|:------------------------|:-----------|:-------------------------------------------------------|
| Next           | `func(fiber.Ctx) bool` | Skip this middleware when the function returns true. | `nil` |
| IsEarlyData    | `func(fiber.Ctx) bool` | Reports whether the request used early data. | Function returning true when the "Early-Data" request header is present (per RFC 8470 §5.1) |
| AllowEarlyData | `func(fiber.Ctx) bool` | Decides if an early-data request should be allowed. | Function rejecting on unsafe and allowing safe methods |
| Error          | `error`                 | Returned when an early-data request is rejected. | `fiber.ErrTooEarly` |

## Default Config

By default, `ConfigDefault.IsEarlyData` treats any `Early-Data` request header (case-insensitively, including invalid values or repeated lines) as early data per RFC 8470 §5.1. Fiber drops request trailers before the handlers run, so an `Early-Data` trailer is never seen.

An equivalent custom implementation using only public APIs:

```go
var ConfigDefault = Config{
    IsEarlyData: func(c fiber.Ctx) bool {
        h := &c.Request().Header
        for k := range h.All() {
            if bytes.EqualFold(k, []byte(earlydata.DefaultHeaderName)) {
                return true
            }
        }
        return false
    },
    AllowEarlyData: func(c fiber.Ctx) bool {
        return c.IsSafe()
    },
    Error: fiber.ErrTooEarly,
}
```

## Constants

```go
const (
    DefaultHeaderName = "Early-Data"
    // Deprecated: Per RFC 8470 §5.1, any presence of Early-Data indicates early data.
    DefaultHeaderTrueValue = "1"
)
```
