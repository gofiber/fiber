---
name: fiber-context
description: Read requests and write responses with the Fiber v3 context, and bind or validate input. Use when working with fiber.Ctx to read path, query, header, cookie or body values, send JSON, text, files or redirects, set status codes and headers, use Locals, pass a context.Context to other code, or bind request data into structs with c.Bind() and a StructValidator.
---

# Fiber context and binding

`fiber.Ctx` is an interface in v3. Request helpers are defined on `fiber.Req` and response helpers on `fiber.Res`, and both are reachable on `c`. Where `Req` and `Res` both define a method, such as `Get`, `Body`, `ContentType` or `ContentLength`, `c` resolves to the request side; use `c.Res().Get(...)` and similar for the response.

Fiber v3 docs: [Context API](https://docs.gofiber.io/api/ctx/), [Binding](https://docs.gofiber.io/api/bind/), [Context guide](https://docs.gofiber.io/guide/go-context/), [Validation](https://docs.gofiber.io/guide/validation/), and [Redirects](https://docs.gofiber.io/api/redirect/).

## Zero allocation: don't keep context values

Fiber reuses request buffers and the context between requests. By default, request values are only valid inside the handler. Use `strings.Clone` for strings such as `c.Params`, `c.Query`, and `c.Get`, and `bytes.Clone` for the byte slice from `c.Body()`. Alternatively, enable `fiber.Config{Immutable: true}` for context accessor values. `Immutable` does not apply to values written by `c.Bind()`. Never store `c` or use it in a goroutine that outlives the handler.

## Reading the request

```go
app.Get("/users/:id", func(c fiber.Ctx) error {
    id := c.Params("id")                 // route parameter, "" if missing
    idNum := fiber.Params[int](c, "id")  // parsed as int
    page := fiber.Query[int](c, "page", 1)
    sort := c.Query("sort", "name")      // query value with default
    token := c.Get(fiber.HeaderAuthorization)
    theme := c.Cookies("theme", "light")
    return c.JSON(fiber.Map{"id": id, "idNum": idNum, "page": page, "sort": sort, "theme": theme, "auth": token != ""})
})
```

Other useful readers: `c.Method()`, `c.Path()`, `c.OriginalURL()`, `c.IP()`, `c.Hostname()`, `c.Queries()` (last value for each query key), `c.FormValue(key)`, `c.FormFile(key)`, `c.IsJSON()`, `c.Accepts("json")`.

For repeated keys, `c.Queries()` keeps only the last value: `?tag=a&tag=b` yields `tag: "b"`. Use `c.RequestCtx().QueryArgs().PeekMulti("tag")` to read both values as byte slices within the handler.

## Writing the response

```go
c.Status(fiber.StatusCreated)
c.Set(fiber.HeaderCacheControl, "no-store")

return c.SendString("ok")
return c.JSON(fiber.Map{"id": 42})          // application/json; charset=utf-8
return c.JSON(data, "application/problem+json")
return c.SendStatus(fiber.StatusNoContent) // drops any body for 204
return c.NoContent()
return c.SendFile("./files/report.pdf")
return c.Download("./files/report.pdf", "report.pdf")
return c.Redirect().To("/login")
return c.Redirect().Status(fiber.StatusMovedPermanently).To("/new")
return c.Redirect().Route("users.show", fiber.RedirectConfig{Params: map[string]any{"id": "42"}})
```

Methods can be chained, for example `c.Status(fiber.StatusBadRequest).JSON(...)`. The default redirect status is 303 See Other in v3. Cookies are set with `c.Cookie(&fiber.Cookie{Name: "session", Value: v, HTTPOnly: true, Secure: true})`.

## Errors from handlers

Return an error and Fiber calls the error handler:

```go
if user == nil {
    return fiber.NewError(fiber.StatusNotFound, "user not found")
}
```

Predefined errors include `fiber.ErrBadRequest`, `fiber.ErrUnauthorized`, `fiber.ErrForbidden`, `fiber.ErrNotFound` and `fiber.ErrInternalServerError`.

## Locals and context.Context

- `c.Locals(key, value)` stores a request-scoped value; `c.Locals(key)` reads it. `fiber.Locals[T](c, key)` reads it typed.
- `fiber.Ctx` implements `context.Context`, but its `Deadline`, `Done` and `Err` never report cancellation.
- For work that outlives the handler, or that needs deadlines, take `ctx := c.Context()` inside the handler and derive from that, for example `context.WithTimeout(c.Context(), 5*time.Second)`. `c.SetContext` changes what `c.Context()` returns.

## Binding input

`c.Bind()` returns a `*fiber.Bind`:

| Method | Source | Struct tag |
| --- | --- | --- |
| `Body` | body, decoder chosen by `Content-Type` | `json`, `form`, `xml`, `msgpack`, `cbor` |
| `JSON`, `XML`, `Form`, `CBOR`, `MsgPack` | body in that format | same as format |
| `Query` | query string | `query` |
| `URI` | route parameters | `uri` |
| `Header` | request headers | `header` |
| `Cookie` | request cookies | `cookie` |
| `All` | URI, body, query, headers, cookies | all of the above |

```go
// Import "errors" alongside Fiber.
func bindError(err error) error {
    var status *fiber.Error
    if errors.As(err, &status) {
        return err
    }
    return fiber.ErrBadRequest
}

type CreateUser struct {
    Name  string `json:"name" validate:"required"`
    Email string `json:"email" validate:"required,email"`
}

type CreateUserQuery struct {
    Org int `query:"org"`
}

app.Post("/users", func(c fiber.Ctx) error {
    var body CreateUser
    if err := c.Bind().Body(&body); err != nil {
        return bindError(err)
    }
    var query CreateUserQuery
    if err := c.Bind().Query(&query); err != nil {
        return bindError(err)
    }
    return c.Status(fiber.StatusCreated).JSON(fiber.Map{
        "name": body.Name, "email": body.Email, "org": query.Org,
    })
})
```

Bind into separate structs when fields must come from a specific source. In this example, `name` and `email` come from the body, and `org` comes only from the query string.

Binding rules to keep in mind:

- `Body` picks the decoder from `Content-Type`. If no decoder matches, or the header is empty, it returns `fiber.ErrUnprocessableEntity` (422).
- `All` defaults to URI, body, query, headers, then cookies. A top-level `binding_source` tag can reorder or omit sources. Each source fills only fields still at their zero value. Top-level fields and promoted fields from unnamed embedded structs (including pointers to exported structs) merge individually. An embedded struct named by a bind tag (such as `json:"meta"` or `query:"meta"`) is treated as one nested value, even though Go promotes its fields. Once a source sets that nested value, later sources do not fill its individual fields. A source with no tag for a field still fills it from a key matching the Go field name, so read values the client must not choose, such as a role from a trusted header, from that one source instead.
- `All` needs a non-nil pointer to a struct.
- In the default manual mode a parse failure is returned as a `*fiber.BindError`, which the default error handler answers with 500. Preserve existing `*fiber.Error` statuses and map other bind errors to 400, as above. Alternatively, call `c.Bind().WithAutoHandling()` to turn parse failures into a `*fiber.Error` with status 400. `WithAutoHandling` does not panic; still return on error.
- `c.Bind()` returns the same `*Bind` for the whole request, so settings such as `WithAutoHandling` stay in effect for later binds in that request.

## Validation

Set a `fiber.Config.StructValidator` that implements `Validate(out any) error`, commonly a wrapper around `github.com/go-playground/validator/v10`. Binding then validates struct destinations using `validate` tags. Validation errors are not wrapped in `*BindError`, and only `All` under `WithAutoHandling` turns them into a 400, so map them to a client error yourself. `c.Bind().SkipValidation(true)` disables validation for later binds of the request.
