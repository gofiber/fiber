---
id: mcp
---

# MCP [Beta]

The MCP middleware lets [Model Context Protocol](https://modelcontextprotocol.io) clients, such as AI assistants, list and call the tools of a [Fiber](https://github.com/gofiber/fiber) app. It serves them over MCP's Streamable HTTP transport.

The protocol and the transport come from the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk). This package mounts the SDK's HTTP handler in your app and lets you write tools, resources and prompts as Fiber-style handlers. A tool receives a `fiber.Ctx` for the request that carried the call and the client's arguments decoded into a struct, and it returns its result as a struct.

The handler does not authenticate requests. Register it behind a middleware that does; see [Authentication](#authentication).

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

`Tool` and the other helpers are package-level functions because Go 1.26 does not allow type parameters on methods. `gomcp` is the SDK's package, and this middleware does not re-export its types. `mcp` is this middleware's package.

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

Fiber runs handlers in the order you register them. Register any middleware a tool depends on, such as authentication or one that sets a Local, before the MCP route. The examples below do this. If your app already has the MCP route, put the middleware in front of it.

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

The JSON field tags of `In` define the tool's input schema, and those of `Out` define its output schema, which the client shows to the model. If a client sends arguments that don't match the schema, it gets a failed tool result and the handler never runs. An error the handler returns is sent the same way. MCP reports a failed call in the result, so the HTTP status stays 200. If a tool panics, the client gets a failed tool result that says only that the tool panicked. The panic is logged with its stack trace, as the recover middleware does for a handler.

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

The `fiber.Ctx` a tool receives belongs to the call. The middleware builds it from a copy of the request, made with [`fiber.CopyContext`](../api/fiber.md#copycontext) when the request reaches the MCP handler. It has the request's method, path, headers, IP and Locals, and `c.Context()` returns the values of the request's context.

The copy is needed because the SDK can stream its response while a call is still running, for example when a long call's stream gets keep-alive comments. When that happens, the MCP handler returns and the middleware in front of it carry on with the request's own context while the tool reads its copy.

Because `c` is a copy:

- Anything a tool writes to `c` reaches no response.
- The route's params are not set.
- A Local holds the request's own value. The middleware that stored it may change or release it once the response starts streaming.
- A value a tool stores in a Local is not closed when the tool returns. A request's Locals are closed when the request ends, so close what you store on `c` yourself.
- `c` is valid only until the tool returns. Don't keep it.

A tool's first parameter is the call's context. It is canceled when the client abandons the call, so a long-running tool can stop early:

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

How a client abandons a call depends on its protocol revision; see [Clients with and without sessions](#clients-with-and-without-sessions).

### Resources and prompts

`Resource`, `ResourceTemplate` and `Prompt` register a resource, the resources that match a URI template, and a prompt. Each takes the SDK's own definition type. Their handlers receive the same kind of `fiber.Ctx` as a tool, along with the SDK's request, and return the SDK's result:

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

If such a handler returns an error, the client's request fails with that error. If it panics, the panic is logged with its stack trace and the client is told only that the handler panicked.

### Clients with and without sessions

MCP clients come in two kinds, and every request says which revision of the protocol its client speaks:

- A client on revision `2026-07-28` or later has no session. Each request stands on its own, so any instance of your app can answer it. To abandon a call, the client closes the request.
- A client on an older revision opens a session with its first request and sends the session's ID in the `Mcp-Session-Id` header of later ones. The server keeps the session in memory and can send the client messages on a stream the client holds open. To abandon a call, the client sends a message.

One mount serves both kinds with no configuration. A request on a revision without sessions is answered without one, and a client on an older revision gets a session.

The server closes a session that has received no request for `Transport.SessionTimeout` (five minutes by default), which also ends its stream. If the client later sends a request in that session, it gets a 404 and opens a new session, as the protocol requires. Only POST requests count as activity. A client that only listens on its stream keeps its session alive with pings. A negative value disables the timeout: an idle session stays until the client deletes it, so a client that leaves without deleting its session leaves it behind.

```go
srv := mcp.New(mcp.Config{Transport: gomcp.StreamableHTTPOptions{SessionTimeout: time.Hour}})
```

When a stream has carried nothing for `Transport.StreamKeepAlive` (30 seconds by default), the server writes a comment on it, which clients ignore. This keeps proxies from closing an idle stream. It is also how the server learns that a client has gone, because fasthttp notices a disconnected client only when a write to it fails. Within a few keep-alive intervals, the failed write:

- ends the stream of a session whose client left without deleting it, and
- cancels the context of the tools that a client on a revision without sessions was waiting for.

A response sent in one piece, as with `Transport.JSONResponse`, has no such write, so a disconnected client goes unnoticed until the tool returns. Bound a long tool's work yourself, for example with `context.WithTimeout`.

Sessions live in the memory of one instance. If your load balancer does not send a client's requests to the instance that holds its session, turn sessions off:

```go
srv := mcp.New(mcp.Config{Transport: gomcp.StreamableHTTPOptions{Stateless: true}})
```

A stateless server also answers clients on older revisions without a session. It neither reads nor sets the `Mcp-Session-Id` header, and it answers GET and DELETE with 405. Those clients then have no stream for the server to send messages on. The message such a client sends to abandon a call arrives in a separate request and never reaches the call, so the tool's context is not canceled.

### The SDK's server and options

Set `Config.Server` to a server you built with the SDK when you need options only the SDK has, such as instructions, a logger or a completion handler. `Tool` and the other helpers register on that server. `Config.Transport` holds the SDK's transport options. They are passed to the SDK unchanged, except for the ones described above:

```go
own := gomcp.NewServer(&gomcp.Implementation{Name: "hello-server", Version: "1.0.0"},
    &gomcp.ServerOptions{Instructions: "Greets people."})

srv := mcp.New(mcp.Config{
    Server:    own,
    Transport: gomcp.StreamableHTTPOptions{MaxRequestBodyBytes: 1 << 20},
})
```

`MCP` returns the SDK's server. Use it to register anything this package does not wrap: a tool with the SDK's own definition and result types, a handler for another kind of request, or an SDK middleware. A handler registered this way gets its call's `fiber.Ctx` by passing the context it was given to `FromContext`:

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

An SDK middleware can call `FromContext` too, as long as you add it before the app starts. It gets a context for each request it runs for and may read that context until it returns.

`FromContext` has no context in two cases:

- The call did not arrive through a request to a Fiber app, for example when it came over another transport connected through `MCP`. The helpers answer such a call with `ErrNoContext`.
- The message is a notification. The SDK handles a notification after it has answered the request that carried it.

A panic in a tool registered on the SDK's server is handled like a panic in one registered with `Tool`. See the SDK's documentation for everything else.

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

The handler answers every request that reaches it, so register authentication before the MCP route. A route registered before the authentication middleware serves requests that never pass through it. Any middleware that authenticates a request works, such as `keyauth` or a session middleware. The client then sends its credential with every request.

Authentication alone does not tie a session to a user. Any client that passes authentication and knows a session's `Mcp-Session-Id`, for instance from a log, can send requests in that session and read its stream. To prevent this, set `SessionOwner` to a function that returns who a request is from. A session then belongs to whoever opened it, and a request in it from anyone else is refused with 403:

```go
srv := mcp.New(mcp.Config{
    SessionOwner: func(c fiber.Ctx) string {
        return basicauth.UsernameFromContext(c)
    },
})
```

The SDK has its own bearer authentication, which you mount with the [adaptor](./adaptor.md) middleware. It also ties a session to its user, and it answers a request without a token the way OAuth expects a resource server to.

You write the verifier. It must reject every token it does not know by returning an error that is `auth.ErrInvalidToken`. If it doesn't, anyone with any token gets in.

`auth.ProtectedResourceMetadataHandler` serves the metadata that tells a client where the authorization server is. The answer to a request without a token points to it. Register it before the authentication, because clients read it without a token:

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

Each session holds memory until it is deleted or times out. On an endpoint open to untrusted clients, also register the [limiter](./limiter.md) middleware before the MCP route.

### Requests from a browser

A browser's `Origin` header names the origin of the page a request comes from. A page a user visits must not be able to drive an MCP server that the user's browser can reach, such as one on their machine or network. The handler therefore refuses, with 403, a request whose `Origin` differs from the scheme, host and port the request was sent to. It compares them the way the [csrf](./csrf.md) middleware does. A request without an `Origin` header, which is how clients other than browsers send theirs, is served.

Behind a proxy that terminates TLS, a request from a page loaded over HTTPS reaches the app over HTTP, so the schemes differ. Either enable `TrustProxy` so the app knows the original scheme, or list the origin.

To accept requests from the pages of another origin, list it:

```go
srv := mcp.New(mcp.Config{AllowedOrigins: []string{"https://app.example.com"}})
```

Entries are read the way the [cors](./cors.md) middleware reads its `AllowOrigins`:

- Write an origin as a browser sends it, without the default port of its scheme.
- An entry can cover the subdomains of a host, as in `"https://*.example.com"`.
- An entry can be the origin of an app's own pages, such as `"tauri://localhost"`.
- `"*"` allows every origin.

Before it sends the request itself, a browser sends an OPTIONS request to ask whether the page may. This handler does not answer that request. For pages of another origin, register the [cors](./cors.md) middleware before the MCP route with the same origins.

The SDK also refuses a request that arrived at a loopback address with a `Host` header naming another machine. To list the hosts a server answers to, register the [hostauthorization](./hostauthorization.md) middleware before the MCP route.

## Config

| Property | Type | Description | Default |
| :------- | :--- | :---------- | :------ |
| Server | `*gomcp.Server` | An SDK server for the handler to serve. Set it when you need options only the SDK takes. | A server named `Name` at version `Version` |
| Name | `string` | The server's name, as MCP clients show it. Ignored when `Server` is set. | `"fiber-mcp"` |
| Version | `string` | The server's version. Ignored when `Server` is set. | `fiber.Version` |
| Transport | `gomcp.StreamableHTTPOptions` | The SDK's transport options. `Stateless` turns sessions off. A zero `SessionTimeout` means five minutes, and a negative one keeps idle sessions. A zero `StreamKeepAlive` means 30 seconds, and a negative one writes no keep-alive comments. `PropagateRequestCancellation` is always on for requests on a revision without sessions. | See below |
| AllowedOrigins | `[]string` | Origins a request may name in its `Origin` header, in addition to the origin the request was sent to. An entry can cover the subdomains of a host, as in `"https://*.example.com"`, and `"*"` allows every origin. | `nil` |
| SessionOwner | `func(fiber.Ctx) string` | Returns who a request is from. When set, a session belongs to whoever opened it, and a request in it from anyone else is refused with 403. | `nil` |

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
