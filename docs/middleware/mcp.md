---
id: mcp
---

# MCP

The MCP middleware exposes the tools of a [Fiber](https://github.com/gofiber/fiber) app over the [Model Context Protocol](https://modelcontextprotocol.io)'s Streamable HTTP transport, so that an MCP client, such as an AI assistant, can list and call them.

The protocol and the transport are the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk)'s. This package mounts the SDK's HTTP handler in the app and gives a tool the shape of a Fiber handler: it is called with the request's `fiber.Ctx` and the arguments the client sent, decoded into a struct, and returns its result as a struct.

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

Import the package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/mcp"
)
```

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

The JSON field tags of `In` are the tool's input schema and those of `Out` its output schema, which the client shows to the model. A client that sends arguments that do not match the schema is answered with a failed tool result, before the handler runs. An error the handler returns is sent the same way: the HTTP status stays 200, as the protocol carries a failed call in the result rather than in the status.

### A tool that reads what an earlier middleware set

The `fiber.Ctx` a tool receives is the one of the request that carries the call, so it reads the Locals, the headers and anything else an earlier handler stored on the request.

```go
app.Use(func(c fiber.Ctx) error {
    c.Locals("user", "alice")
    return c.Next()
})

mcp.Tool(srv, "whoami", "Names the caller", func(_ context.Context, c fiber.Ctx, in struct{}) (helloOut, error) {
    return helloOut{Greeting: c.Locals("user").(string)}, nil
})
```

The context is valid only while that request is answered: do not keep it past the return of the tool.

The first parameter of a tool is the context of the call. The SDK cancels it when the client cancels the call, so a long tool returns from it rather than running on:

```go
mcp.Tool(srv, "slow", "Does slow work", func(ctx context.Context, c fiber.Ctx, in struct{}) (helloOut, error) {
    select {
    case <-ctx.Done():
        return helloOut{}, ctx.Err()
    case <-time.After(10 * time.Second):
        return helloOut{Greeting: "done"}, nil
    }
})
```

### Stateless server

```go
srv := mcp.New(mcp.Config{Stateless: true})
```

A stateless server keeps no session, so each request stands on its own and any instance of the app can answer any request, behind a load balancer as well as one process. Leave `Stateless` off, which is the protocol's default, for a server that sends notifications to a client, which needs a session.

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
app.Use(basicauth.New(basicauth.Config{
    Authorizer: func(user, pass string, c fiber.Ctx) bool {
        return user == "alice" && pass == "secret"
    },
}))

app.All("/mcp", srv.Handler())
```

Any middleware that authenticates a request works, as `keyauth` or a session middleware does; the client then sends its credential with every request of the session.

## Config

| Property | Type | Description | Default |
| :------- | :--- | :---------- | :------ |
| Name | `string` | The server's name, as an MCP client shows it. | `"fiber-mcp"` |
| Version | `string` | The server's version. | `fiber.Version` |
| Stateless | `bool` | Makes the server keep no session: it reads and sets no `Mcp-Session-Id` header and answers GET and DELETE with 405. Each request stands on its own. | `false` |
| JSONResponse | `bool` | Makes the server answer a request that carries a message with a JSON body rather than a stream of Server-Sent Events. | `false` |

## Default Config

```go
var ConfigDefault = Config{
    Name:         "fiber-mcp",
    Version:      fiber.Version,
    Stateless:    false,
    JSONResponse: false,
}
```
