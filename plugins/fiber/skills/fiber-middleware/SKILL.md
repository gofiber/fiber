---
name: fiber-middleware
description: Add and write middleware for Fiber v3. Use when registering middleware with app.Use, applying it to a path prefix, group or single route, writing custom middleware with c.Next, skipping middleware for some requests, or using the built-in middleware packages such as logger, recover, cors, helmet, compress, limiter, requestid, static, session, basicauth, keyauth, csrf, cache, timeout or proxy.
---

# Fiber middleware

Built-in middleware lives under `github.com/gofiber/fiber/v3/middleware/<name>`, for example `github.com/gofiber/fiber/v3/middleware/logger`. Each package documents its options in `docs/middleware/<name>.md` in this repository and on [docs.gofiber.io](https://docs.gofiber.io/).

## How middleware runs

- Middleware is a handler, usually `func(c fiber.Ctx) error`. It calls `return c.Next()` to run the rest of the chain and returns the error `c.Next()` gives back. If it returns without calling `c.Next()`, the remaining handlers are skipped.
- Handlers run in registration order. Register global middleware before the routes it should cover.
- `app.Use(mw)` runs for every request. `app.Use("/api", mw)` runs for `/api` and paths below `/api/`. `app.Use([]string{"/api", "/admin"}, mw)` takes several prefixes.
- Middleware can also be attached to a group (`app.Group("/admin", auth)`) or listed before the final handler of a route (`app.Get("/me", auth, me)`).
- A sub-app is mounted on its own: passing handlers and a sub-app in one `Use` call panics. Register the middleware with a separate `Use` first.

## Custom middleware

```go
app.Use(func(c fiber.Ctx) error {
    start := time.Now()

    // Runs before the route handler.
    err := c.Next()

    // Runs after the route handler.
    log.Printf("%s %s took %s", c.Method(), c.Path(), time.Since(start))
    return err
})

// Stop the chain with a response instead of calling c.Next().
auth := func(c fiber.Ctx) error {
    if c.Get(fiber.HeaderAuthorization) == "" {
        return fiber.ErrUnauthorized
    }
    return c.Next()
}

app.Get("/me", auth, me)
```

Pass data to later handlers with `c.Locals(key, value)` (or `c.SetLocal(key, value)`, which avoids one allocation) and read it with a type assertion. A non-exported key type avoids collisions.

## Built-in middleware

Most packages expose `func New(config ...Config) fiber.Handler`, so `pkg.New()` uses the defaults and `pkg.New(pkg.Config{...})` customizes them.

```go
package main

import (
    "log"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/cors"
    "github.com/gofiber/fiber/v3/middleware/helmet"
    "github.com/gofiber/fiber/v3/middleware/logger"
    "github.com/gofiber/fiber/v3/middleware/recover"
    "github.com/gofiber/fiber/v3/middleware/requestid"
)

func main() {
    app := fiber.New()

    app.Use(recover.New())
    app.Use(requestid.New())
    app.Use(logger.New(logger.Config{
        Format: "${requestid} ${status} - ${method} ${path}\n",
    }))
    app.Use(helmet.New())
    app.Use(cors.New(cors.Config{
        AllowOrigins: []string{"https://example.com"},
    }))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString(requestid.FromContext(c))
    })

    log.Fatal(app.Listen(":3000"))
}
```

Notes on common packages:

- `recover`: Fiber does not recover panics by default. Register `recover.New()` first so it wraps every later handler. `recover.Config{PanicHandler: ...}` chooses the error passed to the error handler.
- `logger`: only routes registered after it are logged. `requestid.New()` registers the `${requestid}` tag.
- `cors`: in v3 `AllowOrigins`, `AllowMethods`, `AllowHeaders` and `ExposeHeaders` are `[]string`, not comma separated strings.
- `limiter`: defaults to 5 requests per minute per `c.IP()`. `limiter.Config{Max: 20, Expiration: time.Minute}` changes that. Behind a proxy, use the validated [proxy configuration](#proxy-and-client-ips) below before using `c.IP()` as a limiter key.
- `static`: `static.New(root string, cfg ...static.Config)`, mounted as `app.Get("/*", static.New("./public"))`. It replaced `app.Static` from v2.
- `session`: `session.New()` or `session.NewWithStore()`; the session is read with `session.FromContext(c)`. Set `CookieHTTPOnly: true` and `CookieSecure: true` for production.
- `basicauth`: passwords in `Users` must be pre-hashed, for example with a `{SHA256}` prefix. `Authorizer` receives `fiber.Ctx` as its third argument.
- `keyauth`: requires a `Validator` and reads `Authorization: Bearer <key>` by default. v3 replaced `KeyLookup` with `Extractor` from `github.com/gofiber/fiber/v3/extractors`.
- `adaptor`: converts between Fiber and `net/http` handlers and middleware when registering the `net/http` handler directly is not enough.

## Reading middleware data

In v3 the built-in middleware store their data under unexported keys, and the `ContextKey` option was removed. Use the package helpers instead of `c.Locals` with a string key:

| Middleware | Helper |
| --- | --- |
| requestid | `requestid.FromContext(c)` |
| csrf | `csrf.TokenFromContext(c)`, `csrf.HandlerFromContext(c)` |
| session | `session.FromContext(c)` |
| basicauth | `basicauth.UsernameFromContext(c)` |
| keyauth | `keyauth.TokenFromContext(c)` |

Values your own code stores in `c.Locals` with string keys are unaffected.

## Skipping middleware

Most middleware has a `Next` option, `func(c fiber.Ctx) bool`, that skips it when it returns true:

```go
app.Use(logger.New(logger.Config{
    Next: func(c fiber.Ctx) bool {
        return c.Path() == "/healthz"
    },
}))
```

The `skip` package wraps any handler: `skip.New(handler, exclude)` skips `handler` when `exclude` returns true.

## Proxy and client IPs

Set `TrustProxy: true`, configure `ProxyHeader`, and list only your actual trusted proxy addresses in `TrustProxyConfig`. For `X-Forwarded-For`, also set `EnableIPValidation: true` so `c.IP()` resolves one client address instead of returning the raw header. If the immediate peer is not trusted, Fiber ignores the proxy header and returns the peer address.
