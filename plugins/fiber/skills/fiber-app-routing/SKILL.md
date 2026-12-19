---
name: fiber-app-routing
description: Create and structure a Fiber v3 app and its routes. Use when writing github.com/gofiber/fiber/v3 code that creates an app, registers routes with Get, Post, Add, All or Use, defines path parameters, wildcards or route constraints, groups routes, mounts sub-apps, serves static files, starts or shuts down the server, or tests handlers with app.Test.
---

# Fiber app and routing

Fiber v3 is imported as `github.com/gofiber/fiber/v3` and requires Go 1.26 or later. Handlers take `fiber.Ctx`, an interface, not `*fiber.Ctx` as in v2.

Fiber v3 docs: [App API](https://docs.gofiber.io/api/app/), [Fiber API](https://docs.gofiber.io/api/fiber/), [Routing](https://docs.gofiber.io/guide/routing/), and [Grouping](https://docs.gofiber.io/guide/grouping/).

## Minimal app

```go
package main

import (
    "log"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    log.Fatal(app.Listen(":3000"))
}
```

Pass a `fiber.Config` to `fiber.New` to change app settings, for example `fiber.New(fiber.Config{CaseSensitive: true, ErrorHandler: myHandler})`. Listen options such as TLS, prefork (`EnablePrefork`) and the startup message live in `fiber.ListenConfig`, the second argument of `app.Listen`:

```go
app.Listen(":443", fiber.ListenConfig{
    CertFile:    "./cert.pem",
    CertKeyFile: "./key.pem",
})
```

## Registering routes

```go
// HTTP methods
func (app *App) Get(path string, handler any, handlers ...any) Router
func (app *App) Post(path string, handler any, handlers ...any) Router
// Put, Delete, Patch, Head, Options, Connect, Trace and Query follow the same shape.

// Add registers the same handlers on several methods at once.
func (app *App) Add(methods []string, path string, handler any, handlers ...any) Router

// All registers the route on every HTTP method at the exact path.
func (app *App) All(path string, handler any, handlers ...any) Router

// Use mounts middleware (or a sub-app) on a prefix. Without a path it matches every request.
func (app *App) Use(args ...any) Router
```

- The canonical handler is `func(c fiber.Ctx) error`; `func(c fiber.Ctx)` is accepted too.
- Fiber also adapts `net/http` handlers (`http.Handler`, `http.HandlerFunc`), Express-style callbacks and fasthttp handlers when you pass them to a route method.
- Several handlers on one route run in order. Each one calls `return c.Next()` to pass control on; returning without `c.Next()` stops the chain.
- `Get`, `Post` and `All` match the exact path. `Use` matches a prefix at a slash boundary: `/john` matches `/john/doe` but not `/johnnnnn`.
- Routes match in registration order, so register fixed paths before parameterized ones.
- A path that exists only for another method answers 405 with an `Allow` header; a path that matches nothing answers 404.
- Fiber registers a `HEAD` route for every `GET` route unless `DisableHeadAutoRegister` is set.
- Fiber v3 has no `app.Mount`. Mount a sub-app with `app.Use("/john", micro)`. Inside the mounted app `c.Path()` is still the full path; `c.MountPath()` returns the prefix.
- Fiber does not understand `net/http` `ServeMux` patterns: `/users/{id}` is literal text. Write `:id`, and write `*` instead of `{path...}`.

## Groups and chains

```go
api := app.Group("/api")
v1 := api.Group("/v1")
v1.Get("/users", listUsers) // GET /api/v1/users

app.Route("/admin", func(r fiber.Router) {
    r.Get("/stats", stats) // GET /admin/stats
})

app.RouteChain("/events").
    Get(func(c fiber.Ctx) error { return c.SendString("GET /events") }).
    Post(func(c fiber.Ctx) error { return c.SendString("POST /events") })
```

A group can take middleware that applies to its routes: `app.Group("/admin", authMiddleware)`. `app.Domain("api.example.com")` scopes routes to a hostname pattern.

## Parameters and wildcards

| Pattern | Meaning | Read with |
| --- | --- | --- |
| `:name` | named parameter, one segment | `c.Params("name")` |
| `:name?` | optional named parameter | `c.Params("name")` |
| `*` | greedy optional wildcard | `c.Params("*")` |
| `+` | greedy required wildcard (at least one character) | `c.Params("+")` |

With several wildcards, use a 1-based index: `c.Params("*1")`, `c.Params("*2")`. `fiber.Params[int](c, "id")` parses a parameter into another type. The hyphen, dot and colon (`-`, `.`, `:`) between parameters are literal separators, as in `/flights/:from-:to`. Escape a special character with `\\`, for example `/v1/resource\:customVerb`.

An optional parameter only makes its own value optional: `/user/:name?/books` matches `/user//books` but not `/user/books`, so register the shorter form separately.

## Route constraints

Constraints decide whether a route matches. A value that fails a constraint makes the route not match, so the response is 404, not 400.

```go
app.Get("/users/:id<int>", getUser)
app.Get("/files/:name<minLen(3);maxLen(64)>", getFile)
app.Get(`/days/:date<regex(^\d{4}-\d{2}-\d{2}$)>`, getDay)
```

Built-in constraints: `int`, `bool`, `guid`, `float`, `alpha`, `minLen`, `maxLen`, `len`, `betweenLen`, `min`, `max`, `range`, `datetime(layout)` and `regex(expression)`. Combine them with `;`. A `regex` is matched anywhere in the value unless anchored with `^` and `$`. A misspelled constraint name is ignored. Invalid regular expression syntax panics at route registration with the default regex compiler. Register your own with `app.RegisterCustomConstraint`, before the routes that use it; it implements `fiber.CustomConstraint` (`Name() string` and `Execute(param string, args ...string) bool`).

## Static files

`app.Static` was removed in v3. Use the static middleware:

```go
import "github.com/gofiber/fiber/v3/middleware/static"

app.Get("/*", static.New("./public"))
```

## Errors

Handlers return errors and Fiber passes them to the error handler. `fiber.NewError(fiber.StatusNotFound, "user not found")` and the predefined errors such as `fiber.ErrNotFound` carry a status. Set a custom handler with `fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error { ... }}`. Panics are not recovered unless `recover.New()` is registered.

## Testing

```go
req := httptest.NewRequest(http.MethodGet, "/users/42", nil)
resp, err := app.Test(req)
if err != nil {
    log.Fatal(err)
}
defer resp.Body.Close()
```

`app.Test(req *http.Request, config ...fiber.TestConfig)` returns `*http.Response`. The default timeout is one second; `fiber.TestConfig{Timeout: 0}` disables it. The `fibertest` package adds helpers.
