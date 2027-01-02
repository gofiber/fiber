---
id: keyauth
---

# KeyAuth

The KeyAuth middleware implements API key authentication.

## Signatures

```go
func New(config ...Config) fiber.Handler
func TokenFromContext(ctx any) string
```

`TokenFromContext` accepts a `fiber.CustomCtx`, `fiber.Ctx`, a `*fasthttp.RequestCtx`, or a `context.Context`. The token points into the request's buffer unless [`Immutable`](../api/fiber.md#immutable) is set: copy it with `strings.Clone` before a goroutine keeps it.

## Examples

### Basic example

This example registers KeyAuth with an API key stored in a cookie.

```go
package main

import (
    "crypto/sha256"
    "crypto/subtle"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"
    "github.com/gofiber/fiber/v3/middleware/keyauth"
)

var (
    apiKey = "correct horse battery staple"
)

func validateAPIKey(c fiber.Ctx, key string) (bool, error) {
    hashedAPIKey := sha256.Sum256([]byte(apiKey))
    hashedKey := sha256.Sum256([]byte(key))

    if subtle.ConstantTimeCompare(hashedAPIKey[:], hashedKey[:]) == 1 {
        return true, nil
    }
    return false, keyauth.ErrMissingOrMalformedAPIKey
}

func main() {
    app := fiber.New()

    // Register middleware before the routes that need it
    app.Use(keyauth.New(keyauth.Config{
        Extractor:  extractors.FromCookie("access_token"),
        Validator:  validateAPIKey,
    }))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Successfully authenticated!")
    })

    app.Listen(":3000")
}
```

**Test:**

```bash
# No API key specified -> 401 missing or invalid API Key
curl http://localhost:3000
#> missing or invalid API Key

# Correct API key -> 200 OK
curl --cookie "access_token=correct horse battery staple" http://localhost:3000
#> Successfully authenticated!

# Incorrect API key -> 401 missing or invalid API Key
curl --cookie "access_token=Clearly A Wrong Key" http://localhost:3000
#> missing or invalid API Key
```

For a more detailed example, see the [`envoy-extauthz`](https://github.com/gofiber/recipes/tree/master/envoy-extauthz) recipe in the `gofiber/recipes` repository.

:::caution With the cache middleware

Register KeyAuth before the [Cache](./cache.md) middleware. A hit is answered without running the middleware registered after the cache, so if KeyAuth is registered after it, a page stored for a client with a valid key is served to clients without one. With the default `extractors.FromAuthHeader`, the cache does not store such a page unless the response permits it, since the request carries `Authorization`.

Registering KeyAuth first is not enough when a page depends on which key was sent. The cache's default key holds no cookie, and no header that carries a credential except `Authorization`, so with `extractors.FromCookie`, as above, or `extractors.FromHeader`, such a page is served to every client with a valid key. Name the cookie in the cache's `KeyCookies` (`cache.Config{KeyCookies: []string{"access_token"}}`) or the header in its `KeyCredentialHeaders`, both of which add to the default key only, or send `Cache-Control: private` from those routes. `KeyCookies` and `KeyCredentialHeaders` configure only Fiber's cache middleware, which adds no `Cache-Control` to the response that fills an entry and marks the hits on that entry `private` only while `DisableCacheControl` is `false`. So with a cache in front of the app, send `private` or `no-store` from those routes. See [Default cache key behavior](./cache.md#default-cache-key-behavior) and [Per-user entries and a cache in front of the app](./cache.md#per-user-entries-and-a-cache-in-front-of-the-app).

:::

### Authenticate only certain endpoints

Use a route group to run KeyAuth only on selected routes. The router applies the middleware and handlers to the same normalized paths. The middleware covers the whole `/api` prefix, not only the routes registered through `api`: a route registered after the group as `app.Get("/api/health", ...)` needs a key too.

```go
package main

import (
    "crypto/sha256"
    "crypto/subtle"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"
    "github.com/gofiber/fiber/v3/middleware/keyauth"
)

var apiKey = "correct horse battery staple"

func validateAPIKey(c fiber.Ctx, key string) (bool, error) {
    hashedAPIKey := sha256.Sum256([]byte(apiKey))
    hashedKey := sha256.Sum256([]byte(key))

    if subtle.ConstantTimeCompare(hashedAPIKey[:], hashedKey[:]) == 1 {
        return true, nil
    }
    return false, keyauth.ErrMissingOrMalformedAPIKey
}

func main() {
    app := fiber.New()

    api := app.Group("/api", keyauth.New(keyauth.Config{
        Extractor: extractors.FromCookie("access_token"),
        Validator: validateAPIKey,
    }))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Welcome")
    })
    api.Get("/authenticated", func(c fiber.Ctx) error {
        return c.SendString("Successfully authenticated!")
    })
    api.Get("/auth2", func(c fiber.Ctx) error {
        return c.SendString("Successfully authenticated 2!")
    })

    app.Listen(":3000")
}
```

**Test:**

```bash
# / doesn't require authentication
curl http://localhost:3000
#> Welcome

# /api/authenticated without a key -> 401 missing or invalid API Key
curl http://localhost:3000/api/authenticated
#> missing or invalid API Key

# /api/authenticated requires authentication
curl --cookie "access_token=correct horse battery staple" http://localhost:3000/api/authenticated
#> Successfully authenticated!

# /api/auth2 requires authentication too
curl --cookie "access_token=correct horse battery staple" http://localhost:3000/api/auth2
#> Successfully authenticated 2!
```

:::caution
Don't use `Next` to pick the routes that need a key by matching their path. [`c.OriginalURL()`](../api/ctx.md#originalurl) is the request target as the client sent it, query included, while the router matches the normalized path and, by default, ignores letter case and a trailing slash. If this example registered KeyAuth with `app.Use` and a `Next` that runs it only when `c.OriginalURL()` is `/api/authenticated`, requests for `/api/authenticated?x`, `/api/authenticated/`, `/api/x/../authenticated` and `/api/%61uthenticated` would skip KeyAuth and still reach the `/api/authenticated` handler. [`c.Path()`](../api/ctx.md#path) is not enough either: under the default config it keeps the letter case and the trailing slash the client sent, so a filter on it lets `/API/authenticated` and `/api/authenticated/` through. If you do use `Next` with KeyAuth, return `true` only for requests you know to be public, so that a spelling the filter does not recognize is authenticated rather than skipped. Match the method as well as the exact path, as in `c.Method() == fiber.MethodGet && c.Path() == "/"`, since a path can be public for `GET` and protected for `POST`.
:::

### Apply middleware in the handler

You can apply the middleware to specific routes or groups instead of globally. This example uses the default extractor (`FromAuthHeader`).

- `FromAuthHeader` expects a compliant [RFC 7235 `token68`](https://datatracker.ietf.org/doc/html/rfc7235#section-2.1) key value.

```go
package main

import (
    "crypto/sha256"
    "crypto/subtle"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/keyauth"
)

const (
  apiKey = "my-super-secret-key"
)

func main() {
    app := fiber.New()

    authMiddleware := keyauth.New(keyauth.Config{
        Validator:  func(c fiber.Ctx, key string) (bool, error) {
            hashedAPIKey := sha256.Sum256([]byte(apiKey))
            hashedKey := sha256.Sum256([]byte(key))

            if subtle.ConstantTimeCompare(hashedAPIKey[:], hashedKey[:]) == 1 {
                return true, nil
            }
            return false, keyauth.ErrMissingOrMalformedAPIKey
        },
    })

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Welcome")
    })

    app.Get("/allowed",  authMiddleware, func(c fiber.Ctx) error {
        return c.SendString("Successfully authenticated!")
    })

    app.Listen(":3000")
}
```

**Test:**

```bash
# / doesn't require authentication
curl http://localhost:3000
#> Welcome

# /allowed requires authentication
curl --header "Authorization: Bearer my-super-secret-key"  http://localhost:3000/allowed
#> Successfully authenticated!
```

## Key Extractors

KeyAuth uses an `Extractor` from the shared [extractors](../guide/extractors) package to retrieve the API key from the request. You can specify one or more extractors in the configuration. For a full list of extractors, chaining, and advanced usage, see the [Extractors Guide](../guide/extractors).

### Typical Usage

Specify the extractor in the config. For example, to extract from a cookie:

```go
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromCookie("access_token"),
    Validator: validateAPIKey,
}))
```

To use the default (Authorization header with Bearer scheme):

```go
app.Use(keyauth.New(keyauth.Config{
    Validator: validateAPIKey, // Extractor defaults to FromAuthHeader("Bearer")
}))
```

To try multiple sources (the `Authorization` header, then a custom header), chain the extractors. Keep the query string out of the chain: a key in the URL ends up in server and proxy logs, browser history and `Referer` headers, see the [Extractors Guide](../guide/extractors.md#leaky-urls).

```go
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.Chain(
        extractors.FromAuthHeader("Bearer"),
        extractors.FromHeader("X-API-Key"),
    ),
    Validator: validateAPIKey,
}))
```

For custom logic, use `extractors.FromCustom`:

```go
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromCustom("X-My-API-Key", func(c fiber.Ctx) (string, error) {
        key := c.Get("X-My-API-Key")
        if key == "" {
            return "", extractors.ErrNotFound
        }
        return key, nil
    }),
    Validator: validateAPIKey,
}))
```

Refer to the [Extractors Guide](../guide/extractors) for details, security notes, and advanced configuration.

## Config

| Property        | Type                                     | Description                                                                                            | Default                       |
|:----------------|:-----------------------------------------|:-------------------------------------------------------------------------------------------------------|:------------------------------|
| Next            | `func(fiber.Ctx) bool`                   | Next defines a function to skip this middleware when it returns true.                                    | `nil`                         |
| SuccessHandler  | `fiber.Handler`                          | SuccessHandler defines a function which is executed for a valid key.                                   | `c.Next()`                         |
| ErrorHandler    | `fiber.ErrorHandler`                     | ErrorHandler defines a function which is executed for an invalid key. It receives the extraction or validation error, which is `nil` when the `Validator` returned `false` without an error. By default a 401 response with the body `missing or invalid API Key` (`keyauth.ErrMissingOrMalformedAPIKey`) and a `WWW-Authenticate` challenge is sent. The challenge is also added when a custom handler returns a `*fiber.Error` instead of writing the response itself: as `WWW-Authenticate` for status 401, and as `Proxy-Authenticate` for status 407. A Bearer challenge is added as well for the status that goes with `Error`, see [Error codes and statuses](#error-codes-and-statuses). A challenge that the handler has set, or another handler it went on to with `c.Next()`, stays. The configured ones are added to it, unless each of their schemes is there already. | Default error handler  |
| Validator       | `func(fiber.Ctx, string) (bool, error)`  | **Required.** Validator is a function to validate the key.                                                           | `nil` (panic) |
| Extractor       | `extractors.Extractor`                 | Extractor defines how to retrieve the key from the request. Use helper functions from the shared extractors package, e.g. `extractors.FromAuthHeader("Bearer")` or `extractors.FromCookie("access_token")`. | `extractors.FromAuthHeader("Bearer")` |
| Realm           | `string`                                 | Realm specifies the protected area name used in the `WWW-Authenticate` header. | `"Restricted"` |
| Challenge       | `string`                                 | Value of the `WWW-Authenticate` header when no `Authorization` scheme is present. | `ApiKey realm="Restricted"` |
| Error           | `string`                                 | Error code appended as the `error` parameter in Bearer challenges when the request presented credentials that were malformed or failed validation. It is omitted, together with `ErrorDescription`, `ErrorURI` and `Scope`, when the request carried no credentials, `Bearer` with no token after it or an Authorization scheme other than Bearer, as RFC 6750 asks, unless the extractor failed with an error other than `extractors.ErrNotFound`, see [Error codes and statuses](#error-codes-and-statuses). Must be `invalid_request`, `invalid_token`, or `insufficient_scope`, available as the constants `keyauth.ErrorInvalidRequest`, `keyauth.ErrorInvalidToken`, and `keyauth.ErrorInsufficientScope`. Any other value panics. | `""`, which sends `invalid_token` |
| ErrorDescription| `string`                                 | Human-readable text for the `error_description` parameter in Bearer challenges. Requires `Error`. | `""` |
| ErrorURI        | `string`                                 | URI identifying a human-readable web page with information about the `error` in Bearer challenges. Requires `Error` and must be an absolute URI. | `""` |
| Scope           | `string`                                 | Space-delimited list of scopes for the `scope` parameter in Bearer challenges. Each token must conform to the RFC 6750 `scope-token` syntax. Only valid with `Error` set to `insufficient_scope`, which in turn requires `Scope`. | `""` |

When the extractor reads the `Authorization` header with `extractors.FromAuthHeader` and a non-empty scheme, alone or inside a `Chain`, the challenge is generated as `<scheme> realm="<Realm>"` for each scheme, for example `Bearer realm="Restricted"`, and `Challenge` is not used. `FromAuthHeader("")` names no scheme, so `Challenge` applies, which is `ApiKey realm="<Realm>"` unless you set it.

Generated challenge parameter values are escaped as RFC 9110 HTTP quoted
strings. In `ErrorDescription` and `ErrorURI`, the characters
[RFC 6750 section 3](https://www.rfc-editor.org/rfc/rfc6750#section-3) does not
allow, such as `"`, `\` and non-ASCII ones, are percent-encoded instead. A custom
`Challenge` value is emitted verbatim.

### Error codes and statuses

A request that presented a Bearer token and was refused is told why, as
[RFC 6750 section 3](https://www.rfc-editor.org/rfc/rfc6750#section-3) asks: the
challenge carries `error="invalid_token"` unless `Error` names another code. A
request without credentials, with `Bearer` and no token after it, or with
credentials in another scheme, gets the challenge without an error. The built-in
extractors fail with `extractors.ErrNotFound` in these three cases; when a
custom `Extract` function fails with another error in them, the challenge
carries the error. Inside an `extractors.Chain` it does so only when no child
after it fails: a chain that finds no value fails with the last error it met
([Chain Behavior](../guide/extractors.md#chain-behavior)), so a built-in
extractor after the custom one replaces its error with `ErrNotFound`, and the
challenge carries none. Put a custom extractor last in the chain, and have it
return `extractors.ErrNotFound` when the request carries nothing it reads, so
that a request without credentials is not told its token is invalid. An empty key
returned without an error counts as `ErrNotFound`: the `Validator` is not called.

```http
HTTP/1.1 401 Unauthorized
WWW-Authenticate: Bearer realm="Restricted", error="invalid_token"
```

`Error` is one code for every refused token, and the default `ErrorHandler`
answers `401` with each of them. RFC 6750 pairs `insufficient_scope` with `403`
and `invalid_request` with `400`
([section 3.1](https://www.rfc-editor.org/rfc/rfc6750#section-3.1)): answer that
status from your own `ErrorHandler`, and the response keeps the Bearer challenge
that a `401` carries.

```go
app.Use(keyauth.New(keyauth.Config{
    Validator: validateAPIKey,
    Error:     keyauth.ErrorInsufficientScope,
    Scope:     "read",
    ErrorHandler: func(c fiber.Ctx, err error) error {
        if c.Get(fiber.HeaderAuthorization) == "" {
            return fiber.ErrUnauthorized // no token: challenged without an error
        }
        return fiber.ErrForbidden
    },
}))
```

```http
HTTP/1.1 403 Forbidden
WWW-Authenticate: Bearer realm="Restricted", error="insufficient_scope", scope="read"
```

A response with any other status than `401`, `407` and the one that goes with
`Error` is sent without a challenge, and so is a `403` or `400` when the
extractor names no Bearer scheme.

## Default Config

```go
var ConfigDefault = Config{
    SuccessHandler: func(c fiber.Ctx) error {
        return c.Next()
    },
    ErrorHandler: func(c fiber.Ctx, _ error) error {
        return c.Status(fiber.StatusUnauthorized).SendString(ErrMissingOrMalformedAPIKey.Error())
    },
    Realm:     "Restricted",
    Extractor: extractors.FromAuthHeader("Bearer"),
}
```
