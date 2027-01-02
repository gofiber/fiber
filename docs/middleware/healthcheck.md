---
id: healthcheck
---

# Health Check

Middleware that adds liveness, readiness, and startup probes to [Fiber](https://github.com/gofiber/fiber) apps. It provides a generic handler you can mount on any route, with constants for the conventional `/livez`, `/readyz`, and `/startupz` endpoints.

## Overview

Register the middleware on any endpoint you want to expose a probe on. The package exports constants for the conventional liveness, readiness, and startup endpoints:

```go
app.Get(healthcheck.LivenessEndpoint, healthcheck.New())
app.Get(healthcheck.ReadinessEndpoint, healthcheck.New())
app.Get(healthcheck.StartupEndpoint, healthcheck.New())
```

By default the probe returns `true`, so each endpoint responds with `200 OK`; returning `false` yields `503 Service Unavailable`. Both carry `Cache-Control: no-store`, unless the app has set that header, so that no cache repeats a `200` once the probe fails.

The default response format is plain text, but you can configure the middleware to return responses in JSON, XML, MessagePack, or CBOR formats.

- Liveness: checks if the server is running.
- Readiness: checks if the application is ready to handle requests.
- Startup: checks if the application has completed its startup sequence.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/healthcheck"
)
```

After your app is initialized, register the middleware on the endpoints you want to expose:

```go
// Use the default probe on the conventional endpoints
app.Get(healthcheck.LivenessEndpoint, healthcheck.New())
app.Get(healthcheck.ReadinessEndpoint, healthcheck.New(healthcheck.Config{
    Probe: func(c fiber.Ctx) bool {
        return !c.App().IsShuttingDown() && serviceA.Ready() && serviceB.Ready()
    },
}))
app.Get(healthcheck.StartupEndpoint, healthcheck.New())

// Register a custom endpoint
app.Get("/healthz", healthcheck.New())
```

This readiness probe fails as soon as the app begins to shut down, which tells a load balancer to stop sending requests. Set `ShutdownDelay` to give it time to notice; see [Shutdown behind a load balancer](../api/fiber.md#shutdown-behind-a-load-balancer). Leave `IsShuttingDown` out of the liveness probe. If that one fails, an orchestrator may kill the app before its requests have finished.

Give a probe that can block, such as a database ping, a deadline of its own. A check that its client gave up on goes on running, and over [HTTP/2](../api/fiber.md#http2) it counts for the [requests of that connection](../api/fiber.md#maxconcurrentstreams) until it returns.

Behind [`adaptor.FiberApp`](./adaptor.md), neither `IsShuttingDown` nor `ShutdownDelay` applies. Have the probe read a flag of your own, set it, wait until the load balancer has noticed, and then call `Shutdown` on the `http.Server`. That waits for open [event streams](./sse.md#stream), which only `app.Shutdown()` ends, so have the server call it with `RegisterOnShutdown`.

The middleware responds to GET and HEAD, where HEAD returns the same status code without a body. On a route registered with `app.Get`, other methods are answered `405 Method Not Allowed`. With `app.All` they go on to the next handler, and get a `404` if there is none.

### Response Formats

You can configure the response format using the `ResponseFormat` field in the config:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/healthcheck"
)

// JSON format
app.Get(healthcheck.LivenessEndpoint, healthcheck.New(healthcheck.Config{
    ResponseFormat: healthcheck.FormatJSON,
}))
// Response: {"status":"OK"}

// XML format
app.Get(healthcheck.ReadinessEndpoint, healthcheck.New(healthcheck.Config{
    ResponseFormat: healthcheck.FormatXML,
}))
// Response: <healthResponse><status>OK</status></healthResponse>
```

When the probe returns `false`, the status code is `503` and the body says `Service Unavailable` instead of `OK` in the chosen format, for example `{"status":"Service Unavailable"}` for JSON or the plain text `Service Unavailable`.

MessagePack and CBOR formats require configuring the appropriate encoders in your Fiber app:

```go
import (
    "github.com/fxamacker/cbor/v2"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/healthcheck"
    "github.com/shamaton/msgpack/v3"
)

app := fiber.New(fiber.Config{
    MsgPackEncoder: msgpack.Marshal,
    CBOREncoder:    cbor.Marshal,
})

app.Get(healthcheck.LivenessEndpoint, healthcheck.New(healthcheck.Config{
    ResponseFormat: healthcheck.FormatMsgPack,
}))
```

## Config

```go
type Config struct {
    // Next defines a function to skip this middleware when it returns true. If this function returns true
    // and no other handlers are defined for the route, Fiber will return a status 404 Not Found, since
    // no other handlers were defined to return a different status.
    //
    // Optional. Default: nil
    Next func(fiber.Ctx) bool

    // Probe is executed to determine the current health state. It can be used for
    // liveness, readiness or startup checks. Returning true indicates the application
    // is healthy.
    //
    // Optional. Default: func(c fiber.Ctx) bool { return true }
    Probe func(fiber.Ctx) bool

    // ResponseFormat specifies the format of the healthcheck response.
    // Supported formats: Text (default), JSON, XML, MsgPack, CBOR.
    //
    // Optional. Default: FormatText
    ResponseFormat ResponseFormat
}
```

### Response Format Constants

```go
type ResponseFormat int

const (
    FormatText    ResponseFormat = iota // Plain text response (default)
    FormatJSON                          // JSON response
    FormatXML                           // XML response
    FormatMsgPack                       // MessagePack response
    FormatCBOR                          // CBOR response
)
```

## Default Config

The default configuration used by this middleware is defined as follows:

```go
func defaultProbe(_ fiber.Ctx) bool { return true }

var ConfigDefault = Config{
    Next:  nil,
    Probe: defaultProbe,
}
```
