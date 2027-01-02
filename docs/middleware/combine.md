---
id: combine
---

# Combine

The Combine middleware groups handlers that each decide whether a request may continue, such as authentication middleware. `combine.Any` lets a request through when one of its handlers does, and `combine.All` requires all of them. Use it to accept an API key or a JWT on the same route, or nest the groups for a rule like "an API key, or the JWT of an administrator".

## Signatures

```go
func Any(handlers ...fiber.Handler) fiber.Handler
func All(handlers ...fiber.Handler) fiber.Handler
```

Both panic if you pass no handlers or a `nil` one, so an empty group cannot leave a route open.

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/combine"
)
```

### API key or JWT

This route accepts either the API key of another service or the token of a user. It uses the [KeyAuth](./keyauth.md) middleware and the [JWT](https://github.com/gofiber/contrib/tree/main/v3/jwt) middleware from Contrib:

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

The handlers run in order until one lets the request through, and the rest do not run. `listOrders` can read what that handler stored and tell the two apart: `jwtware.FromContext(c)` is `nil` for a request with an API key.

### API key, or JWT with a role

A route already requires every handler you list on it, so `combine.All` belongs inside `Any`:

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

When no handler lets a request through, the client gets the answer of the last one. The JWT middleware, for example, answers a request without a token with `400 Bad Request`. To send something else, end the group with a handler that writes it:

```go
app.Get("/orders", combine.Any(apiKey, userToken, func(c fiber.Ctx) error {
    return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "send an API key or a token"})
}), listOrders)
```

Your answer also carries the login challenges of the other handlers (see [When every handler refuses](#when-every-handler-refuses)). With Basic Auth in the group, for example, a `401` still makes a browser ask for the password. To leave the challenges out, delete the `WWW-Authenticate` header in a handler in front of the group, after its `c.Next()` returns.

## How it works

### Letting a request through

A handler lets a request through by calling `c.Next()`. If it returns without calling it, the request is refused, whatever the handler returned. The middleware in Fiber and Contrib works this way, and your own handlers can too.

:::caution
Every handler in `Any` can open the route, so each has to be enough on its own. These call `c.Next()` too:

- Middleware that its `Next` option skips. With `Next: isPublic` in the config of `apiKey`, `combine.Any(apiKey, userToken)` asks for no credentials at all when `isPublic` returns `true`.
- Middleware that never refuses a request, such as `requestid`, or refuses only some, such as `csrf`, which lets every `GET` through.
- An `ErrorHandler` that continues without credentials.

:::

If you set a `SuccessHandler`, it has to call `c.Next()`, or the request counts as refused. [Cache](./cache.md) and [Idempotency](./idempotency.md) do not call it when they answer from their storage, so register both behind the group.

### When every handler refuses

`Any` sends the answer of the last handler, so the order of the handlers decides what the client sees. The office network example answers `401`, which makes a browser ask for the password. With the two handlers swapped, it would answer `403`.

- The answer carries the `WWW-Authenticate` challenges of all the handlers, since each one names credentials that would work ([RFC 9110, Section 11.6.1](https://www.rfc-editor.org/rfc/rfc9110#section-11.6.1)). The same goes for `Proxy-Authenticate`.
- If a handler breaks, meaning it answers with a `5xx` status or returns an error that is not a `*fiber.Error`, its answer is sent instead, so an outage of your user database does not look like a wrong password. If the body of that answer is a stream, it is only sent if it comes from `c.SendFile()` or an in-memory reader such as a `*bytes.Reader`, and is at most 64 KiB long. Any other stream could hold up the other handlers.
- An error that is not a `*fiber.Error` counts as an outage even if your [`ErrorHandler`](../guide/error-handling.md#custom-error-handler) answers it with a `401`. If it only means that the credentials are missing or wrong, return `fmt.Errorf("%w: %w", fiber.ErrUnauthorized, err)` instead of `err`.

[KeyAuth](./keyauth.md) hides an outage by default, since it answers `401` to every error of its `Validator`. To let the outage show, return that error from its `ErrorHandler`:

```go
ErrorHandler: func(_ fiber.Ctx, err error) error {
    if err == nil || errors.Is(err, keyauth.ErrMissingOrMalformedAPIKey) {
        return fiber.ErrUnauthorized // the key is missing or wrong
    }
    return err // the key could not be checked
},
```

### What is undone after a refusal

When a handler refuses the request, `Any` undoes its changes to the response, the `Locals`, the context set with `c.SetContext()`, and the settings of `c.ViewBind()`, `c.Redirect()` and `c.Bind()` before the next one runs. If `isAdmin` turns down a JWT, for example, the handlers behind the group do not find its claims.

Some changes stay:

- Changes to the request itself, but for its cookies if an [Encrypt Cookie](./encryptcookie.md) in the group has decrypted them for the handler. One in front of the group does not count. If a handler sets a request header that an upstream server trusts, such as the name of the user, register it behind the group.
- Changes inside a value that was stored before the group, such as the data of a session.
- What a [custom context](../api/app.md#newwithcustomctx) keeps in its own fields, or stores with its own `Locals` method. If a handler sets the user there and then refuses the request, the next handler still finds that user. Keep what your handlers learn about the client in Fiber's `Locals` instead.

A body stream that was set in front of the group cannot be put back, so after a refusal the response has no body.

If a handler replaces an `io.Closer` in the `Locals` with another one and then refuses the request, the first one is put back, and the replacement is not closed. Closing it might close the first one as well, which is still in use.

Register middleware that several handlers need, such as [Session](./session.md), in front of the group, or put it in an `All` with the handler that needs it. In an `Any` group, list the API key before an `All` that contains Session: Session stores a new session for a client without one, even when the login check behind it refuses the request.

### When a group ends early

Once a handler lets the request through, `Any` does not try the others, even if a handler behind the group returns an error. It also stops after a handler that ran into the deadline of [`timeout.New`](./timeout.md), closed or took over the connection, or called `c.RestartRouting()`.

A handler can keep running after its deadline. By then the client has its answer, so a handler in the group can no longer let the request through: its `c.Next()` and `c.RestartRouting()` return `fiber.ErrServiceUnavailable`. It does not matter whether the deadline passed in the group, around it, or behind it. A handler outside of the group continues as it would on any route, and if it reaches a group then, that group decides as usual.

[`c.Abandon()`](../api/ctx.md#abandon) has the same effect once the request has reached the group. If your own handler answers a request while another goroutine keeps working on it, the handler has to call `c.Abandon()`, as `timeout.New` does.

### Calling `c.Next()` twice

When a handler in `All` calls `c.Next()` again, the handlers after it in the group run again. A handler in front of the group is different: its second call skips the group, as it would skip any other middleware, even if the group refused the request. Put a handler that tries again inside `All`, in front of the checks.

### The context in a group

The handlers in a group do not get the context of your app, but a wrapper around it. That is how the group notices their `c.Next()`. Everything in `fiber.Ctx` works as usual, and the handlers behind the group get the context of your app again.

A type assertion fails in a group, though. If your app has a [custom context](../api/app.md#newwithcustomctx), this handler works on a route, but not in a group:

```go
func isAdmin(c fiber.Ctx) error {
    if !c.(*MyCtx).IsAdmin() { // panics in a group: c is not a *MyCtx there
        return fiber.ErrForbidden
    }
    return c.Next()
}
```

The form with two results, `ctx, ok := c.(*MyCtx)`, does not panic: `ok` is `false` in a group. A handler that only refuses a request when `ok` is `true` lets every request through there. The same goes for the callbacks of a middleware in the group, such as its `Next`, `Validator` and `ErrorHandler`.

Read what the group needs in a handler in front of it, and store it in the `Locals`. A `Next` method of your custom context runs once, when the whole group has let the request through.

## API documentation

The [OpenAPI](./openapi.md#recognized-middleware) middleware documents the authentication in a group, with one security requirement for each way through it.
