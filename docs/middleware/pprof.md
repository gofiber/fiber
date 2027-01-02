---
id: pprof
---

# Pprof

Pprof middleware exposes runtime profiling data for analysis with the Go `pprof` tool. Once you add it with `app.Use`, it serves the profiles under `/debug/pprof/`.

The middleware claims a request only when the path is the prefix plus `/debug/pprof` itself or continues it at a segment boundary, so an application route such as `/debug/pprof-old` still reaches its own handler. Within its paths, `303 See Other` redirects settle the spelling: `/debug/pprof` goes to `/debug/pprof/`, a trailing slash after a profile name (`/debug/pprof/heap/`) is dropped, and a name that is not a profile (`/debug/pprof/nope`) goes to the index. A profile the application registers with `runtime/pprof.NewProfile` is served under its name, as the index links it.

Only `GET` and `HEAD` are answered, and `POST` for `/debug/pprof/symbol`, which `go tool pprof` uses. Any other method gets `405 Method Not Allowed`. Every answer carries `Cache-Control: no-store`, so a cache in front does not replay a profile.

A profile is held in memory until it has ended, and then sent. A shutdown of the app's server ends a running CPU profile or trace, and the client gets what was collected until then. A delta, such as `heap?seconds=30`, is answered with `500 Internal Server Error`. Over [HTTP/2](../api/fiber.md#http2), all of these also end when the client leaves.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/pprof"
)
```

Once your Fiber app is initialized, use the middleware as shown:

```go
// Initialize default config
app.Use(pprof.New())

// Or customize the config

// For multi-ingress systems, add a URL prefix:
app.Use(pprof.New(pprof.Config{Prefix: "/endpoint-prefix"}))

// The resulting URL is "/endpoint-prefix/debug/pprof/"
```

:::caution
The middleware serves the profiles to anyone who can reach the app. They show the process's command line, every goroutine's stack and its memory profiles, and a request such as `/debug/pprof/profile?seconds=3600` keeps the process's one CPU profiler busy for an hour. Put authentication in front of them, registered before the middleware on the same path (behind your `Prefix`, if you set one), or serve them only on an internal listener:

```go
app.Use("/debug/pprof", basicauth.New(basicauth.Config{Users: admins}))
app.Use(pprof.New())
```

:::

## Config

| Property | Type                    | Description                                                                                                                                                                          | Default |
|:---------|:------------------------|:-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|:-------:|
| Next     | `func(fiber.Ctx) bool` | Next defines a function to skip this middleware when it returns true.                                                                                                                  | `nil`   |
| Prefix   | `string`                | Prefix adds a segment before `/debug/pprof`; it must start with a slash and omit the trailing slash. Example: `/federated-fiber` | `""`   |

## Default Config

```go
var ConfigDefault = Config{
    Next:   nil,
    Prefix: "",
}
```
