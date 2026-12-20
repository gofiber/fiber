---
id: mcp
---

# MCP

The MCP middleware exposes the tools of a [Fiber](https://github.com/gofiber/fiber) app over the [Model Context Protocol](https://modelcontextprotocol.io)'s Streamable HTTP transport, so that an MCP client, such as an AI assistant, can list and call them.

The protocol and the transport are the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk)'s. This package mounts the SDK's HTTP handler in the app and gives a tool the shape of a Fiber handler: it is called with a `fiber.Ctx` of the request that carried the call and the arguments the client sent, decoded into a struct, and returns its result as a struct.

The handler answers every request that reaches it, so it does not authenticate them. Register it behind the middleware that does; see [Authentication](#authentication).

## Signatures

```go
func New(config ...Config) *Server

func Tool[In, Out any](s *Server, name, description string, h ToolHandler[In, Out])

type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

func (s *Server) Handler() fiber.Handler

func (s *Server) MCP() *gomcp.Server
```

`Tool` is a package-level function rather than a method because Go 1.26 cannot declare type parameters on a method.

## Examples

Import the packages the examples use:

```go
import (
    "context"
    "errors"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/basicauth"
    "github.com/gofiber/fiber/v3/middleware/mcp"
)
```

Fiber runs the handlers of a request in the order they were registered, so a middleware that a tool relies on, such as one that authenticates the request or stores a Local, must be registered before the MCP route. Each example below registers its middleware before its route: to add one to an app that already has the route, put the middleware in front of it.

### Serve one tool

```go
type helloIn struct {
    Name string `json:"name"`
}

type helloOut struct {
    Greeting string `json:"greeting"`
}

srv := mcp.New(mcp.Config{Name: "hello-server", Version: "1.0.0"})

mcp.Tool(srv, "hello", "Greets someone", func(_ context.Context, c fiber.Ctx, in helloIn) (helloOut, error) {
    return helloOut{Greeting: "Hello, " + in.Name + "!"}, nil
})

app := fiber.New()
app.All("/mcp", srv.Handler())
```

The JSON field tags of `In` are the tool's input schema and those of `Out` its output schema, which the client shows to the model. A client that sends arguments that do not match the schema is answered with a failed tool result, before the handler runs. An error the handler returns is sent the same way: the HTTP status stays 200, as the protocol carries a failed call in the result rather than in the status. A tool that panics is answered with a failed tool result too, which says no more than that it panicked, and the panic is logged with its stack, as the recover middleware does for a handler.

### A tool that reads what an earlier middleware set

```go
app := fiber.New()

app.Use(func(c fiber.Ctx) error {
    c.Locals("user", "alice")
    return c.Next()
})

mcp.Tool(srv, "whoami", "Names the caller", func(_ context.Context, c fiber.Ctx, _ struct{}) (helloOut, error) {
    user, ok := c.Locals("user").(string)
    if !ok {
        return helloOut{}, errors.New("no user")
    }
    return helloOut{Greeting: user}, nil
})

app.All("/mcp", srv.Handler()) // after the middleware, which runs first
```

The `fiber.Ctx` a tool receives is a context of the call's own. It holds what the request that carried the call held when it reached the MCP handler: its method, path, headers, IP and Locals, and `c.Context()` answers with the values of that request's context. It is a copy because the SDK may stream its response while a call still runs, such as when a long call gets the keep-alive comments of its stream: the handler then returns, and the middleware in front of it go on with the request's own context while the tool reads its copy.

What a tool writes to `c` reaches no response, the route's params are not set, and a value a Local holds is the request's own, which the middleware that stored it may change or release once the response streams. A value a tool stores in a Local is closed when the tool returns if it is an `io.Closer`, as one of a request is when the request ends. `c` is valid only until the tool returns: do not keep it.

The first parameter of a tool is the context of the call. On a server with sessions, the SDK cancels it when the client cancels the call, so a long tool returns from it rather than running on:

```go
mcp.Tool(srv, "slow", "Does slow work", func(ctx context.Context, c fiber.Ctx, _ struct{}) (helloOut, error) {
    select {
    case <-ctx.Done():
        return helloOut{}, ctx.Err()
    case <-time.After(10 * time.Second):
        return helloOut{Greeting: "done"}, nil
    }
})
```

A stateless server does not cancel it; see [Stateless server](#stateless-server).

### Stateless server

```go
srv := mcp.New(mcp.Config{Stateless: true})
```

A stateless server keeps no session, so each request stands on its own and any instance of the app can answer any request, behind a load balancer as well as one process. Leave `Stateless` off, which is the protocol's default, for a server that sends notifications to a client, which needs a session.

A stateless server answers each request in a session of its own, so the cancellation a client sends for a call, which comes in another request, does not reach the call: the context of a tool is not canceled, and the tool runs until it returns, with the request that carried the call waiting for it. Bound the work of a long tool yourself, such as with `context.WithTimeout`.

### Sessions

A server with sessions closes a session that receives no request for `SessionTimeout`, five minutes unless set, which also ends its stream. A client that sends a request in it later is answered with 404 and opens a new session, as the protocol has it do. Only a POST counts: a client that only listens on its stream keeps its session with a ping. A negative `SessionTimeout` keeps an idle session until the client deletes it, so that a client that leaves without deleting its session leaves it behind.

```go
srv := mcp.New(mcp.Config{SessionTimeout: time.Hour})
```

A stream that carries nothing for `StreamKeepAlive`, 30 seconds unless set, gets a comment, which a client ignores, so that a proxy does not close it. The comment also tells when the client of a session's stream left without deleting its session: fasthttp notices a client that left only when a write to it fails, and the stream then ends.

### Beyond tools

`MCP` returns the SDK's server, for registering what `Tool` does not wrap: a resource, a prompt, a notification handler or a hook.

The SDK's types are not re-exported, so import the SDK's package for them; `mcp` is this middleware's package:

```go
import gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

srv.MCP().AddResource(&gomcp.Resource{URI: "file://hello", Name: "hello"}, handler)
```

See the SDK's documentation for those.

### Authentication

```go
app := fiber.New()

app.Use(basicauth.New(basicauth.Config{
    Authorizer: func(user, pass string, c fiber.Ctx) bool {
        return user == "alice" && pass == "secret"
    },
}))

app.All("/mcp", srv.Handler()) // after the authentication, which runs first
```

Register the authentication before the MCP route: a route registered before it serves its requests without them passing through it. Any middleware that authenticates a request works, as `keyauth` or a session middleware does; the client then sends its credential with every request of the session.

Fiber's authentication middleware does not tell the SDK who the user is, so a session is not tied to the user who opened it: any client that passes the authentication and holds a session's `Mcp-Session-Id`, such as one read from a log, can send requests in the session and read its stream. To tie a session to its user, authenticate with the SDK's own bearer authentication, mounted with the [adaptor](./adaptor.md) middleware. The SDK then refuses another user's requests in the session with 403:

```go
import (
    "net/http"

    "github.com/gofiber/fiber/v3/middleware/adaptor"
    "github.com/modelcontextprotocol/go-sdk/auth"
)

verify := func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
    // Look the token up; UserID names the user a session is tied to.
    return &auth.TokenInfo{UserID: "alice", Expiration: time.Now().Add(time.Hour)}, nil
}

app.Use(adaptor.HTTPMiddleware(auth.RequireBearerToken(verify, nil)))
app.All("/mcp", srv.Handler())
```

Each session holds memory until it is deleted or times out, so on an endpoint open to untrusted clients, register the [limiter](./limiter.md) middleware before the MCP route too.

## Config

| Property | Type | Description | Default |
| :------- | :--- | :---------- | :------ |
| Name | `string` | The server's name, as an MCP client shows it. | `"fiber-mcp"` |
| Version | `string` | The server's version. | `fiber.Version` |
| SessionTimeout | `time.Duration` | How long a session may receive no request before the server closes it. A client that sends one later is answered with 404 and opens a new session. A negative value keeps an idle session until the client deletes it. | `5 * time.Minute` |
| StreamKeepAlive | `time.Duration` | How long a stream of Server-Sent Events may carry no bytes before the server writes a comment, which a client ignores. It keeps an idle stream open through a proxy, and ends the stream of a session whose client left without deleting it. A negative value writes none. | `30 * time.Second` |
| Stateless | `bool` | Makes the server keep no session: it reads and sets no `Mcp-Session-Id` header and answers GET and DELETE with 405. Each request stands on its own, and the context of a tool is not canceled when the client cancels the call. | `false` |
| JSONResponse | `bool` | Makes the server answer a request that carries a message with a JSON body rather than a stream of Server-Sent Events. | `false` |

## Default Config

```go
var ConfigDefault = Config{
    Name:            "fiber-mcp",
    Version:         fiber.Version,
    SessionTimeout:  5 * time.Minute,
    StreamKeepAlive: 30 * time.Second,
    Stateless:       false,
    JSONResponse:    false,
}
```
