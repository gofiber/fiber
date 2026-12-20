---
id: mcp
---

# MCP [Beta]

The MCP middleware exposes the tools of a [Fiber](https://github.com/gofiber/fiber) app over the [Model Context Protocol](https://modelcontextprotocol.io)'s Streamable HTTP transport, so that an MCP client, such as an AI assistant, can list and call them.

The protocol and the transport are the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk)'s. This package mounts the SDK's HTTP handler in the app and gives a tool, a resource and a prompt the shape of a Fiber handler: a tool is called with a `fiber.Ctx` of the request that carried the call and the arguments the client sent, decoded into a struct, and returns its result as a struct.

The handler answers every request that reaches it, so it does not authenticate them. Register it behind the middleware that does; see [Authentication](#authentication).

## Signatures

```go
func New(config ...Config) *Server

func Tool[In, Out any](s *Server, name, description string, h ToolHandler[In, Out])

type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

func Resource(s *Server, r *gomcp.Resource, h ResourceHandler)

func ResourceTemplate(s *Server, t *gomcp.ResourceTemplate, h ResourceHandler)

type ResourceHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error)

func Prompt(s *Server, p *gomcp.Prompt, h PromptHandler)

type PromptHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error)

func FromContext(ctx context.Context) (fiber.Ctx, bool)

func (s *Server) Handler() fiber.Handler

func (s *Server) MCP() *gomcp.Server
```

`Tool` and the other helpers are package-level functions rather than methods because Go 1.26 cannot declare type parameters on a method. `gomcp` is the SDK's package, whose types are not re-exported: `mcp` is this middleware's.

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
    gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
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

The `fiber.Ctx` a tool receives is a context of the call's own, built of a copy of the request with [`fiber.CopyContext`](../api/fiber.md#copycontext). It holds what the request that carried the call held when it reached the MCP handler: its method, path, headers, IP and Locals, and `c.Context()` answers with the values of that request's context. It is a copy because the SDK may stream its response while a call still runs, such as when a long call gets the keep-alive comments of its stream: the handler then returns, and the middleware in front of it go on with the request's own context while the tool reads its copy.

What a tool writes to `c` reaches no response, the route's params are not set, and a value a Local holds is the request's own, which the middleware that stored it may change or release once the response streams. A value a tool stores in a Local is not closed when the tool returns, as one of a request is when the request ends: close what you store. `c` is valid only until the tool returns: do not keep it.

The first parameter of a tool is the context of the call, which is canceled when the client gives the call up, so a long tool returns from it rather than running on:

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

How a client gives a call up depends on its protocol; see [Clients with and without sessions](#clients-with-and-without-sessions).

### Resources and prompts

`Resource`, `ResourceTemplate` and `Prompt` register a resource, the resources of a URI template and a prompt, each with the SDK's own definition of it. Their handlers get the same `fiber.Ctx` a tool does, and the SDK's request and result:

```go
mcp.Resource(srv, &gomcp.Resource{URI: "app://profile", Name: "profile"},
    func(_ context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
        user, ok := c.Locals("user").(string)
        if !ok {
            return nil, errors.New("no user")
        }
        return &gomcp.ReadResourceResult{Contents: []*gomcp.ResourceContents{{URI: req.Params.URI, Text: user}}}, nil
    })

mcp.Prompt(srv, &gomcp.Prompt{Name: "greet"},
    func(_ context.Context, c fiber.Ctx, _ *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error) {
        text := "Greet the user at " + c.IP()
        return &gomcp.GetPromptResult{Messages: []*gomcp.PromptMessage{{Role: "user", Content: &gomcp.TextContent{Text: text}}}}, nil
    })
```

An error such a handler returns is the error of the client's request, as is a panic, which is logged with its stack and tells the client no more than that it happened.

### Clients with and without sessions

The protocol has two ways for a client to talk to a server, and a client says with each request which revision of the protocol it speaks:

- A client of revision `2026-07-28` or later keeps no session. Each of its requests stands on its own, so any instance of the app can answer it, and it gives a call up by closing the request.
- A client of an older revision opens a session with its first request and names it in the `Mcp-Session-Id` header of the others. The server keeps the session in memory, can send the client messages on a stream the client holds open, and is told with a message when the client gives a call up.

One mount serves both: a request of a revision without sessions is answered without one, and a client of an older revision gets a session. Nothing has to be configured for that.

A session is closed when it received no request for `Transport.SessionTimeout`, five minutes unless set, which also ends its stream. A client that sends a request in it later is answered with 404 and opens a new session, as the protocol has it do. Only a POST counts: a client that only listens on its stream keeps its session with a ping. A negative value keeps an idle session until the client deletes it, so that a client that leaves without deleting its session leaves it behind.

```go
srv := mcp.New(mcp.Config{Transport: gomcp.StreamableHTTPOptions{SessionTimeout: time.Hour}})
```

A stream that carries nothing for `Transport.StreamKeepAlive`, 30 seconds unless set, gets a comment, which a client ignores, so that a proxy does not close it. The comment also tells when a client is gone: fasthttp notices a client that left only when a write to it fails. That ends the stream of a session whose client left without deleting it, and cancels the context of the tools a client of a revision without sessions was waiting for, within a few of those intervals. A response sent in one piece, as with `Transport.JSONResponse`, has no such write, so its client is not missed before the tool returns: bound the work of a long tool yourself, such as with `context.WithTimeout`.

Sessions live in the memory of one instance. Behind a load balancer that does not send a client's requests to the instance that holds its session, turn them off:

```go
srv := mcp.New(mcp.Config{Transport: gomcp.StreamableHTTPOptions{Stateless: true}})
```

A stateless server answers a client of an older revision without a session too: it reads and sets no `Mcp-Session-Id` header and answers GET and DELETE with 405. Such a client then has no stream for the server to send it messages on, and the message it sends to give a call up, which comes in another request, does not reach the call: the context of its tool is not canceled.

### The SDK's server and options

`Config.Server` takes a server built with the SDK, for the options only the SDK has, such as its instructions, a logger or a completion handler. `Tool` and the other helpers register on it. `Config.Transport` holds the SDK's options of the transport, which are passed on as they are but for those described above:

```go
own := gomcp.NewServer(&gomcp.Implementation{Name: "hello-server", Version: "1.0.0"},
    &gomcp.ServerOptions{Instructions: "Greets people."})

srv := mcp.New(mcp.Config{
    Server:    own,
    Transport: gomcp.StreamableHTTPOptions{MaxRequestBodyBytes: 1 << 20},
})
```

`MCP` returns the SDK's server, for registering what this package does not wrap: a tool with the SDK's own definition and result, a handler of another request or a middleware. A handler registered on it gets the `fiber.Ctx` of its call from `FromContext`, with the context it was given:

```go
gomcp.AddTool(srv.MCP(), &gomcp.Tool{Name: "whoami", Title: "Who am I", Annotations: &gomcp.ToolAnnotations{ReadOnlyHint: true}},
    func(ctx context.Context, _ *gomcp.CallToolRequest, _ struct{}) (*gomcp.CallToolResult, helloOut, error) {
        c, ok := mcp.FromContext(ctx)
        if !ok {
            return nil, helloOut{}, mcp.ErrNoContext
        }
        return nil, helloOut{Greeting: c.IP()}, nil
    })
```

A middleware added to the SDK's server before the app starts finds the context too, for the requests it is run for, and may read it until it returns. `FromContext` has no context for a call that came with no request of a Fiber app, as over another transport connected through `MCP`, which the helpers answer with `ErrNoContext`, nor for a notification, which the SDK handles once the request that carried it was answered. A tool registered on the SDK's server that panics is answered as one registered with `Tool` is. See the SDK's documentation for the rest.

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

The handler answers every request that reaches it, so register the authentication before the MCP route: a route registered before it serves its requests without them passing through it. Any middleware that authenticates a request works, as `keyauth` or a session middleware does; the client then sends its credential with every request.

The authentication does not say whose a session is: any client that passes it and holds a session's `Mcp-Session-Id`, such as one read from a log, can send requests in the session and read its stream. `SessionOwner` names who a request is from. A session then belongs to the one named for the request that opened it, and a request in it from anyone else is refused with 403:

```go
srv := mcp.New(mcp.Config{
    SessionOwner: func(c fiber.Ctx) string {
        return basicauth.UsernameFromContext(c)
    },
})
```

The SDK's own bearer authentication, mounted with the [adaptor](./adaptor.md) middleware, ties a session to its user as well, and answers a request without a token as OAuth has a resource server do. Its verifier is yours: it must refuse every token it does not know, with an error that is `auth.ErrInvalidToken`, or anyone with any token is let in. `auth.ProtectedResourceMetadataHandler` serves the metadata a client finds the authorization server with, which the answer to a request without a token points to. Register it before the authentication, as a client reads it without a token:

```go
import (
    "net/http"

    "github.com/gofiber/fiber/v3/middleware/adaptor"
    "github.com/modelcontextprotocol/go-sdk/auth"
    "github.com/modelcontextprotocol/go-sdk/oauthex"
)

verify := func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
    // lookupToken is yours: it returns the user and the expiry of a token you issued.
    user, expires, ok := lookupToken(ctx, token)
    if !ok {
        return nil, auth.ErrInvalidToken // any other token is refused with 401
    }
    return &auth.TokenInfo{UserID: user, Expiration: expires}, nil // UserID names the user a session is tied to
}

const metadataURL = "https://api.example.com/.well-known/oauth-protected-resource"
metadata := &oauthex.ProtectedResourceMetadata{
    Resource:             "https://api.example.com/mcp",
    AuthorizationServers: []string{"https://auth.example.com"},
}
app.All("/.well-known/oauth-protected-resource", adaptor.HTTPHandler(auth.ProtectedResourceMetadataHandler(metadata)))

app.Use(adaptor.HTTPMiddleware(auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: metadataURL})))
app.All("/mcp", srv.Handler())
```

Each session holds memory until it is deleted or times out, so on an endpoint open to untrusted clients, register the [limiter](./limiter.md) middleware before the MCP route too.

### Requests from a browser

A browser names the page a request is sent for in the `Origin` header. A page a user visits must not be able to drive a server the user's browser reaches, such as one on the user's machine or network, so the handler refuses with 403 a request whose `Origin` is not the scheme, host and port the request was sent to, as the [csrf](./csrf.md) middleware tells them. A request without an `Origin`, as a client that is no browser sends it, is served. Behind a proxy that ends the TLS, the app receives over HTTP a request a page loaded over HTTPS sent: have the app trust the proxy, with `TrustProxy`, so that it knows the scheme, or list the origin. To serve the pages of another origin, list it:

```go
srv := mcp.New(mcp.Config{AllowedOrigins: []string{"https://app.example.com"}})
```

The origins are read as the [cors](./cors.md) middleware reads its `AllowOrigins`: an entry is the origin as a browser sends it, without the port of its scheme; it may name the subdomains of a host, as `"https://*.example.com"`, or the origin of an app's own pages, as `"tauri://localhost"`; and `"*"` allows every origin. Before its own request, a browser asks with an OPTIONS request whether the page may send it, which this handler does not answer: register the [cors](./cors.md) middleware before the MCP route for a page of another origin, with the same origins. The SDK also refuses a request that arrived at a loopback address with a `Host` that names another machine; to list the hosts a server answers to, register the [hostauthorization](./hostauthorization.md) middleware before the MCP route.

## Config

| Property | Type | Description | Default |
| :------- | :--- | :---------- | :------ |
| Server | `*gomcp.Server` | The SDK's server the handler serves, for a server built with the options only the SDK takes. | A server named `Name` at `Version` |
| Name | `string` | The server's name, as an MCP client shows it. Not used with a `Server`. | `"fiber-mcp"` |
| Version | `string` | The server's version. Not used with a `Server`. | `fiber.Version` |
| Transport | `gomcp.StreamableHTTPOptions` | The SDK's options of the transport. `Stateless` turns sessions off. A `SessionTimeout` of zero is five minutes and a negative one keeps an idle session; a `StreamKeepAlive` of zero is 30 seconds and a negative one writes no comment. `PropagateRequestCancellation` is always on for a request without a session. | See below |
| AllowedOrigins | `[]string` | The origins, beside the one a request was sent to, that a request may name in its `Origin` header. An entry may name the subdomains of a host, as `"https://*.example.com"`, and `"*"` allows every origin. | `nil` |
| SessionOwner | `func(fiber.Ctx) string` | Names who a request is from. A session then belongs to the one named for the request that opened it, and anyone else's request in it is refused with 403. | `nil` |

## Default Config

```go
var ConfigDefault = Config{
    Name:    "fiber-mcp",
    Version: fiber.Version,
    Transport: gomcp.StreamableHTTPOptions{
        SessionTimeout:  5 * time.Minute,
        StreamKeepAlive: 30 * time.Second,
    },
}
```
