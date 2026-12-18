---
name: fiber-v2-migration
description: Migrate a Go application from Fiber v2 to Fiber v3. Use when upgrading github.com/gofiber/fiber/v2 code, changing handlers from *fiber.Ctx to fiber.Ctx, replacing BodyParser and the other parser methods with c.Bind(), moving app.Static, Mount or ListenTLS calls, updating Listen, Test or trusted proxy configuration, or fixing middleware config that changed in v3.
---

# Migrating from Fiber v2 to v3

The full change list is in `docs/whats_new.md` in this repository ([docs.gofiber.io/whats_new](https://docs.gofiber.io/whats_new)). Fiber v3 requires Go 1.26 or later.

## Automatic migration

Run the official Fiber migration CLI from your app directory before making manual edits:

```bash
go install github.com/gofiber/cli/fiber@latest
fiber migrate --to v3
```

Review the generated diff, use the sections below for anything the CLI did not migrate, then run your app's tests. `fiber migrate --help` lists options such as `--force` and `--skip_go_mod`.

## Module path and handler signature

- Import `github.com/gofiber/fiber/v3` instead of `github.com/gofiber/fiber/v2`. Middleware imports move the same way, for example `github.com/gofiber/fiber/v3/middleware/logger`.
- `fiber.Ctx` is an interface. Handlers take `c fiber.Ctx`, not `c *fiber.Ctx`.

```go
// v2
app.Get("/", func(c *fiber.Ctx) error {
    return c.SendString("Hello, World!")
})

// v3
app.Get("/", func(c fiber.Ctx) error {
    return c.SendString("Hello, World!")
})
```

## App, Listen and Test

| v2 | v3 |
| --- | --- |
| `app.Static("/prefix", "./public")` | `app.Get("/prefix*", static.New("./public"))` with `middleware/static` |
| `app.Mount("/api", apiApp)` | `app.Use("/api", apiApp)` |
| `app.ListenTLS(":3000", cert, key)` | `app.Listen(":3000", fiber.ListenConfig{CertFile: cert, CertKeyFile: key})` |
| `app.Add(fiber.MethodPost, "/api", h)` | `app.Add([]string{fiber.MethodPost}, "/api", h)` |
| `app.Test(req, timeout)` | `app.Test(req, fiber.TestConfig{Timeout: timeout, FailOnTimeout: true})`; `Timeout: 0` means no timeout |
| `Config.DisableStartupMessage`, `Prefork`, `EnablePrintRoutes`, `Network` | moved to `fiber.ListenConfig` (`EnablePrefork`, `ListenerNetwork`) |
| `app.OnShutdown(fn)` | `app.Hooks().OnPreShutdown(func() error {...})` and `app.Hooks().OnPostShutdown(func(err error) error {...})` |

```go
// v3 TLS
app.Listen(":443", fiber.ListenConfig{
    CertFile:    "./cert.pem",
    CertKeyFile: "./key.pem",
})
```

Passing a `fiber.TestConfig` replaces the defaults rather than merging them. Set `FailOnTimeout: true` explicitly to preserve v2's timeout error.

Route methods also accept `net/http` handlers directly in v3, so `app.Get("/", httpHandler)` works without the adaptor.

## Trusted proxies

`EnableTrustedProxyCheck` became `TrustProxy`, and `TrustedProxies` moved into `TrustProxyConfig`. To read the client IP from a proxy header, set `TrustProxy`, `ProxyHeader` and the trusted proxies together:

```go
app := fiber.New(fiber.Config{
    TrustProxy:         true,
    ProxyHeader:        fiber.HeaderXForwardedFor,
    EnableIPValidation: true,
    TrustProxyConfig: fiber.TrustProxyConfig{
        Proxies:  []string{"10.0.0.0/8"},
        Loopback: true,
    },
})

app.Get("/", func(c fiber.Ctx) error {
    return c.SendString(c.IP())
})
```

If the proxy is not trusted, proxy headers are ignored and `c.IP()` returns the peer address. For a chain header such as `X-Forwarded-For`, `EnableIPValidation` makes `c.IP()` resolve one client IP instead of returning the whole chain.

## Context

| v2 | v3 |
| --- | --- |
| `c.BodyParser(&v)` | `c.Bind().Body(&v)` |
| `c.QueryParser(&v)` | `c.Bind().Query(&v)` |
| `c.ParamsParser(&v)` | `c.Bind().URI(&v)`, and the struct tag `params` becomes `uri` |
| `c.CookieParser(&v)` | `c.Bind().Cookie(&v)` |
| `c.ReqHeaderParser(&v)` | `c.Bind().Header(&v)` |
| `c.AllParams()` | `c.Bind().URI(&v)` |
| `c.ParamsInt(key)` | `fiber.Params[int](c, key)` |
| `c.QueryInt`, `c.QueryBool`, `c.QueryFloat` | `fiber.Query[int]`, `fiber.Query[bool]`, `fiber.Query[float64]` |
| `c.Redirect(url)` | `c.Redirect().To(url)` |
| `c.RedirectToRoute(name)` | `c.Redirect().Route(name)` |
| `c.RedirectBack(fallback)` | `c.Redirect().Back(fallback)` |
| `c.Bind(v)` for views | `c.ViewBind(v)` (`c.Bind()` now returns the request binder) |
| `c.UserContext()`, `c.SetUserContext(ctx)` | `c` itself is a `context.Context`; `c.Context()` and `c.SetContext(ctx)` for a context that outlives the handler |

```go
// v3 binding (import "errors" alongside Fiber)
app.Post("/user", func(c fiber.Ctx) error {
    var user User
    if err := c.Bind().Body(&user); err != nil {
        var status *fiber.Error
        if errors.As(err, &status) {
            return err
        }
        return fiber.ErrBadRequest
    }
    return c.JSON(user)
})
```

Other behavior changes:

- The default redirect status changed from 302 Found to 303 See Other.
- `c.SendFile` takes the file name literally and no longer percent-decodes it. With the default `UnescapePath: false`, decode a route parameter before passing it to `SendFile` and keep the result inside the directory.
- A multipart body is no longer parsed before handlers run; `FormFile`, `MultipartForm` and `Bind().Form()` parse it on demand within `BodyLimit`.

## Middleware

- Middleware data is no longer stored in `c.Locals` under string keys, and the `ContextKey` option was removed. Use `requestid.FromContext(c)`, `csrf.TokenFromContext(c)`, `session.FromContext(c)`, `basicauth.UsernameFromContext(c)` or `keyauth.TokenFromContext(c)`.
- `cors`: `AllowOrigins`, `AllowMethods`, `AllowHeaders` and `ExposeHeaders` take `[]string`.
- `keyauth`: `KeyLookup` became `Extractor` (for example `extractors.FromAuthHeader("Bearer")`), and `AuthScheme` was removed.
- `basicauth`: `Authorizer` takes `fiber.Ctx` as a third argument, and configured passwords must be pre-hashed.
- `cache`: `Store` and `Key` were removed; use `Storage` and `KeyGenerator`. The default expiration is 5 minutes and `MaxBytes` defaults to 1 MiB for the entire cache, including bodies, keys, and stored headers. `DisableMaxBytes` removes that limit.
- `redirect` middleware: prefer `RuleList []Rule` over the deprecated `Rules map[string]string`, because a list keeps rule order.
