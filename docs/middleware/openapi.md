---
id: openapi
---

# OpenAPI

OpenAPI middleware for [Fiber](https://github.com/gofiber/fiber) that generates an OpenAPI specification based on the routes registered in your application.

It supports OpenAPI 3.0.x, 3.1.x and 3.2.x. Set `OpenAPIVersion` to a release
such as `"3.0.3"`, `"3.1.0"` (the default) or `"3.2.0"`; `New` panics on any
other value.

## Signatures

```go
func New(config ...Config) fiber.Handler
func Generate(app *fiber.App, config ...Config) ([]byte, error)
func SchemaOf(v any) map[string]any
func Doc(route any) *RouteDoc
func OperationOf(route *fiber.Route) *Operation
func Typed[Req, Res any](router fiber.Router, method, path string, handler func(c fiber.Ctx, req *Req) (*Res, error), options ...TypedOption) *RouteDoc
func WithStatus(statuses ...int) TypedOption
func WithMiddleware(handlers ...any) TypedOption
func WithProduces(mediaTypes ...string) TypedOption
func WithRequestTransform[Req any](transform func(c fiber.Ctx, req *Req) error) TypedOption
func WithResponseTransform[Res any](transform func(c fiber.Ctx, res *Res) error) TypedOption
func ProblemErrorHandler(c fiber.Ctx, err error) error
func RegisterHandlerDocs(docs map[string]HandlerDoc)
func HandlerDocOf(name string) (HandlerDoc, bool)
func WithErrors(statuses ...int) TypedOption
func WithStrictBody() TypedOption
func WithStrict() TypedOption
func WithSchemaValidation() TypedOption
func TypedSSE[Req any](router fiber.Router, path string, events map[string]any, handler func(c fiber.Ctx, req *Req, send *SSESender) error, options ...TypedOption) *RouteDoc
func WithSSEConfig(cfg sse.Config) TypedOption
func WithErrorsFrom(errs ...error) TypedOption
func OneOf(models ...any) map[string]any
func AnyOf(models ...any) map[string]any
func AllOf(models ...any) map[string]any
func WithDiscriminator(schema map[string]any, property string, mapping map[string]any) map[string]any
func (l ParamLocation) Normalize() ParamLocation
```

## Examples

### Import

Import the middleware package that is part of the Fiber web framework:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/openapi"
)
```

### Quick start

Register the middleware after your routes. With the default config it serves the
generated specification at `GET /openapi.json` and a Swagger UI page at
`GET /swagger`:

```go
app.Use(openapi.New())
```

Visiting `/swagger` renders the generated document:

![Swagger UI page served by the OpenAPI middleware, listing the documented operations grouped by tag](./img/openapi-swagger-ui.png)

Most of the document exists before a single route is documented: summaries come
from handler names, tags from groups, and responses default to
`application/json`. The helpers below refine those defaults; see
[Behavior and defaults](#behavior-and-defaults) for the rules.

The document is built on the first request and cached. It is rebuilt whenever
the route table changes, so no restart is needed.

### Document metadata

Set top-level information about the API — title, version, contact, license,
servers, tags, external docs and reusable components:

```go
app.Use(openapi.New(openapi.Config{
    Title:          "My API",
    Version:        "1.0.0",
    OpenAPIVersion: "3.1.0", // or "3.0.0", "3.2.0", or a patch release such as "3.1.1"
    Description:    "Example API",
    TermsOfService: "https://example.com/terms",
    Contact:        &openapi.Contact{Name: "API Team", Email: "api@example.com"},
    License:        &openapi.License{Name: "MIT", URL: "https://opensource.org/licenses/MIT"},
    // Servers takes precedence over ServerURL and supports multiple entries.
    Servers: []openapi.Server{
        {URL: "https://prod.example.com", Description: "Production"},
        {URL: "https://staging.example.com", Description: "Staging"},
    },
    // Top-level tag definitions and external documentation.
    Tags:         []openapi.Tag{{Name: "users", Description: "User operations"}},
    ExternalDocs: &openapi.ExternalDocs{Description: "Docs", URL: "https://docs.example.com"},
    // Components holds reusable schema definitions that $ref targets resolve to.
    Components: map[string]any{
        "schemas": map[string]any{
            "User": map[string]any{
                "type": "object",
                "properties": map[string]any{
                    "name":  map[string]any{"type": "string"},
                    "email": map[string]any{"type": "string"},
                },
            },
        },
    },
}))
```

### Authentication (security schemes)

`SecuritySchemes` are emitted under `components.securitySchemes`; `Security` sets
the document-level (default) requirement applied to every operation:

```go
app.Use(openapi.New(openapi.Config{
    SecuritySchemes: map[string]any{
        "apiKey": map[string]any{
            "type": "apiKey",
            "in":   "header",
            "name": "X-API-Key",
        },
        "bearerAuth": map[string]any{
            "type":         "http",
            "scheme":       "bearer",
            "bearerFormat": "JWT",
        },
    },
    Security: []map[string][]string{
        {"bearerAuth": {}},
    },
}))
```

Each scheme becomes an entry in the UI's **Authorize** dialog:

![The Swagger UI Authorize dialog listing an apiKey scheme with its header name and a bearerAuth HTTP scheme](./img/openapi-authorize.png)

### Customize the Swagger UI

Change the spec/UI paths and the CDN asset URLs, and pass extra options to the
`SwaggerUIBundle` call:

```go
app.Use(openapi.New(openapi.Config{
    Path:                       "/spec.json",
    UIPath:                     "/docs",
    SwaggerCSSURL:              "https://cdn.example.com/swagger-ui.css",
    SwaggerBundleURL:           "https://cdn.example.com/swagger-ui-bundle.js",
    SwaggerStandalonePresetURL: "https://cdn.example.com/swagger-ui-standalone-preset.js",
    SwaggerOptions: map[string]any{
        "docExpansion": "list",
        "deepLinking":  true,
    },
}))
```

`SwaggerOptions` is merged into the `SwaggerUIBundle` call, so anything Swagger
UI supports works here. With `"filter": true` and `"docExpansion": "full"`, for
example, the page gains a tag filter box and opens every operation on load:

![Swagger UI with a filter box narrowing the page to the catalog tag, with its operations expanded on load](./img/openapi-swagger-options.png)

The middleware sets `validatorUrl` to `null` unless you set it, because Swagger
UI's validator badge would otherwise send the document's URL to
`validator.swagger.io`. To serve the assets yourself, see
[Offline and air-gapped deployments](#offline-and-air-gapped-deployments).

### Choose the documentation page

`UI` selects the page served at `UIPath`: `openapi.UISwagger` (the default),
`openapi.UIRedoc` or `openapi.UIScalar`. `DisableUI` serves only the document.

```go
app.Use(openapi.New(openapi.Config{UI: openapi.UIScalar}))
```

Redoc and Scalar each load one script from a pinned CDN URL with a Subresource
Integrity hash. Override it with `RedocBundleURL` or `ScalarBundleURL`, and set
the matching `*Integrity` field, as the default hash fits only the default URL.
The `Swagger*` fields apply to Swagger UI only.

Under a strict Content-Security-Policy, both need the CDN in `script-src` and
`'unsafe-inline'` in `style-src`; neither needs an inline script. Redoc also
wants `worker-src blob:`, and still renders without it.

#### OAuth2 redirect page

Swagger UI's authorization code flow opens a popup that must land on a page of
your origin. Set `OAuth2RedirectPath` and the middleware serves that page and
points Swagger UI at it; register the same path as the redirect URI at your
identity provider. The page has one inline script, which a strict policy can
allow with `openapi.OAuth2RedirectScriptCSPSource`. The page is served only
with Swagger UI: `OAuth2RedirectPath` is ignored for Redoc, Scalar or
`DisableUI`.

### Offline and air-gapped deployments

The document is served by the middleware itself, but the UI page loads its
assets from a CDN by default. In an air-gapped network, or under a strict
`Content-Security-Policy`, those requests fail and the page stays blank. Vendor
the assets and point the config at your copies.

1. Download the pinned version:

   ```bash
   mkdir -p public/swagger-ui
   npm pack swagger-ui-dist@5.32.6
   tar -xzf swagger-ui-dist-5.32.6.tgz
   cp package/swagger-ui.css \
      package/swagger-ui-bundle.js \
      package/swagger-ui-standalone-preset.js \
      public/swagger-ui/
   ```

2. Serve the files and set all three URLs:

   ```go
   //go:embed public/swagger-ui
   var swaggerAssets embed.FS

   func main() {
       assets, err := fs.Sub(swaggerAssets, "public/swagger-ui")
       if err != nil {
           log.Fatal(err)
       }

       app := fiber.New()
       app.Use("/swagger-ui", static.New("", static.Config{FS: assets}))
       app.Use(openapi.New(openapi.Config{
           SwaggerCSSURL:              "/swagger-ui/swagger-ui.css",
           SwaggerBundleURL:           "/swagger-ui/swagger-ui-bundle.js",
           SwaggerStandalonePresetURL: "/swagger-ui/swagger-ui-standalone-preset.js",
       }))
       log.Fatal(app.Listen(":3000"))
   }
   ```

3. Check that the page references nothing external. This should print nothing:

   ```bash
   curl -s http://localhost:3000/swagger | grep -o 'https\?://[^"]*'
   ```

:::caution Override all three
An empty URL means "use the default", not "disable". Any of the three fields you
leave unset still points at the CDN.
:::

For Redoc or Scalar, vendor the one script and set `RedocBundleURL` or
`ScalarBundleURL` the same way.

#### Content-Security-Policy and integrity

- **Inline script**: the Swagger UI page has one inline script, identical on
  every page. Allow it by hash with `openapi.UIScriptCSPSource` instead of
  `'unsafe-inline'`:

  ```go
  c.Set(fiber.HeaderContentSecurityPolicy,
      "script-src 'self' https://unpkg.com "+openapi.UIScriptCSPSource)
  ```

- **Subresource Integrity**: the default URLs carry an `integrity` hash, so a
  browser refuses a file the CDN changed. A URL you override gets no hash
  unless you set the matching `*Integrity` field.
- **Cross-origin assets**: a tag with an `integrity` value also carries
  `crossorigin="anonymous"`, so assets on another origin must send
  `Access-Control-Allow-Origin`.

### Domain routers

The middleware works with [`Domain`](../api/app.md#domain) routers. Register it on a
host and the document and the Swagger UI page answer only for that host, and for
any port on it:

```go
api := app.Domain("api.example.com")
openapi.Doc(api.Get("/pets", listPets)).Summary("List pets")
api.Use(openapi.New())                  // /openapi.json and /swagger on api.example.com only
api.Use("/docs", openapi.New())         // or under a prefix: /docs/openapi.json
api.Group("/v1").Use(openapi.New())     // or in a group of the domain router
api.RouteChain("/openapi.json").Get(openapi.New())
```

A host pattern with parameters, such as `:tenant.example.com`, works the same
way, and each registration has its own `Config`.

Every document describes the whole application, whatever host it is fetched
from; use `Filter` to narrow it. Routes of a domain router carry an
operation-level `servers` entry naming their host, so **Try it out** requests go
to the right place. The documentation helpers, recognized middleware and
`Hidden` work on domain routers as they do on the app.

OpenAPI allows one operation per path and method. When several hosts register
the same one, the document describes the first registration and lists every
host in its `servers`.

### Document a route

Wrap a route's registration in `openapi.Doc` and chain the documentation helpers
on the `*openapi.RouteDoc` it returns. `Doc` takes the result of any
registration — `app.Get(...)`, `group.Post(...)`, `app.Domain(...).Put(...)` or
`app.RouteChain(...).Get(...)` — and panics on any other value. Passed a `Group`
itself, it documents that group's latest registration; passed the `App`, the
app's latest registration through any router, a group's included. Every
helper returns the same `*RouteDoc`, so they chain:

```go
openapi.Doc(app.Get("/users/:id", getUser)).
    Summary("Get a user").
    Returns(fiber.StatusOK, User{})
```

Since `Doc` returns its own builder, the chain cannot go on with `Name` or
another registration after a helper. Name the route before wrapping it:

```go
openapi.Doc(app.Get("/users/:id", getUser).Name("getUser")).Summary("Get a user")
```

The shortest way to document a route is to hand it the Go types it already
binds. `Accepts` documents the request body, `Returns` a response and `Params`
the parameters of one location, each from a struct:

```go
type CreateUser struct {
    Name  string `json:"name" validate:"required,min=3"`
    Email string `json:"email" validate:"required,email"`
}

type User struct {
    ID    int    `json:"id"`
    Name  string `json:"name"`
    Email string `json:"email"`
}

type ListFilter struct {
    Page    int `query:"page" validate:"gte=1" openapi:"description:Page number"`
    PerPage int `query:"per_page" validate:"lte=100"`
}

openapi.Doc(app.Post("/users", createUser)).
    Accepts(CreateUser{}).
    Returns(fiber.StatusCreated, User{})

openapi.Doc(app.Get("/users", listUsers)).
    Params(openapi.ParamInQuery, ListFilter{}).
    Returns(fiber.StatusOK, []User{})
```

What the model gives you:

- **Components**: a named struct is emitted once under `components.schemas` and
  referenced with `$ref`, nested structs included. An anonymous struct is
  inlined. Of two types sharing a name, the second is package-qualified
  (`billing.User`).
- **Constraints**: `validate` tags become schema constraints; see
  [Validate rules](#validate-rules).
- **Parameters**: `Params` reads the same `query`, `header`, `cookie` and `uri`
  tags that `Bind` does, and skips fields tagged for another location. An
  untagged field is documented under its Go name, as `Bind` matches it by that
  name; `Typed` documents tagged fields only (see
  [Typed routes](#typed-routes)). A field is required when a `validate` rule or
  the `required` option of its tag (`query:"page,required"`) makes `Bind` reject
  a request without it. An explicit `Parameter` of the same name overrides the
  model. `Params` panics on a model that is not a struct, and on the
  `querystring` location.
- **Media types**: `DefaultConsumes` and `DefaultProduces` unless passed
  explicitly. Form media types read `form` tags and XML ones `xml` tags; a
  struct used for several gets one component each (`_form`, `_xml`).
- **Nullability**: pointer fields are nullable, spelled for the document's
  version. Slice and map fields are not, though a nil one marshals as `null`;
  see [Supported types](#supported-types).

:::caution Maps are raw schemas
A `map[string]any` passed where a schema is expected is used as the schema
itself, not reflected: `Returns(201, map[string]any{"id": 1})` publishes
`{"id": 1}`, which is not a valid schema. Pass a struct or a real schema map.
:::

Any helper that takes a schema accepts a Go value in its place, so
`Parameter("filter", openapi.ParamInQuery, false, ListFilter{}, "")` works too.
The location argument of `Parameter`, `ParameterWithExample` and `Params` is an
`openapi.ParamLocation`: `ParamInPath`, `ParamInQuery`, `ParamInHeader`,
`ParamInCookie` or, for `Parameter`, `ParameterWithExample` and `AddParameter`
only, `ParamInQuerystring` (3.2); `Params` panics on it. A constant such as
`"query"` converts on its own, but a plain `string` variable needs
`openapi.ParamLocation(s)`; `ParamLocation.Normalize` returns the lowercase,
trimmed form the helpers compare. For full
control, `Summary`, `Description`, `RequestBody`, `Parameter`, `Response`,
`Tags`, `Deprecated`, `Produces` and `Consumes` remain, and the `*WithExample`
helpers attach schemas and examples (including `$ref`) explicitly:

```go
openapi.Doc(app.Post("/users", createUser)).
    Summary("Create user").
    Description("Creates a new user").
    RequestBodyWithExample(
        "User payload", true,
        nil, "#/components/schemas/User",
        nil, // example: Examples wins when both are set
        map[string]any{"sample": map[string]any{"name": "bob"}},
        fiber.MIMEApplicationJSON,
    ).
    ParameterWithExample(
        "trace-id", "header", true, nil, "",
        "Tracing identifier", "abc-123", nil,
    ).
    ResponseWithExample(
        fiber.StatusCreated, "Created",
        nil, "#/components/schemas/User",
        nil,
        map[string]any{"sample": map[string]any{"name": "alice"}},
        fiber.MIMEApplicationJSON,
    ).
    Tags("users", "admin").
    Produces(fiber.MIMEApplicationJSON)
```

Every entry of an `examples` map must be an Example Object in the document. An
entry that already is one (`summary`, `description`, `value`, `externalValue` or a
`$ref`) is used as it is; any other value, such as `{"name": "bob"}` above, is
wrapped as the `value` of one. A helper given both an `example` and an
`examples` map writes only `examples`, as OpenAPI allows one of the two.

Expanding a similar operation in the UI, one that also documents a `Location`
header with [`ResponseHeader`](#response-headers), shows where each helper
lands:

![An expanded operation in Swagger UI showing the request body example, the response schema and the documented Location response header](./img/openapi-operation-detail.png)

### Per-operation security

Attach security requirements to a single operation. Multiple requirements are
combined with OR, and a route that sets its own requirements is not given any
inferred from the middleware on its path:

```go
openapi.Doc(app.Get("/users", listUsers)).
    Security(map[string][]string{"bearerAuth": {}})
```

Two spellings document a route that is open to everyone, and they differ.
`Security()` with no argument writes `security: []`: the route needs no
authentication, whatever the document-level default or the middleware chain
suggests. An empty requirement, `Security(map[string][]string{})`, writes
`security: [{}]`, which makes authentication optional: a caller may or may not
present credentials.

```go
// Behind a keyauth middleware that skips this route, and public.
openapi.Doc(app.Get("/health", health)).Security()
```

### Advanced parameters

`AddParameter` takes a full `openapi.RouteParameter`, exposing the serialization
fields (`Deprecated`, `Style`, `Explode`, `AllowEmptyValue`, `AllowReserved`) that
the simpler `Parameter`/`ParameterWithExample` helpers do not:

```go
explode := false
openapi.Doc(app.Get("/items", listItems)).
    AddParameter(openapi.RouteParameter{
        Name:    "ids",
        In:      "query",
        Style:   "form",
        Explode: &explode,
        Schema:  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
    })
```

`Style` must be one OpenAPI allows for the location: `matrix`, `label` or `simple`
for `path`; `form`, `spaceDelimited`, `pipeDelimited` or `deepObject` for
`query`; `simple` for `header`; `form` or `cookie` for `cookie`; and none for
`querystring`, which its `Content` describes. Another one panics, in
`AddParameter` and in the parameters of `Defaults`, `PathItems` and
`Middleware`. The `cookie` style is new in OpenAPI 3.2: an older document
leaves it out, so the parameter has `form`, the default there, which explodes
by default as `cookie` does.

### Path parameter constraints

Path parameters are derived from the route pattern, and a
[route constraint](../guide/routing.md#constraints) narrows the generated schema
automatically — no `AddParameter` call needed:

```go
app.Get("/users/:id<int>", getUser)                  // {"type": "integer"}
app.Get("/orders/:ref<guid>", getOrder)              // {"type": "string", "format": "uuid"}
app.Get("/pages/:n<range(1,10)>", getPage)           // {"type": "integer", "minimum": 1, "maximum": 10}
```

| Constraint | Generated schema |
| --- | --- |
| `int` | `{"type": "integer"}` |
| `bool` | `{"type": "boolean"}` |
| `float` | `{"type": "number"}` |
| `alpha` | `{"type": "string"}` |
| `guid` | `{"type": "string", "format": "uuid"}` |
| `datetime(layout)` | `{"type": "string"}`, plus `format` for the `date`, `time` and `date-time` layouts |
| `regex(p)` | `{"type": "string", "pattern": "p"}`, published as written and checked by clients against one path segment; a pattern containing `/` is left out, as no segment can match it, and so is one using Go-only syntax with no ECMA-262 equivalent (inline flags such as `(?i)`, `(?P<name>…)`, `\A`, `\z`, `\Q…\E`, `\pL`, script names such as `\p{Greek}`, POSIX classes) |
| `minLen(n)` / `maxLen(n)` / `len(n)` / `betweenLen(a,b)` | `{"type": "string"}` with `minLength` / `maxLength`; a negative lower bound restricts nothing and is left out, and a negative upper bound, which no value meets, becomes `"not": {}` |
| `min(n)` / `max(n)` / `range(a,b)` | `{"type": "integer"}` with `minimum` / `maximum` |

The UI renders the derived schema:

![An operation in Swagger UI whose path parameter is typed as string with uuid format, derived from a guid route constraint](./img/openapi-path-constraints.png)

Chained constraints (`:id<int;min(5)>`) are merged, and a custom constraint
leaves `{"type": "string"}`. The router enforces every bound of a chain, so the
strongest one is documented whatever the order: the largest lower bound and the
smallest upper bound (`min(1);min(9)` documents `"minimum": 9`). An explicit
`AddParameter` schema for the same name wins, even a plain `{"type": "string"}`;
leaving `Schema` out keeps the derived one.

The length constraints count bytes at runtime, while `minLength`/`maxLength`
count characters, so the bound is approximate for non-ASCII values.

### Response headers

`ResponseHeader(status, name, description, schema)` documents a response header
for a given status code, creating the response entry if it does not exist yet:

```go
openapi.Doc(app.Post("/users", createUser)).
    Response(fiber.StatusCreated, "Created", fiber.MIMEApplicationJSON).
    ResponseHeader(fiber.StatusCreated, "Location", "URL of the created user", map[string]any{"type": "string"})
```

### Error responses

`Errors` documents the error responses of a route by status, and `ErrorsFrom` the
ones it answers with when it returns the given errors. Both use the error media
type and schema of the config (`ErrorProduces` and `ErrorSchema`, or the
`Problem` of [`ProblemDetails`](#problem-details-rfc-9457)), so they match what
the app's error handler writes:

```go
var ErrUserNotFound = fiber.NewError(fiber.StatusNotFound, "No user has this ID")

openapi.Doc(app.Get("/users/:id", getUser)).
    Returns(fiber.StatusOK, User{}).
    Errors(fiber.StatusForbidden).   // described as "Forbidden"
    ErrorsFrom(ErrUserNotFound)      // a 404 described as "No user has this ID"
```

What an error documents:

- an `openapi.ErrorDocProvider` (`ErrorDocs() []openapi.ErrorDoc`), the statuses
  and descriptions it lists, for a domain error that stands for several
  statuses or one the error handler answers with a status it does not carry;
- an `*openapi.ProblemError`, its status and title;
- a `*fiber.Error`, its code and its message (none when the message is the
  status text);
- a validator's error (`validator.ValidationErrors`, as a `StructValidator`
  returns it), the validation failure: a `400` with `ProblemDetails`, whose
  `ProblemErrorHandler` answers it so, and a `500` without, as the default error
  handler answers it;
- any other error, a `500`, which is how an error handler answers it; its
  message is internal and is not written.

Several descriptions of one status are joined with semicolons. A response the route
documents itself for a status wins, and recognized middleware still adds its
headers, such as `WWW-Authenticate` on a `401`. Unlike `Response`, they keep the
default `200` of a route that declares no other response. Both panic on a status
outside 400–599, and `ErrorsFrom` on a nil error.

### Response links

`ResponseLink(status, name, link)` documents an OpenAPI link for a response:

```go
openapi.Doc(app.Post("/users", createUser)).
    Response(fiber.StatusCreated, "Created", fiber.MIMEApplicationJSON).
    ResponseLink(fiber.StatusCreated, "getUserById", map[string]any{
        "operationId": "getUsersId",
        "parameters":  map[string]any{"id": "$response.body#/id"},
    })
```

### The `default` response

A status of `0` addresses the OpenAPI `default` response — the one that applies
to any status code not listed explicitly. The response helpers accept it; the
error helpers (`Errors`, `WithErrors`) take a status from 400 to 599 only:

```go
openapi.Doc(app.Get("/users", listUsers)).
    Response(fiber.StatusOK, "OK", fiber.MIMEApplicationJSON).
    ResponseWithExample(
        0, "Unexpected error",
        nil, "#/components/schemas/Error", nil, nil,
        fiber.MIMEApplicationJSON,
    ).
    ResponseHeader(0, "X-Request-Id", "Correlation id", map[string]any{"type": "string"})
```

An empty description keeps the one an earlier call set, or else uses the status
text (`"OK"`, `"Not Found"`, or `"Default response"` for `0`). A later call for
the same status keeps its headers and links, and replaces its body only when it
documents a new schema or example.

### Per-media-type content

`RequestBodyContent` and `ResponseContent` accept a map of media type to
`openapi.RouteMediaType`, so each content type can carry a different schema, example
and `encoding`:

```go
openapi.Doc(app.Post("/users", createUser)).
    RequestBodyContent("User payload", true, map[string]openapi.RouteMediaType{
        fiber.MIMEApplicationJSON: {Schema: openapi.SchemaOf(User{})},
        fiber.MIMEApplicationXML:  {SchemaRef: "#/components/schemas/User"},
    }).
    ResponseContent(fiber.StatusCreated, "Created", map[string]openapi.RouteMediaType{
        fiber.MIMEApplicationJSON: {Schema: openapi.SchemaOf(User{})},
    })
```

The UI offers one entry per media type:

![A request body in Swagger UI with application/xml selected, showing an XML example distinct from the JSON one](./img/openapi-media-types.png)

:::note XML examples
Give an XML schema an [XML Object](https://spec.openapis.org/oas/v3.1.0#xml-object)
(`"xml": map[string]any{"name": "invoice"}`) naming the root element. Without it
Swagger UI has no element name to build from and renders a placeholder comment
instead of an example.
:::

`RouteParameter.Content` does the same for a parameter whose value is not a plain
scalar — for example a JSON-encoded query parameter. A Parameter Object carries
either `schema` or `content` and never both, so setting `Content` discards any
`Schema`/`SchemaRef` on the same parameter:

```go
openapi.Doc(app.Get("/users", listUsers)).
    AddParameter(openapi.RouteParameter{
        Name: "filter",
        In:   "query",
        Content: map[string]openapi.RouteMediaType{
            fiber.MIMEApplicationJSON: {Schema: openapi.SchemaOf(Filter{})},
        },
    })
```

### Operation external docs & extensions

`OperationExternalDocs` sets the operation's `externalDocs` and panics on an
empty URL, which the External Documentation Object requires, and
`OperationExtension` shallow-merges any other operation-object fields (usually
`x-*` extensions) without clobbering generated keys: a key the generator already
wrote, such as the `servers` of a `Domain` route, wins. Use `OperationServer`
and `Callback` (below) for servers and callbacks:

```go
openapi.Doc(app.Get("/users", listUsers)).
    OperationExternalDocs("More info", "https://docs.example.com/list-users").
    OperationExtension(map[string]any{
        "x-rate-limit-tier": "standard",
    })
```

### Typed routes

Handlers are plain functions, so the middleware cannot read the types a handler
works with. `openapi.Typed` registers a route from them instead: the handler
takes its request as a struct, returns its response as a struct, and the route is
documented from the two types.

```go
type UpdateUser struct {
    ID     int    `uri:"id"`
    Expand string `query:"expand"`
    Token  string `header:"X-Token"`
    Name   string `json:"name" validate:"required"` // a body field
}

openapi.Typed(app, fiber.MethodPut, "/users/:id", func(c fiber.Ctx, req *UpdateUser) (*User, error) {
    return updateUser(req)
}).Summary("Update a user")
```

The route documents the fields tagged `uri`, `query`, `header` and `cookie` as
parameters, the others as the request body, and `*User` as the success
response. A `GET`, `HEAD`, `TRACE`, `OPTIONS` or `CONNECT` route never binds or
documents a body, whatever `DocumentGetBodies` says. The body is
documented as JSON, or as a form or XML body when only `form` or `xml` tags
bind it (a field tagged `json:"-" form:"name"` is a form field).

- **Binding**: each field is filled only from the source it is tagged for.
  Unlike `c.Bind().All`, a field is never matched by its Go name in another
  source, so a client cannot set a body field such as `IsAdmin` with a header,
  a cookie or a query parameter. Each source is decoded with only its own
  fields, so a key named after a field of another source, such as `ID` in the
  JSON body for a `uri:"id"` field, is ignored rather than rejected. That holds
  inside nested values too: a parameter-only field of a nested struct is left
  out of the type the body decodes into, and where the type is kept (one with
  its own `UnmarshalJSON`, one a recursive type reaches again, or one that
  embeds an unexported struct) the field is cleared after decoding, including a
  field such an embedded struct promotes. A request
  that does not bind or validate gets a `400`, except where the binder returns a
  `*fiber.Error` of its own, such as the `422` for a body whose `Content-Type`
  it cannot decode.
- **Response**: written as JSON with the status from `WithStatus` (`200` by
  default, or one the response picks, see [Statuses](#statuses)), or as a media
  type `WithProduces` negotiates (see below). `Empty` as
  the response type answers with no body (`204` by default).
- **Options**: `WithMiddleware` runs handlers before the typed one. `Typed`
  returns the route's `*RouteDoc`, so `Summary`, `Tags` and the other helpers
  chain on it.

#### Statuses

`WithStatus` lists the statuses a typed route answers with, each documented with
the response type; the first is the default. A response type that implements
`openapi.StatusCoder` picks one per request, returning `0` for the default:

```go
type UserResult struct {
    User
    created bool
}

func (r *UserResult) StatusCode() int {
    if r.created {
        return fiber.StatusCreated
    }
    return 0 // the default, 200
}

openapi.Typed(app, fiber.MethodPut, "/users/:id", upsertUser,
    openapi.WithStatus(fiber.StatusOK, fiber.StatusCreated))
```

A status without a body (`1xx`, `204`, `205`, `304`) is answered without one. A
status `WithStatus` does not list is sent all the same but is not documented, and
one outside 100–599 makes the route answer `500`. Several `WithStatus` options
add up, the first status of the first one being the default. `Typed` panics on a
listed status outside 100–599, or on `WithStatus()` with none.

#### Response media types

`WithProduces` lists the media types a typed route answers with, in order of
preference, and documents the response under each (an XML one from the `xml`
tags, as a `_xml` component):

```go
openapi.Typed(app, fiber.MethodGet, "/users/:id", getUser,
    openapi.WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
```

With more than one, the route picks the first the `Accept` header accepts (the
first listed when there is none) and sets `Vary: Accept`. When `Accept` accepts
none, it answers `406 Not Acceptable` before the request is bound or the handler
runs, so an unacceptable `POST` changes nothing; the `406` is documented with the
error media type and schema. A route with one media type ignores `Accept`, as
before, and an `Empty` response negotiates nothing.

| Format | Media types | Encoder |
|:-------|:------------|:--------|
| JSON | `application/json`, any `+json` type | `JSONEncoder` |
| XML | `application/xml`, `text/xml`, any `+xml` type | `XMLEncoder` |
| CBOR | `application/cbor`, any `+cbor` type | `CBOREncoder`, which must be configured |
| MessagePack | `application/msgpack`, `application/vnd.msgpack`, `application/x-msgpack` | `MsgPackEncoder`, which must be configured |

The `Content-Type` is the media type as listed, except that plain
`application/json` and `application/xml` get `; charset=utf-8`. `Typed` panics
on any other media type, on one listed twice, and on XML for a response that is
not a struct, since a slice or a map has no root element. That check looks at
the response type alone: a struct with a field `encoding/xml` cannot write, such
as a map, passes it, and its XML answer fails when it is encoded, after the
handler ran, as a `500`.

#### Strict bodies

`WithStrictBody` makes a typed route reject a JSON body that has a field its
request type does not have, nested structs included, or data after the JSON
value. It answers `400` (with the field under `errors`, see
[Validation errors](#validation-errors)), and documents its body schemas with
`additionalProperties: false`, so clients and the server agree:

```go
openapi.Typed(app, fiber.MethodPost, "/users", createUser, openapi.WithStrictBody())
```

- The body is decoded with `encoding/json` and `DisallowUnknownFields`, not the
  app's `JSONDecoder`. A body that is not JSON (a `+json` type counts) is
  answered with `415`, so a client cannot skip the check by sending a form.
- A key named after a parameter field, such as `ID` for a `uri:"id"` field, is an
  unknown field: a lenient typed route ignores it, a strict one rejects it.
- The schemas get their own components (`User_strict`, or
  `CreateUser_request_strict` for a body that leaves out parameter fields), so
  the same types elsewhere are documented as before. A type with its own
  `UnmarshalJSON` decodes its own fields and a type with a schema of its own
  (`SchemaProvider`, `TypeSchemas`) describes itself, so neither is marked, nor
  are the models a custom schema names, where `allOf` would make a strict schema
  reject the fields of its other parts.
- The route documents a `400` and a `415`, with or without a `StructValidator`.

`Typed` panics when the route has no JSON body: a `GET`, `HEAD`, `TRACE`,
`OPTIONS` or `CONNECT` route, a request type without body fields, or one bound
from a form or XML.

`WithStrict` goes further: it also rejects a query parameter the request type
declares no field for, answering `400` with each one under `errors`, and makes
the body strict as `WithStrictBody` does when the route has a JSON body. It needs
no body, so it suits a `GET` route:

```go
openapi.Typed(app, fiber.MethodGet, "/users", listUsers, openapi.WithStrict())
// GET /users?page=2&admin=1 → 400: "admin" is not a parameter of the route
```

Query names match as the binder matches them: case-insensitively, and by the
name before a `[` or a `.`, so `ids[]=1` and `filter[name]=x` reach the fields
`ids` and `filter`. Keys are read with the binder's bracket rules, so an empty
`[]` is dropped (`limit[]=2` and `li[]mit=2` are `limit=2`), a key whose
brackets do not match (`limit[=2`) is rejected as unknown, and what follows the
name must suit
its field: a nested key (`filter[name]`, `filter.name`, `items[0]`) only a map,
a struct or a list of them; `q.typo` for a plain string is rejected, as the
binder would ignore it.
The route documents the `400`. Only the request type's
fields count: a query parameter the route's documentation gets elsewhere
(`AddParameter`, `Defaults`, `PathItems`, or a `keyauth` key read from the query)
is rejected all the same.

#### Schema validation

`WithSchemaValidation` makes a typed route validate each request against the
schemas it documents, so the document and what the route accepts cannot drift
apart, with no `StructValidator` needed:

```go
openapi.Typed(app, fiber.MethodPost, "/orders/:id", createOrder, openapi.WithSchemaValidation())
```

Before the request is bound, the value of each parameter the request type
declares and a JSON body are checked against their schemas, and every failure is
listed under `errors` of a `400` (see [Validation errors](#validation-errors)),
up to 32 of them, without the values:

```json
{"errors": [
  {"field": "page", "in": "query", "rule": "maximum", "param": "100", "detail": "must be at most 100"},
  {"field": "items[0].sku", "in": "body", "rule": "required", "detail": "is required"},
  {"field": "address.zip2", "in": "body", "rule": "unknown", "detail": "is not a known field"}
]}
```

- **Same schemas.** They are built when the route is registered, with the
  reflection that documents it, in the JSON Schema dialect of OpenAPI 3.1, which
  has every keyword the middleware generates. A document of another version
  describes the same rules, but a 3.0 document leaves out the conditional
  `required_*` rules, which validation still enforces.
- **The schema is the contract.** It is stricter than the `validate` tags in
  places: a field without `omitempty` is required, `null` is rejected for a
  field that is not a pointer, and `""` breaks a `format`. It is weaker in
  others: a rule the reflection does not map (see
  [Validate rules](#validate-rules)) is not checked; keep a `StructValidator`
  for those. A read-only property must not be sent, and is never required.
- **Keywords.** `type`, `enum`, `const`, the numeric bounds and `multipleOf`, the
  string lengths, `pattern`, the `date-time`, `date`, `time`, `email`, `uuid`,
  `uri`, `uri-reference`, `ipv4`, `ipv6`, `hostname`, `byte`, `int32` and `int64`
  formats, the array and object keywords, `required`, `additionalProperties`
  (an unknown field is reported as `unknown`, as `WithStrictBody` reports it),
  `allOf`, `anyOf`, `oneOf`, `not` and `if`/`then`/`else`. Another keyword or
  format is ignored. Numbers are compared exactly from their decimal digits and
  exponent, without expanding them, so `1e1000000` costs no more than `1`; a
  number whose exponent has more than 15 digits is rejected, unless it is zero
  (`0e1000000000000000` is `0`).
- **Parameters** are read as the binder reads them: a query name
  case-insensitively and with `ids[]` for `ids`, and from the spelling of the
  name that appears last in the request where several do (`?page=1&Page=2&page=3`
  reads `2`); a list from repeated values and
  at commas; a boolean as `strconv.ParseBool` reads it. A parameter sent with an
  empty value (`?page=`) is present, so it must match its schema. The headers the
  document leaves out (`Accept`, `Content-Type`, `Authorization`) are not checked.
- **The body** is matched by its exact keys, unlike `encoding/json`, which also
  binds a key that differs only in case. A body of another media type is
  answered with `415`, so a client cannot skip the check by sending a form.
- **Lists** are split at commas as the binder splits them: always for items that
  are not strings, and for strings when `EnableSplittingOnParsers` is set.
- **Order.** Validation sees the request as it was sent: it runs before binding
  and before a [transform](#transforms), so a trim there does not help a
  `minLength`. Binding, the transforms and a `StructValidator` still run after it.
- **What it does not see**: what is added to the route's documentation after
  `Typed` returns (`AddParameter`, `Accepts`, `RequestBody*`), the parameters of
  `Defaults`, `PathItems` or recognized middleware, and `Config.TypeSchemas`,
  which the route cannot read when it is registered (a `SchemaProvider` on the
  type is seen). An object parameter, such as a map the binder fills from
  `filter[name]` keys, is not validated.
- **Depth.** A value nested deeper than any schema of the middleware nests, as
  through a recursive type, is rejected rather than accepted unchecked.

The route documents its `400`, and a `415` when it has a JSON body, whose media
type is documented as `application/json` whatever `DefaultConsumes` says. `Typed`
panics on a route whose body is bound from a form or XML, on a pattern Go's
`regexp` package cannot compile, and on a numeric bound (`minimum`, `maximum`,
their exclusive forms, `multipleOf`) the checker cannot hold exactly, such as a
`json.Number` whose exponent has more than 15 digits. `TypedSSE` takes it too, for the stream's
request.

#### Error responses of a typed route

`WithErrors` and `WithErrorsFrom` document error responses of a typed route, as
[`Errors` and `ErrorsFrom`](#error-responses) do:

```go
openapi.Typed(app, fiber.MethodGet, "/users/:id", getUser,
    openapi.WithErrors(fiber.StatusForbidden),
    openapi.WithErrorsFrom(ErrUserNotFound, ErrUserSuspended))
```

#### Transforms

A request type that implements `openapi.RequestTransformer` is changed once it is
bound and before it is validated, and a response type that implements
`openapi.ResponseTransformer` before it is encoded:

```go
func (u *CreateUser) TransformRequest(c fiber.Ctx) error {
    u.Email = strings.ToLower(strings.TrimSpace(u.Email))
    return nil
}

func (u *User) TransformResponse(c fiber.Ctx) error {
    u.Email = mask(u.Email)
    return nil
}
```

`WithRequestTransform` and `WithResponseTransform` add a transform for one route,
which runs after the type's own:

```go
openapi.Typed(app, fiber.MethodPost, "/users", createUser,
    openapi.WithRequestTransform(func(c fiber.Ctx, req *CreateUser) error {
        req.Tenant = fiber.Locals[string](c, "tenant")
        return nil
    }))
```

The order is: bind, the type's `TransformRequest`, the route's request transform,
validation, the handler, the type's `TransformResponse`, the route's response
transform, encoding. A response the handler returns as `nil` is not transformed.
A transform's error is returned as it is, so return a `*fiber.Error` or an
`*openapi.ProblemError` to choose the status; any other error reaches the app's
error handler as a `500`. `Typed` panics when an option's transform is for
another type than the route's.

A struct used as a request body leaves out its parameter-only fields. If that
makes it differ from the same type used as a response, the body gets its own
component with a `_request` suffix, and so does every struct that holds it,
since its reference changes too. Which fields count as parameter-only depends on
the body's media type: a field tagged `json:"value" query:"v"` is part of a JSON
body but a parameter for a form or XML body.

### Typed event streams

`openapi.TypedSSE` registers a `GET` route that streams Server-Sent Events with
the [`sse` middleware](./sse.md), and documents its events. `events` maps each
event name to a value of the type of its data, and the handler sends values
through an `*openapi.SSESender`, which names each event by the type of its data:

```go
openapi.TypedSSE(app, "/orders/:id/events", map[string]any{
    "status":  OrderStatus{},
    "shipped": Shipment{},
}, func(c fiber.Ctx, req *OrderRef, send *openapi.SSESender) error {
    if err := send.Send(OrderStatus{State: "packed"}); err != nil { // event: status
        return err
    }
    return send.SendWithID("7", Shipment{Carrier: "post"})       // id: 7, event: shipped
})
```

- The request (`*OrderRef`) is bound, transformed and validated before the stream
  starts, as on a [typed route](#typed-routes), so a bad request is answered with
  a `400` rather than a stream; `WithStrict` rejects undeclared query parameters.
- `Send` writes strings, byte slices and `json.RawMessage` as they are and other
  values as JSON, so a `[]byte` event is documented as a string and a
  `json.RawMessage` one with an empty schema. A pointer to one of those, at any
  depth, is sent as the value it points to; other data is encoded as given, so a
  `MarshalJSON` on a pointer receiver applies. A nil pointer returns
  `openapi.ErrNilEventData`, and an event type that is a pointer to itself panics. It
  returns `openapi.ErrUnknownEvent` for data of a type no event has, and the
  stream's error once the stream has ended, such as when the client went away.
- The status and headers are sent when the stream opens, before the handler
  runs, so an error the handler returns cannot become an HTTP error: the
  stream's `OnClose` receives it. `WithErrors` document the answers given
  before the stream opens.
  `Stream()` returns the `*sse.Stream`, for comments, the retry delay,
  `LastEventID` and the stream's context.
- `WithSSEConfig(sse.Config{...})` sets the stream's retry delay, heartbeat,
  write timeout, `OnClose` and the rest; `TypedSSE` sets its `Handler`.
- The `200` is documented as `text/event-stream` whose items are one of the
  events: an object with the event name (`event`, an `enum` of one), the schema
  of its data (`data`, a component for a struct), `id` and `retry`. OpenAPI 3.2
  writes it as `itemSchema`, earlier versions as an array of those items, as for
  any [streaming response](#streaming-responses-openapi-32). One event needs no
  `oneOf`.

`TypedSSE` takes `WithMiddleware`, `WithStrict`, `WithRequestTransform`,
`WithErrors` and `WithErrorsFrom`. It panics on `WithStatus`, `WithProduces`,
`WithResponseTransform` or `WithStrictBody`, which shape a response or a body,
on no events, on an empty event name, one with a line break or one with
surrounding spaces (which the stream would trim), on a nil value,
and on two events of the same type, as a sent value could not name its event.

### Problem details (RFC 9457)

`openapi.ProblemErrorHandler` is an error handler that answers every error with
an [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem details document
(`application/problem+json`), and `ProblemDetails` documents the error responses
with its schema. Set both, as the document cannot see which handler the app uses:

```go
app := fiber.New(fiber.Config{ErrorHandler: openapi.ProblemErrorHandler})
app.Use(openapi.New(openapi.Config{ProblemDetails: true}))
```

`ProblemDetails` makes an unset `ErrorSchema` `openapi.Problem{}` (the `Problem`
component) and an unset `ErrorProduces` `application/problem+json`, even with
`DisableDefaultMediaTypes`; an explicit `ErrorSchema` or `ErrorProduces` wins.

The handler writes:

- for a request that failed validation, a `400` that lists each field under
  `errors` (see below);
- for an `*openapi.ProblemError`, its `Problem`, with an unset `title` filled in
  from the status;
- for a `*fiber.Error`, its code as the `status`, the status text as the
  `title`, and its message as the `detail` when it says more than the title
  (`{"title":"Bad Request","status":400,"detail":"Bad request: …"}`);
- for any other error, a `500` without a `detail`, as the message may hold
  internal details.

A status outside 100–599 is answered as `500`, and the `status` member always
equals the status sent. A handler sets the problem type, the detail or extension
members by returning a `ProblemError`:

```go
return &openapi.ProblemError{Problem: openapi.Problem{
    Type:       "https://example.com/problems/out-of-stock",
    Status:     fiber.StatusConflict,
    Detail:     "Item 7 is out of stock",
    Extensions: map[string]any{"item": 7},
}}
```

`Extensions` are written beside the standard members; a key that names one
(`type`, `title`, `status`, `detail` or `instance`) is left out. Problems are
written as JSON only.

#### Validation errors

When the `StructValidator` rejects the request of a [typed route](#typed-routes),
the route returns an `*openapi.ValidationError`, and the handler lists the
fields that failed. Each field is named as the client sends it: its path in the
body, by its `json` tags (or `form` or `xml` ones for such a body), or the name
of the parameter, with `in` saying where it is read from. A field several
sources bind is named after the one that supplied its value, so a field tagged
`json:"email" query:"e" header:"X-Email"` that only the header set is reported
as `X-Email` in `header`; a field no source set is named by its first parameter
tag:

```json
{
  "title": "Bad Request",
  "status": 400,
  "detail": "The request failed validation.",
  "errors": [
    {"field": "address.street", "in": "body", "rule": "min", "param": "3", "detail": "must be at least 3"},
    {"field": "items[1].sku", "in": "body", "rule": "required", "detail": "is required"},
    {"field": "limit", "in": "query", "rule": "max", "param": "100", "detail": "must be at most 100"}
  ]
}
```

The fields are read from an error in the shape of go-playground/validator's
`ValidationErrors`: a slice of values with `Tag`, `Param`, `Field` and
`StructNamespace` methods. Fiber does not depend on that package, so any
validator returning that shape works. The values of the fields are never
written, and a validator error of another shape stays a plain `400` with its
message as the `detail`.

`ValidationError` wraps the `400` `*fiber.Error` the route answered with before,
so fiber's default error handler still writes `Bad request: …` as text, and it
wraps the validator's error, for `errors.As`. Its `Fields` hold the
`openapi.FieldError` entries (`Field`, `In`, `Rule`, `Param`, `Detail`).

A plain handler that returns what `c.Bind()` returned gets the same `400`, with
the fields named by the validator's `Field` (its struct field name, or the name
a tag name function gives it) and no `in`. The `Problem` schema documents
`errors`.

### Doc comments

The `openapidoc` generator reads the doc comments of a package's handlers at
build time and writes a file that registers them, so routes are documented from
the comments you already write, and nothing reads source files at runtime (a
binary in a distroless image works the same):

```go
//go:generate go run github.com/gofiber/fiber/v3/middleware/openapi/cmd/openapidoc

// ListPets returns every pet in the shop.
//
// The list is sorted by name.
//
//openapi:tags pets
func ListPets(c fiber.Ctx) error { … }

// GetPet returns one pet.
//
// Deprecated: list the pets with ListPets instead.
//
//openapi:id fetchPet
func GetPet(c fiber.Ctx) error { … }
```

`go generate` writes `openapi_docs_gen.go` beside them, whose `init` calls
`openapi.RegisterHandlerDocs`. Commit it, and run `openapidoc -check` in CI to
fail when it is out of date (`-o` names another file). The generator reads the
files the build compiles, as `go list` selects them: build tags from `GOFLAGS`,
`GOOS`, `GOARCH` and cgo files are honored, so run it with the same settings as
the build. It ignores its own earlier output, so a package rename regenerates
cleanly.

From each documented function shaped like a handler, `func(fiber.Ctx) error` or a
[typed](#typed-routes) `func(fiber.Ctx, *Req) (*Res, error)`, methods included:

- the first sentence, without the function's leading name and final period, is
  the summary (`Returns every pet in the shop`);
- the rest of the comment, as Markdown, is the description;
- a `Deprecated:` paragraph, Go's own convention, marks the operation deprecated;
- an `//openapi:id` directive sets the `operationId`, and `//openapi:tags` the
  tags (comma-separated). Go leaves directive lines out of the doc text, and the
  generator fails on an `//openapi:` directive it does not know.

A route takes from its handler's documentation what it does not set itself: the
summary and description (before a summary derived from the handler's name), the
`operationId` (before the route's `Name`), the tags (before group tags and
`Defaults`) and the deprecated flag. A typed route is documented from the handler
passed to `Typed`, other routes from their last handler. The documentation is
found by the handler's runtime name, so a method value (`server.GetPet`) and an
instantiated generic function work too; a closure has no doc comment.
`DisableHandlerSummaries` does not turn this off, as a doc comment is not a Go
name. `openapi.HandlerDocOf(name)` returns what is registered for a runtime name.

### Operation id, callbacks and servers

`OperationID` sets the `operationId` of a route, which otherwise comes from its
`Name` or its method and path; an id another operation already uses gets a numeric
suffix. `Callback` documents a callback by name with a Callback Object, and
`OperationServer` adds a Server Object (a map with a `url`) to the operation,
replacing the servers the document or a [`Domain` router](#domain-routers) would
give it; a route with servers of its own is not widened by another host that
shares its path. Its `name` is written for 3.2 only, as for `Servers`.

```go
openapi.Doc(app.Post("/files", upload)).
    OperationID("uploadFile").
    Callback("done", map[string]any{
        "{$request.body#/callbackUrl}": map[string]any{
            "post": map[string]any{"responses": map[string]any{"200": map[string]any{"description": "Received"}}},
        },
    }).
    OperationServer(map[string]any{"url": "https://uploads.example.com", "description": "Upload hosts"})
```

### Several documents from one app

`Filter` keeps a route in the document when it returns `true`, so one app can
serve a public and an internal document, or one per version. It receives a copy of
each route and runs for the routes the middleware documents, not for `Use`
routes, so a kept route keeps the security its middleware implies. A route the
filter drops leaves no schema or security scheme behind.

```go
public := openapi.New(openapi.Config{
    Title:  "Public API",
    Filter: func(r *fiber.Route) bool { return !strings.HasPrefix(r.Path, "/internal") },
})
app.Group("/docs").Use(public)
app.Group("/internal-docs", auth).Use(openapi.New(openapi.Config{Title: "Internal API"}))
```

### Read a route's documentation

What the helpers of `openapi.Doc` record is stored on the route as an
`openapi.Operation` (with the fields `Summary`, `Description`, `Consumes`,
`Produces`, `Responses`, `RequestBody`, `Parameters`, `ParameterModels`, `Errors`, `Tags`,
`Security`, `ExternalDocs`, `OperationExtensions`, `Callbacks`, `Servers`,
`OperationID`, `Deprecated` and `Hidden`; `RequestBody` is a
`*openapi.RouteRequestBody` and `ParameterModels` holds the
`openapi.RouteParameterModel` entries `Params` adds, and `Errors` the
`openapi.ErrorDoc` entries `Errors` and `ErrorsFrom` add).
`openapi.OperationOf(route)` returns it, or `nil` for a route that was never
documented. The `Operation` is shared with every copy of the route, so read it
but do not modify it. A `Filter` can
use it to build a document from the tags a route was given:

```go
partners := openapi.New(openapi.Config{
    Title: "Partner API",
    Filter: func(r *fiber.Route) bool {
        op := openapi.OperationOf(r)
        return op != nil && slices.Contains(op.Tags, "partners")
    },
})
```

`openapi.OperationOf(r) != nil && openapi.OperationOf(r).Hidden` reports whether
`Hidden` excluded a route.

### Generate the document without serving it

`Generate` returns the document of an app, encoded with the app's JSON encoder,
without starting a server: write it to a file in CI, diff it against the last
release or feed a client generator. It prepares the app the way serving does, so
mounted apps are included, and builds the document byte for byte as `New` serves
it for the same config.

```go
data, err := openapi.Generate(app, openapi.Config{Title: "Pets", Version: "2.1.0"})
if err != nil {
    log.Fatal(err)
}
_ = os.WriteFile("openapi.json", data, 0o644)
```

YAML is not generated; convert the JSON with a tool of your choice.

### Edit the finished document

`Extensions` adds `x-` fields to the document root and `InfoExtensions` to the
`info` object (`New` panics on a key that does not start with `x-`). For anything
else, `Transform` receives the finished document as a generic map before it is
encoded; change it in place, or return an error to fail the request. It runs on
a fresh copy for every build and numbers arrive as `json.Number`. A failed build
is cached like a successful one: every request fails with the same error, and
`Transform` does not run again, until the route table changes.

```go
app.Use(openapi.New(openapi.Config{
    Extensions:     map[string]any{"x-logo": map[string]any{"url": "https://example.com/logo.png"}},
    InfoExtensions: map[string]any{"x-audience": "partners"},
    Transform: func(doc map[string]any) error {
        doc["x-generated"] = time.Now().UTC().Format(time.RFC3339)
        return nil
    },
}))
```

### Defaults for a group of routes

`openapi.Doc(group)` documents that group's latest registration, not every
route of the group, so something common to every route under a prefix goes in
`Defaults`:

```go
app.Use(openapi.New(openapi.Config{
    ErrorSchema: Problem{},
    Defaults: []openapi.Defaults{{
        PathPrefix: "/api/v1",
        Tags:       []string{"v1"},
        Security:   []map[string][]string{{"company": {}}},
        Parameters: []openapi.RouteParameter{{Name: "X-Tenant", In: openapi.ParamInHeader, Required: true}},
        Responses: map[int]openapi.RouteResponse{
            fiber.StatusTooManyRequests: {Description: "Too many requests"},
            0:                           {Description: "Unexpected error"}, // the default response
        },
    }},
}))
```

An entry applies to the routes under `PathPrefix`, at a segment boundary. What
a route declares itself wins, and with several entries the first one that sets
something wins: a parameter counts as set by its name and location, so a later
entry's `X-Tenant` header does not replace an earlier one's. `Security` applies
only to a route that sets none and that no recognized authentication middleware
covers. `ErrorSchema` also fills a declared `4xx` or `5xx` response that
documents no body.

### Path item fields

`PathItems` adds a summary, a description and parameters shared by every method
of a path, keyed by its OpenAPI path:

```go
app.Use(openapi.New(openapi.Config{PathItems: map[string]openapi.PathItem{
    "/pets/{id}": {Summary: "A pet", Parameters: []openapi.RouteParameter{{Name: "X-Region", In: openapi.ParamInHeader}}},
}}))
```

A path the document does not contain is ignored.

### Request bodies on GET and HEAD

A `GET` or `HEAD` route documents no request body, as RFC 9110 gives it no
meaning (and `TRACE` never has one). `DocumentGetBodies` documents the body of a
`GET` or `HEAD` route anyway, for an API that reads one.

### Hide a route

`Hidden()` excludes a route from the generated specification entirely — useful for
internal or admin endpoints:

```go
openapi.Doc(app.Get("/internal/metrics", metricsHandler)).Hidden()
```

### QUERY routes (OpenAPI 3.2)

The HTTP `QUERY` method maps to the OpenAPI `query` operation, which exists only
in OpenAPI 3.2. Register the route with `app.Query(...)` and select 3.2; it
documents like any other operation (and, unlike `GET`, may carry a request body):

```go
app.Use(openapi.New(openapi.Config{OpenAPIVersion: "3.2.0"}))

openapi.Doc(app.Query("/search", searchHandler)).
    Summary("Search").
    RequestBody("Search criteria", true, fiber.MIMEApplicationJSON)
```

When `OpenAPIVersion` is a `3.0.x` or `3.1.x` release, `QUERY` routes are
omitted from the spec because those versions cannot represent the operation.

### Custom HTTP methods (OpenAPI 3.2)

A route for a method that has no Path Item field (`PURGE`, `LINK`, `CONNECT`, or
any entry of the app's `RequestMethods`) is written under the path's
`additionalOperations`, keyed by the method as registered. That exists only in
3.2; with `3.0.x` and `3.1.x` these routes are omitted from the document.

```go
app := fiber.New(fiber.Config{RequestMethods: append(fiber.DefaultMethods[:len(fiber.DefaultMethods):len(fiber.DefaultMethods)], "PURGE")})
openapi.Doc(app.Add([]string{"PURGE"}, "/cache/:key", purge)).Summary("Purge a cache entry")
app.Use(openapi.New(openapi.Config{OpenAPIVersion: "3.2.0"}))
```

### Streaming responses (OpenAPI 3.2)

A sequential media type (`text/event-stream`, `application/jsonl`,
`application/x-ndjson`) is read item by item. `ItemSchema` of a media type entry
describes each item; 3.2 writes it as `itemSchema`, and earlier versions get the
equivalent array schema (`type: array`, `items`) unless `Schema` is set:

```go
openapi.Doc(app.Get("/events", events)).ResponseContent(fiber.StatusOK, "A stream of events", map[string]openapi.RouteMediaType{
    "text/event-stream": {ItemSchema: Event{}},
})
```

### Tag metadata (OpenAPI 3.2)

`Tag` also has `Summary`, `Parent` and `Kind`, written for 3.2 only. `Parent`
must name another tag of `Tags`, and following the parents must never lead back
to the tag (`a` → `b` → `a`); `New` panics otherwise.

### OpenAPI 3.2 document fields

3.2 adds a few typed fields the middleware emits when `OpenAPIVersion` is a
`3.2.x` release (and `License.Identifier` for 3.1+):

```go
app.Use(openapi.New(openapi.Config{
    OpenAPIVersion: "3.2.0",
    Self:           "https://example.com/openapi.json", // $self
    License:        &openapi.License{Name: "Apache 2.0", Identifier: "Apache-2.0"},
    Servers: []openapi.Server{
        {URL: "https://api.example.com", Name: "production"}, // Server.name
    },
}))
```

A parameter may also use the 3.2 `querystring` location, which describes the whole
query string as a single value. That location is only valid with `content`, so the
middleware wraps whatever `Schema` you supply (defaulting to `{"type": "string"}`)
into an `application/x-www-form-urlencoded` entry. Set `Content` explicitly to pick
a different media type:

```go
openapi.Doc(app.Get("/search", searchHandler)).
    AddParameter(openapi.RouteParameter{Name: "q", In: "querystring", Schema: map[string]any{"type": "string"}})

openapi.Doc(app.Get("/report", reportHandler)).
    AddParameter(openapi.RouteParameter{
        Name: "q",
        In:   "querystring",
        Content: map[string]openapi.RouteMediaType{
            fiber.MIMEApplicationJSON: {Schema: map[string]any{"type": "object"}},
        },
    })
```

`querystring` parameters are dropped from the document when `OpenAPIVersion` is
a `3.0.x` or `3.1.x` release, where the location does not exist. In 3.2 an
operation keeps a single `querystring` parameter and no `query` ones; see
[Paths and parameters](#paths-and-parameters).

Other 3.2 additions, such as the device-authorization flow and
`components.mediaTypes`, need no special API: supply them through `Components`
or `SecuritySchemes`.

### Validation

The documentation helpers reject arguments that could only produce an invalid
document, and they do it at registration time — a panic during startup rather
than a malformed spec served in production:

| Helper | Panics when |
|:-------|:------------|
| `Consumes`, `Produces`, `RequestBody*`, `Response*`, `RequestBodyContent`, `ResponseContent` | a media type is not a parseable `type/subtype` |
| `Parameter*`, `AddParameter` | the name is empty, `In` is not `path`/`query`/`header`/`cookie`/`querystring`, `Style` is not one the location allows, or `Content` holds more than one media type |
| `Response*`, `ResponseHeader`, `ResponseLink`, `ResponseContent` | the status is outside 100–599 (`0` is allowed and means `default`) |
| `ResponseHeader`, `ResponseLink` | the header or link name is empty |
| `RequestBodyContent`, `ResponseContent` | two media types are the same once trimmed (`"application/json"` and `" application/json"`) |
| `Params` | the model is not a struct, or the location is not `path`/`query`/`header`/`cookie` |
| `Errors`, `ErrorsFrom`, `Typed` with `WithErrors`, `WithErrorsFrom` | a status is outside 400–599, or an error is nil |
| `Typed` with `WithStrictBody` | the route has no JSON body |
| `Typed` with `WithSchemaValidation` | the body is bound from a form or XML, a pattern does not compile, or a numeric bound cannot be held exactly |
| `Typed` with `WithProduces` | a media type has no encoder, is listed twice, or is XML for a response that is not a struct |
| `Typed` with `WithRequestTransform`, `WithResponseTransform` | the transform is for another type than the route's request or response |
| `OperationID` | the id is empty |
| `OperationExternalDocs` | the URL is empty |
| `Callback` | the name is empty, or the callback holds no expression |
| `OperationServer` | the server has no non-empty `url` string |

Passing an empty string to `Consumes`/`Produces` is not an error: it clears the
route's media type.

`New` applies the same rules to what the config documents, and its panic names
the field, such as `Defaults[0].Responses`:

| Config field | Panics when |
|:-------------|:------------|
| `Defaults[i].Responses`, `Middleware[i].Responses` | a status is outside 100–599 (`0` is allowed and means `default`) |
| `Defaults[i].Parameters`, `PathItems[path].Parameters`, `Middleware[i].Parameters` | the name is empty, or `In` is set to something other than `path`/`query`/`header`/`cookie`/`querystring` |

An empty `In` is allowed there and documents a query parameter.

### Behavior and defaults

Anything a route sets explicitly wins over what is described here.

#### What is filled in for you

- **Responses**: a route that declares none gets `200 OK`, or `204 No Content`
  for `DELETE`. Declaring any response turns this off.
- **Summary**: the first sentence of the handler's doc comment, with the
  [`openapidoc` generator](#doc-comments), or else derived from the handler's
  function name, so `listUsers` becomes `List users` and
  `(*Server).GetUserByID` becomes `Get user by ID`. A typed route uses the
  handler passed to `Typed`. A closure
  falls back to `"METHOD /path"`. This puts Go function names in a public
  document; set `DisableHandlerSummaries` if they are internal.
- **Tags**: taken from the enclosing group: the last segment of its name
  (`Name("users.")` tags `users`), or else the last static segment of its
  prefix, skipping parameters and version markers (`/api/v1/users` tags
  `users`). The innermost group wins, and a route on the app itself gets no
  tag. `DisableGroupTags` turns this off. Tags that operations use are declared
  at the top level automatically.
- **Media types**: a response without one documents `DefaultProduces`, and a
  request body the route's `Consumes`, then `DefaultConsumes`. A status without
  a body (`1xx`, `204`, `205`, `304`) gets no content, and a request body is
  never invented. `DisableDefaultMediaTypes` turns the defaults off.
- **`operationId`**: `OperationID`, else the route's `Name` (each run of
  characters other than ASCII letters, digits, `_`, `-` and `.` becomes one `_`,
  and a leading digit gets an `op_` prefix), else the method and path
  (`GET /users/{id}` → `getUsersId`). A duplicate gets a numeric suffix.
- **Validation errors**: with a `StructValidator` configured, a route that
  declares a body or parameters gets a `400`. `DisableValidationResponses`
  turns this off.
- **Error bodies**: inferred error responses use `ErrorProduces` and
  `ErrorSchema`, which should match your app's error handler
  (`ProblemDetails` matches `ProblemErrorHandler`).
- **Not Acceptable**: a typed route with several `WithProduces` media types gets
  a `406`.

#### Recognized middleware

Fiber middleware among a route's handlers, or registered with `Use` ahead of it
on a prefix that covers its path, documents itself:

| Middleware | `InferMiddleware` name | Adds to the operation |
|:-----------|:-----------------------|:----------------------|
| `keyauth`, `gofiber/contrib/v3/jwt` | `MiddlewareKeyAuth`, `MiddlewareJWT` | a `bearerAuth` requirement and scheme, and a `401` with `WWW-Authenticate` |
| `basicauth` | `MiddlewareBasicAuth` | a `basicAuth` requirement and scheme, and a `401` with `WWW-Authenticate` |
| `csrf` | `MiddlewareCSRF` | a required `X-Csrf-Token` header and a `403`, on unsafe methods |
| `limiter` | `MiddlewareLimiter` | the `X-RateLimit-*` headers on `2xx` responses, and a `429` with `Retry-After` (`DisableRateLimitHeaders` drops the headers, `Retry-After` included, and keeps the `429`) |
| `requestid` | `MiddlewareRequestID` | the `X-Request-ID` response header |
| `etag` | `MiddlewareETag` | an `ETag` header on the `200`, and a `304` on `GET` and `HEAD` |
| `cache` | `MiddlewareCache` | the `X-Cache` response header |
| `idempotency` | `MiddlewareIdempotency` | an optional `X-Idempotency-Key` header, on unsafe methods |
| `session` | `MiddlewareSession` | an optional `session_id` cookie and the `Set-Cookie` response header |
| `responsetime` | `MiddlewareResponseTime` | the `X-Response-Time` response header |
| `cors` | `MiddlewareCORS` | the `Access-Control-Allow-Origin` response header |
| `compress` | `MiddlewareCompress` | the `Content-Encoding` response header |
| `timeout` | `MiddlewareTimeout` | a `503` |
| `recover` | `MiddlewareRecover` | a `500` |
| `earlydata` | `MiddlewareEarlyData` | a `425 Too Early`, on unsafe methods |
| `healthcheck` | `MiddlewareHealthcheck` | its `200` and `503` answers, as the handler of a route |

- **Custom names**: a middleware's configuration cannot be read from its
  handler. If yours differs from the defaults above, repeat it in the config:
  `KeyAuthLookup` (a key read from a header, a query parameter or a cookie
  becomes an `apiKeyAuth` scheme), `CSRFHeader`, `RateLimitHeaders` or
  `DisableRateLimitHeaders`, `RequestIDHeader`, `CacheHeader`,
  `IdempotencyKeyHeader`, `SessionLookup`, `ResponseTimeHeader` and
  `HealthcheckProduces`.
- **Skipped routes**: a middleware's own `Next` function is not visible, so a
  recognized middleware is documented as always applying. Return `false` from
  `InferMiddleware` to leave one out for a route, or give the route an explicit
  `Security()`. It receives the names in the table above (the
  `openapi.Middleware*` constants), or the `Name` of a `MiddlewareDoc`:

  ```go
  openapi.Config{InferMiddleware: func(r *fiber.Route, name string) bool {
      return !(name == openapi.MiddlewareKeyAuth && r.Path == "/health")
  }}
  ```

- **Precedence**: an explicit `Security(...)` replaces every inferred
  authentication detail, the `401` included. For a `Middleware` entry that sets
  `Security`, that means its requirement, its `SecuritySchemes` and its `401`
  and `403`; its other parameters, headers and responses stay. Headers and
  responses a route documents itself are kept. For a status, the route's own response wins, then
  one a `Middleware` entry declares, then the built-in one: a `MiddlewareDoc`
  with a `429` replaces the limiter's generic answer. The headers a middleware
  writes, such as `Retry-After`, are added to whichever response is chosen.
- **Coverage**: a `Use` prefix covers a route only when every request the route
  answers passes it, so `/admin` covers `/admin/x` but not `/administrators`.
  A wildcard followed by literal segments covers only the routes whose later
  segments match the rest: `/files/+/private` covers `/files/x/private` but not
  `/files/public`, and a parameter after the wildcard is never claimed. A
  segment mixing literal text with a wildcard or parameter (`/files/prefix*`,
  `/files/:name.json`) covers only the identical route segment, and a final `+`
  covers only a route whose rest cannot be empty, so `/+` does not cover `/`.
  A declared response header keeps its own spelling and schema over an inferred
  one of any casing.
  Middleware on a `Domain` router covers the routes of that host.
- **Your own middleware**: only the middleware of the `fiber` module is
  recognized by default, not a fork or a package of yours. Describe yours in
  `Middleware` with one instance of its handler, and every handler that
  constructor builds is recognized:

  ```go
  app.Use(openapi.New(openapi.Config{Middleware: []openapi.MiddlewareDoc{{
      Handler:         tenantauth.New(),
      Name:            "tenantauth",
      SecuritySchemes: map[string]any{"tenantAuth": map[string]any{"type": "apiKey", "in": "header", "name": "X-Tenant-Key"}},
      Security:        map[string][]string{"tenantAuth": {}},
      Responses:       map[int]openapi.RouteResponse{fiber.StatusUnauthorized: {Description: "Unknown tenant key"}},
      ResponseHeaders: map[string]any{"X-Tenant": "The tenant the request was served for"},
  }}}))
  ```

  A `MiddlewareDoc` can also add `Parameters`. `Middleware` holds at most 47
  entries (64 minus the 17 middleware recognized by default), and `New` panics
  on more, on an entry without a `Handler`, or on two entries whose handlers the
  same constructor built, since only one of them could ever be recognized.

`DisableMiddlewareInference` turns all of this off.

#### Paths and parameters

- A wildcard (`*`, `+`) becomes a path parameter named `wildcard<n>`:
  `/files/*` documents as `/files/{wildcard1}`, plus `/files` since `*` also
  matches nothing. Pass that name to `AddParameter` to describe it.
- Optional parameters emit one path per level: `/files/:dir?/:name?` documents
  `/files`, `/files/{dir}` and `/files/{dir}/{name}`, up to 64 variants per
  route.
- A trailing slash is dropped (`/a/` is published as `/a`), except under
  `StrictRouting`.
- A literal `{` or `}` in a route is published percent-encoded.
- A header parameter named `Accept`, `Content-Type` or `Authorization` is left
  out, as OpenAPI ignores those; media types and security schemes describe them.
- A `querystring` parameter (3.2) must be the only `querystring` parameter of
  its operation, and `query` parameters cannot share an operation with it; path,
  header and cookie parameters can. In 3.2 the last
  `querystring` parameter declared is kept, as a later declaration overrides an
  earlier one, and the other `querystring` and `query` ones are dropped without
  a warning; before 3.2 every `querystring` one is. A parameter without `In` is
  a `query` one.
- The parameters of `PathItems` belong to every operation of the path and come
  before the operation's own, so the same rule applies to them. A shared
  parameter the rule drops for one operation, such as a `query` parameter beside
  that operation's `querystring` one, moves from the path item into the other
  operations.

#### Methods

- Every registered method is documented, so `app.All` yields one operation per
  method. The `HEAD` route Fiber derives from each `GET` is omitted; an explicit
  `app.Head(...)` is documented, and should be given the `GET`'s `Produces`.
- `GET` and `HEAD` operations have no request body unless `DocumentGetBodies`
  is set, and `TRACE` never has one.
- `QUERY`, `CONNECT` and custom methods appear only in 3.2 documents.

#### Groups, sub-apps and domains

- `openapi.Doc` on a `Group`, `RouteChain` or `Domain` router documents that
  router's latest registration, and its helpers do nothing before its first one.
- A sub-app's routes are copied into the parent when the app starts (or when
  `Domain(...).Use` is called), so document them in the sub-app, before that:
  what the copies carry is fixed then, and a later `openapi.Doc` on the sub-app's
  route changes neither the parent's document nor `Generate(parent)`.
  The mount (`app.Use("/api", subApp)`) is not a route of its own, so there is
  nothing on it to document.
- The document describes the whole application, wherever the middleware is
  registered. Use `Filter` to narrow it.
- Registering the same method and path twice in a row merges the handlers into
  one route, documented by the latest registration.

#### Serving

- The middleware answers only `GET` and `HEAD`. The document is built on the
  first request, cached, and rebuilt when the route table changes.
- The document and the UI page carry an `ETag` and `Cache-Control: no-cache`, so
  clients revalidate and refetch only after a change.
- Generating the document while routes are being registered is safe.
- `New` validates its config at startup and panics on:
  - an `OpenAPIVersion` that is not a 3.0.x, 3.1.x or 3.2.x release;
  - a `UI` other than `UISwagger`, `UIRedoc` or `UIScalar`;
  - `Path` equal to `UIPath`, or an `OAuth2RedirectPath` equal to either;
  - a `Servers` entry the specification rejects (a variable without a
    `Default`, a `Default` outside its `Enum`, or an undeclared `{name}` in the
    URL); an empty `Default` is accepted when `Enum` lists `""`;
  - an `Extensions` or `InfoExtensions` key that does not start with `x-`;
  - a `Tag.Parent` that names no other tag of `Tags`, or parents that lead back
    to the tag;
  - a nil key in `TypeSchemas`;
  - more than 47 `Middleware` entries, or one without a `Handler`;
  - a `KeyAuthLookup` whose `In` is not `header`, `query` or `cookie`, or a
    `SessionLookup` whose `In` is not `cookie` or `header`, or either with an
    empty `Name`;
  - an invalid status or parameter in `Defaults`, `PathItems` or `Middleware`
    (see [Validation](#validation)).
- OpenAPI 3.0 allows no keys beside a `$ref`, so a described reference is
  written as `{"allOf": [{"$ref": …}], "description": …}` there.

## Config

| Property | Type | Description | Default |
|:---|:---|:---|:---|
| Next | `func(fiber.Ctx) bool` | Skips the middleware when it returns `true`. | `nil` |
| Title | `string` | Document title. | `"Fiber API"` |
| Version | `string` | API version. | `"1.0.0"` |
| Description | `string` | API description. | `""` |
| ServerURL | `string` | Server URL; `Servers` takes precedence. | `""` |
| Path | `string` | Route of the document. | `"/openapi.json"` |
| UIPath | `string` | Route of the documentation page. | `"/swagger"` |
| SwaggerCSSURL | `string` | Swagger UI stylesheet URL. | `"https://unpkg.com/swagger-ui-dist@5.32.6/swagger-ui.css"` |
| SwaggerBundleURL | `string` | Swagger UI script URL. | `"https://unpkg.com/swagger-ui-dist@5.32.6/swagger-ui-bundle.js"` |
| SwaggerStandalonePresetURL | `string` | Swagger UI standalone preset URL; always loaded. | `"https://unpkg.com/swagger-ui-dist@5.32.6/swagger-ui-standalone-preset.js"` |
| SwaggerCSSIntegrity | `string` | Integrity hash for `SwaggerCSSURL`; defaults only with the default URL. | the hash of the default stylesheet |
| SwaggerBundleIntegrity | `string` | Integrity hash for `SwaggerBundleURL`. | the hash of the default bundle |
| SwaggerStandalonePresetIntegrity | `string` | Integrity hash for `SwaggerStandalonePresetURL`. | the hash of the default preset |
| SwaggerOptions | `map[string]any` | Options merged into the `SwaggerUIBundle` call. | `nil` |
| OpenAPIVersion | `string` | Any 3.0.x, 3.1.x or 3.2.x release; `New` panics on anything else. | `"3.1.0"` |
| Components | `map[string]any` | Reusable definitions emitted under `components`. | `nil` |
| SecuritySchemes | `map[string]any` | Emitted under `components.securitySchemes`. | `nil` |
| Security | `[]map[string][]string` | Document-level requirements, ORed. An empty non-nil list means no authentication. | `nil` |
| Contact | `*Contact` | `info.contact`. | `nil` |
| License | `*License` | `info.license`. | `nil` |
| TermsOfService | `string` | `info.termsOfService`. | `""` |
| Servers | `[]Server` | Servers hosting the API, with optional `Variables` (`map[string]ServerVariable`, each with `Default`, `Description` and `Enum`). | `nil` |
| Tags | `[]Tag` | Top-level tag definitions. | `nil` |
| ExternalDocs | `*ExternalDocs` | `externalDocs`. | `nil` |
| Summary | `string` | `info.summary` (3.1+). | `""` |
| Webhooks | `map[string]any` | `webhooks` (3.1+). | `nil` |
| JSONSchemaDialect | `string` | `jsonSchemaDialect` (3.1+). | `""` |
| Self | `string` | `$self` (3.2). | `""` |
| DefaultProduces | `string` | Media type of a response that declares none. | `"application/json"` |
| DefaultConsumes | `string` | Media type of a request body that declares none. | `"application/json"` |
| ErrorProduces | `string` | Media type of inferred error responses. | `"text/plain; charset=utf-8"`, or `"application/json"` when `ErrorSchema` is set, or `"application/problem+json"` with `ProblemDetails` |
| ErrorSchema | `any` | Schema, or Go value, of those error responses. | `nil` |
| ProblemDetails | `bool` | Documents error responses as RFC 9457 problem details: an unset `ErrorSchema` becomes `Problem{}` and an unset `ErrorProduces` `application/problem+json`. Pair it with `ProblemErrorHandler`. | `false` |
| DisableDefaultMediaTypes | `bool` | Leaves a response or body without a media type without content: an empty `DefaultProduces`, `DefaultConsumes` or `ErrorProduces` stays empty. Set `ErrorProduces` yourself for `ErrorSchema` to apply. | `false` |
| DisableMiddlewareInference | `bool` | Stops documenting recognized middleware. | `false` |
| DisableValidationResponses | `bool` | Stops documenting the `400` of a `StructValidator`. | `false` |
| RequestIDHeader | `string` | Header the `requestid` middleware sets. | `"X-Request-ID"` |
| CacheHeader | `string` | Header the `cache` middleware sets. | `"X-Cache"` |
| CSRFHeader | `string` | Header the `csrf` middleware reads its token from. | `"X-Csrf-Token"` |
| IdempotencyKeyHeader | `string` | Header the `idempotency` middleware reads its key from. | `"X-Idempotency-Key"` |
| SessionLookup | `*APIKeyLookup` | Where `session` keeps its ID: `In` is `cookie` or `header`. | `nil` (a `session_id` cookie) |
| HealthcheckProduces | `string` | Media type of the `healthcheck` answer. | `"text/plain; charset=utf-8"` |
| ResponseTimeHeader | `string` | Header the `responsetime` middleware sets. | `"X-Response-Time"` |
| KeyAuthLookup | `*APIKeyLookup` | Where `keyauth` reads its key: `In` is `header`, `query` or `cookie`. | `nil` (a bearer token) |
| InferMiddleware | `func(*fiber.Route, string) bool` | Returns `false` to leave a recognized middleware off a route. | `nil` |
| Middleware | `[]MiddlewareDoc` | Describes middleware of your own. | `nil` |
| Filter | `func(*fiber.Route) bool` | Keeps a route when it returns `true`. | `nil` |
| Transform | `func(map[string]any) error` | Edits the finished document. | `nil` |
| Extensions | `map[string]any` | `x-` fields on the document root. | `nil` |
| InfoExtensions | `map[string]any` | `x-` fields on `info`. | `nil` |
| PathItems | `map[string]PathItem` | Summary, description and parameters of a path, keyed by OpenAPI path. | `nil` |
| Defaults | `[]Defaults` | Tags, security, parameters and responses by path prefix. | `nil` |
| UI | `UI` | `UISwagger`, `UIRedoc` or `UIScalar`. | `UISwagger` |
| DisableUI | `bool` | Serves only the document. | `false` |
| OAuth2RedirectPath | `string` | Route of Swagger UI's OAuth2 redirect page; ignored for Redoc, Scalar or `DisableUI`. | `""` |
| RedocBundleURL | `string` | Redoc script URL. | `"https://unpkg.com/redoc@2.5.0/bundles/redoc.standalone.js"` |
| RedocBundleIntegrity | `string` | Integrity hash for `RedocBundleURL`. | the hash of the default bundle |
| ScalarBundleURL | `string` | Scalar script URL. | `"https://cdn.jsdelivr.net/npm/@scalar/api-reference@1.81.0/dist/browser/standalone.min.js"` |
| ScalarBundleIntegrity | `string` | Integrity hash for `ScalarBundleURL`. | the hash of the default bundle |
| TypeSchemas | `map[reflect.Type]any` | Schema of your choice for a Go type, written inline. | `nil` |
| SchemaName | `func(reflect.Type) string` | Names a model's component; `""` keeps the default. | `nil` |
| DocumentGetBodies | `bool` | Documents `GET` and `HEAD` request bodies. | `false` |
| RateLimitHeaders | `RateLimitHeaders` | Headers the `limiter` middleware sets. | `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset` |
| DisableRateLimitHeaders | `bool` | Stops documenting the limiter headers; the `429` stays. | `false` |
| DisableGroupTags | `bool` | Stops tagging routes from their group. | `false` |
| DisableHandlerSummaries | `bool` | Stops deriving summaries from handler names. | `false` |

Fields marked 3.1+ or 3.2 are left out of older documents, as are `Server.Name`
(3.2) and `License.Identifier` (3.1+). A License with both `Identifier` and
`URL` keeps the one its version supports.

`Path`, `UIPath` and `OAuth2RedirectPath` resolve against the mount prefix:
`app.Group("/v1").Use(openapi.New())` serves `/v1/openapi.json` and `/v1/swagger`,
while a global `app.Use(openapi.New())` answers only `/openapi.json` and
`/swagger`. A prefix may have parameters: `app.Use("/:tenant?", openapi.New())`
serves `/acme/openapi.json` and `/openapi.json`. A trailing slash (`/swagger/`)
also matches, except under `StrictRouting`.

The middleware can also be pinned to one route, such as
`app.Get("/openapi.json", openapi.New())`. That serves only the document, so the
UI page needs its own registration.

## Default Config

```go
var ConfigDefault = Config{
    Title:                      "Fiber API",
    Version:                    "1.0.0",
    Path:                       "/openapi.json",
    UIPath:                     "/swagger",
    OpenAPIVersion:             "3.1.0",
    UI:                         UISwagger,
    SwaggerCSSURL:              "https://unpkg.com/swagger-ui-dist@5.32.6/swagger-ui.css",
    SwaggerBundleURL:           "https://unpkg.com/swagger-ui-dist@5.32.6/swagger-ui-bundle.js",
    SwaggerStandalonePresetURL: "https://unpkg.com/swagger-ui-dist@5.32.6/swagger-ui-standalone-preset.js",
    RedocBundleURL:             "https://unpkg.com/redoc@2.5.0/bundles/redoc.standalone.js",
    ScalarBundleURL:            "https://cdn.jsdelivr.net/npm/@scalar/api-reference@1.81.0/dist/browser/standalone.min.js",
    // Each default URL also has its Subresource Integrity hash in the matching *Integrity field.
    DefaultProduces:            "application/json",
    DefaultConsumes:            "application/json",
    ErrorProduces:              "text/plain; charset=utf-8",
    RequestIDHeader:            "X-Request-ID",
    CacheHeader:                "X-Cache",
    CSRFHeader:                 "X-Csrf-Token",
    IdempotencyKeyHeader:       "X-Idempotency-Key",
    ResponseTimeHeader:         "X-Response-Time",
    HealthcheckProduces:        "text/plain; charset=utf-8",
    RateLimitHeaders: RateLimitHeaders{
        Limit:     "X-RateLimit-Limit",
        Remaining: "X-RateLimit-Remaining",
        Reset:     "X-RateLimit-Reset",
    },
}
```

A field left at its zero value falls back to its default, so an empty string
never means "disable". The exception is `DisableDefaultMediaTypes`, which keeps
an empty `DefaultProduces`, `DefaultConsumes` and `ErrorProduces` empty.

A `SchemaRef` is emitted as a `$ref`, so define its target under `Components`.
When both `Example` and `Examples` are given, `Examples` wins, as OpenAPI allows
only one.

## Automatic Schema Inference

A Go value passed to `Accepts`, `Returns`, `Params` or any helper that takes a
schema is reflected into a JSON Schema. `SchemaOf` exposes the same reflection,
except that it inlines nested structs instead of referencing components and
leaves pointer fields, and fields tagged `openapi:"nullable"`, non-nullable.
Given a struct:

```go
type User struct {
    ID        int       `json:"id"`
    Name      string    `json:"name"`
    Email     string    `json:"email" openapi:"format:email,description:User email address"`
    CreatedAt time.Time `json:"created_at"`
}
```

Use the generated schema directly in the route helpers:

```go
openapi.Doc(app.Post("/users", createUser)).
    RequestBodyWithExample("Create user", true, openapi.SchemaOf(User{}), "", nil, nil, fiber.MIMEApplicationJSON).
    ResponseWithExample(201, "Created", openapi.SchemaOf(User{}), "", nil, nil, fiber.MIMEApplicationJSON)
```

The **Schema** tab beside each example renders what reflection produced:

![The Schema tab in Swagger UI showing properties generated by SchemaOf, with date-time and email format badges and required markers](./img/openapi-schemaof-model.png)

Or register it once under `Components` and reference it with `$ref` reuse:

```go
app.Use(openapi.New(openapi.Config{
    Components: map[string]any{
        "schemas": map[string]any{
            "User": openapi.SchemaOf(User{}),
        },
    },
}))
```

### Supported types

| Go type | OpenAPI type |
|:--------|:-------------|
| `string` | `string` |
| `bool` | `boolean` |
| `int`, `int8`–`int64`, `uint`–`uint64` | `integer` |
| `float32`, `float64` | `number` |
| `time.Time` | `string` (format: `date-time`) |
| `[]byte` | `string` (format: `byte`, base64) |
| `[]T` / `[N]T` | `array` (items: schema of `T`) |
| `map[string]T` | `object` (additionalProperties: schema of `T`) |
| `map[K]T` with a non-string key | `object` (no `additionalProperties`) |
| struct | `object` (properties from fields) |
| `*multipart.FileHeader` (or a slice of it) | `string` (format: `binary`), a file upload |
| `*T` | schema of `T` (field not included in `required`) |
| `any` / `interface{}` | `{}` (accepts any value) |
| `json.Number` | `number` (a string kind that marshals as a bare number) |
| implements `json.Marshaler` | `{}` (custom output cannot be predicted) |
| implements `encoding.TextMarshaler` with a value receiver | `string` |
| implements `encoding.TextMarshaler` with a pointer receiver only | `{}` (a value field may not use it) |

Embedded structs are flattened into the parent with the conflict rules of
`encoding/json`, and fields with no JSON representation are skipped. Where a
recursive struct repeats, a schema reflected for a route (`Accepts`, `Returns`,
`Params`) refers back to its component with a `$ref`, which a pointer field
makes nullable with an `anyOf`. `SchemaOf` has no components to refer to, so
there the cycle becomes a bare `{"type": "object"}`.

A slice or map field is documented as non-null, but `encoding/json` writes a nil
one as `null`. Tag such a field `omitempty`, or make sure it is never nil, such
as `Items: []Item{}`; use a pointer field for a value that is meant to be `null`.

### Struct field tags

- **`json:"name"`** — sets the property name; `json:"-"` skips the field
- **`json:",omitempty"`** and **`json:",omitzero"`** — make the field optional
  (not in `required`)
- **`json:",string"`** — documents the field as `string`
- **`openapi:"description:text"`** — sets the property description
- **`openapi:"example:value"`** — sets the property example (auto-converted to the correct type)
- **`openapi:"format:fmt"`** — sets the format (e.g., `email`, `uuid`, `date-time`)
- **`openapi:"enum:a|b|c"`** — sets allowed enum values (pipe-separated)
- **`openapi:"default:value"`** (converted to the field's type), **`openapi:"pattern:regex"`**,
  **`openapi:"title:text"`** and **`openapi:"multipleOf:n"`** set the keyword of the same name;
  **`openapi:"uniqueItems"`** marks a list whose items must differ; **`openapi:"nullable"`**
  allows `null` (except in `SchemaOf`)
- **`openapi:"x-name:value"`** adds an extension to the property; a value that is JSON
  (`5`, `true`, `[1,2]`, `{"a":1}`) is kept as such and anything else as text
- **`openapi:"readOnly"`**, **`openapi:"writeOnly"`** and **`openapi:"deprecated"`**
  — set the flag of the same name
- **`validate:"..."`** — the rules a `StructValidator` enforces become
  constraints; see [Validate rules](#validate-rules)

Multiple `openapi` directives can be combined with commas:

```go
type Product struct {
    Status string `json:"status" openapi:"enum:active|inactive,description:Product status"`
}
```

A value may contain commas and colons. Only a comma directly followed by another
directive key or flag starts the next directive, so `description:Sorted, title:x`
sets a description and a title.

A struct whose fields carry examples gets an object-level `example` assembled
from them, nested models included, so Swagger UI shows a value for the model
rather than its shape.

### Validate rules

| Rule | Schema |
|:-----|:-------|
| `required` | the property is required, even with `omitempty` |
| `min`, `max`, `len`, `gte`, `lte` | `minimum`/`maximum` for numbers, `minLength`/`maxLength` for strings, `minItems`/`maxItems` for lists, `minProperties`/`maxProperties` for maps |
| `gt`, `lt` | the same, one step inside the limit (ignored on floats) |
| `oneof=a b` | `enum`; `'two words'` is one value |
| `eq=v`, `ne=v` | a one-value `enum`, a `not` |
| `unique` | `uniqueItems` on a list |
| `port` | an integer from 1 to 65535 |
| `email`, `uuid`, `url`, `uri`, `ipv4`, `ipv6`, `hostname`, `base64`, RFC 3339 `datetime` | `format`, unless the `openapi` tag set one |
| `startswith`, `endswith`, `contains`, `alpha`, `alphanum`, `numeric`, `number`, `hexadecimal`, `hexcolor`, `e164`, `ascii`, `jwt` | `pattern`; a schema holds one, so the first rule wins |
| `required_with`, `required_with_all`, `required_without`, `required_without_all`, `required_if`, `required_unless` | `if`/`then` entries under `allOf`, in 3.1+ documents only. As in the validator, a field counts as present when it holds a value: a non-empty string, a non-zero number, `true`, or a non-null pointer, slice or map |

The tag's structure is followed: rules after `dive` apply to the elements, rules
between `keys` and `endkeys` are skipped, and after `omitempty` the rules an
empty value would break are left out: `min`, `gte`, `gt`, `len`, `oneof`, `eq`,
`port`, `startswith`, `endswith`, `contains` and every `pattern` rule but
`ascii`. On a pointer field `omitempty` leaves every rule in, as the validator
skips only a nil pointer. A
`[]byte` gets base64 character counts, a number quoted with `json:",string"`
gets no bounds, and a rule the schema cannot express is ignored.

### Describing the struct itself

A blank field tagged `openapi` sets what the object says about itself: `title`,
`description`, `deprecated`, an `x-` extension, or an `example` that is JSON and
replaces the assembled one.

```go
type Pet struct {
    _    struct{} `openapi:"title:Pet,description:A pet in the shop,x-resource:pets"`
    Name string   `json:"name"`
}
```

### Types that describe themselves

Reflection cannot know that a decimal is written as a string, or that an ID has a
shape. A type that implements `openapi.SchemaProvider` returns its own schema
(from a value or a pointer receiver, called on a zero value); a named struct
becomes a component like any model. For a type you cannot add a method to, such
as `time.Duration`, `Config.TypeSchemas` maps a Go type to a schema, written
inline and winning over the provider and over the built-in mapping:

```go
func (Money) OpenAPISchema() map[string]any {
    return map[string]any{"type": "string", "pattern": `^-?\d+(\.\d+)?$`, "example": "12.50"}
}

app.Use(openapi.New(openapi.Config{TypeSchemas: map[reflect.Type]any{
    reflect.TypeFor[time.Duration](): map[string]any{"type": "integer", "format": "int64", "description": "nanoseconds"},
}}))
```

A Go value in a schema position of the returned map (an item of `oneOf`, `anyOf`
or `allOf`, `items`, `properties`, a `discriminator` mapping) is replaced by its
type's schema, so a provider can stand for one of several types. `openapi.OneOf`,
`AnyOf`, `AllOf` and `WithDiscriminator` build those maps:

```go
func (Pet) OpenAPISchema() map[string]any {
    return openapi.WithDiscriminator(
        openapi.OneOf(Cat{}, Dog{}), "kind",
        map[string]any{"cat": Cat{}, "dog": Dog{}}, // mapped to references to the Cat and Dog components
    )
}
```

A discriminator mapping can only name structs (which are components); with
`SchemaOf`, which has no components, the models are inlined and the mapping keeps
only the entries that are already references.

### Component names

A struct is named after its Go type, then qualified by its package, then numbered
on a clash. `Config.SchemaName` picks the name instead: return `""` to keep the default
for a type. A chosen name is numbered on a clash, and is restricted to the
characters a component name allows.

### XML bodies

A media type of `application/xml`, `text/xml` or ending in `+xml` is described by
`xml` tags instead of `json` ones, as a form media type is by `form` tags (the
component is named with an `_xml` suffix): `xml:"name"` names the property,
`xml:",attr"` marks an attribute, `xml:"items>item"` a list wrapped in an element,
`xml:"-"` skips the field and `omitempty` makes it optional. An `XMLName xml.Name`
field with a tag names the root element. Fields that are no element of their own
(`,any`, `,comment` and `,innerxml`) are left out.
