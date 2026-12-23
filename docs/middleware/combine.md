---
id: combine
---

# Combine

The Combine middleware groups handlers that decide whether a request goes on, such as the authentication middleware. `combine.Any` lets a request through when one of its handlers does, and `combine.All` when all of them do. Use it to accept an API key or a JWT on the same route, and nest the groups for a rule like "an API key, or the JWT of an administrator".

## Signatures

```go
func Any(handlers ...fiber.Handler) fiber.Handler
func All(handlers ...fiber.Handler) fiber.Handler
```

Both panic when they are given no handler, or a nil one, so an empty group cannot leave a route open.

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/combine"
)
```

### API key or JWT

This route takes the key of another service as well as the token of a user. It uses the [KeyAuth](./keyauth.md) middleware and the [JWT](https://github.com/gofiber/contrib/tree/main/v3/jwt) middleware from Contrib:

```go
apiKey := keyauth.New(keyauth.Config{
    Extractor: extractors.FromHeader("X-API-Key"),
    Validator: validateAPIKey,
})
userToken := jwtware.New(jwtware.Config{
    SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte("secret")},
})

app.Get("/orders", combine.Any(apiKey, userToken), listOrders)
```

The handlers run in order until one lets the request through, and the rest are not run. `listOrders` finds what that handler stored, so it can tell the two apart: `jwtware.FromContext(c)` is `nil` for a request with an API key.

### API key, or JWT with a role

`combine.All` does what the same handlers do when a route lists them one after the other, so its place is inside `Any`:

```go
app.Delete("/orders/:id", combine.Any(apiKey, combine.All(userToken, isAdmin)), deleteOrder)

func isAdmin(c fiber.Ctx) error {
    claims, ok := jwtware.FromContext(c).Claims.(jwt.MapClaims)
    if !ok || claims["role"] != "admin" {
        return fiber.ErrForbidden
    }
    return c.Next()
}
```

### Office network or password

```go
app.Use("/admin", combine.Any(
    ipfilter.New(ipfilter.Config{AllowedIPs: []string{"203.0.113.0/24"}}),
    basicauth.New(basicauth.Config{Users: users}),
))

// 203.0.113.9                          → next handler
// 198.51.100.4, with a valid password  → next handler
// 198.51.100.4, without one            → 401 Unauthorized
```

### Your own answer

A client that no handler lets through gets the answer of the last one. The JWT middleware, for example, answers a request without a token with `400 Bad Request`. To send another answer, end the group with a handler that writes it:

```go
app.Get("/orders", combine.Any(apiKey, userToken, func(c fiber.Ctx) error {
    return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "send an API key or a token"})
}), listOrders)
```

## How it works

### Letting a request through

A handler lets a request through by calling `c.Next()`. One that returns without calling it refuses the request, whatever it returns. The middleware of Fiber and Contrib works that way, and so can your own handlers.

:::caution
Every handler in `Any` has to be enough on its own, as any one of them opens the route. These call `c.Next()` too:

- A middleware that its `Next` option skips. With `Next: isPublic` in the config of `apiKey`, `combine.Any(apiKey, userToken)` asks for no credentials at all where `isPublic` returns `true`.
- A middleware that refuses nothing, such as `requestid`, or only some requests, such as `csrf`, which lets every `GET` through.
- An `ErrorHandler` that goes on without credentials.

:::

A `SuccessHandler` of your own has to call `c.Next()`, or the request counts as refused.

### When no handler lets it through

`Any` sends the answer of the last handler, so the order decides what the client is told. The example with the office network answers `401`, which makes a browser ask for the password. With the two handlers swapped, it would answer `403`.

- The answer carries the `WWW-Authenticate` challenges of all the handlers, since each of them names credentials that would do ([RFC 9110, Section 11.6.1](https://www.rfc-editor.org/rfc/rfc9110#section-11.6.1)). The same goes for `Proxy-Authenticate`.
- A handler that broke is not a refusal. If one answered with a `5xx` status, or returned an error that is not a `*fiber.Error`, its answer is sent instead, so an outage of your user database does not look like a wrong password.

### What a refusal leaves behind

Before `Any` runs the next handler, it undoes what the one that refused the request changed: the response, the `Locals`, the context set with `c.SetContext()`, and the settings of `c.ViewBind()`, `c.Redirect()` and `c.Bind()`. The handlers behind the group therefore find no claims of a JWT that `isAdmin` turned down.

Some changes stay:

- Those to the request itself. A handler that sets a request header an upstream server trusts, such as the name of the user, therefore belongs behind the group.
- Those inside a value that was stored before the group, such as the data of a session.
- What a [custom context](../api/app.md#newwithcustomctx) keeps in fields of its own, or stores in a `Locals` method of its own. If a handler that refused the request set the user there, the next one finds that user. Keep what your handlers learn about the client in Fiber's `Locals` instead.

A body stream that was set in front of the group cannot be put back, so a refusal leaves the response without a body.

Register middleware that several handlers need, such as [Session](./session.md), in front of the group, or inside `All` with the handler that needs it. List that `All` after an API key: Session stores a new session for a client without one, even when the login check behind it refuses the request.

### When a group ends early

Once a handler lets the request through, no other is tried, even if a handler behind the group returns an error. Nor is one tried after a handler that ran into the deadline of [`timeout.New`](./timeout.md), closed or took over the connection, or called `c.RestartRouting()`.

A handler can still be running after its deadline. The client already has its answer then, so `c.Next()` no longer goes on in any handler of the group: it returns `fiber.ErrServiceUnavailable`, and so does a group the request gets to after the deadline. The same is true of `c.Next()` once a handler of the group called `c.Abandon()`.

## API documentation

The [OpenAPI](./openapi.md#recognized-middleware) middleware documents the authentication in a group: one security requirement for each way through it.
