---
id: openapi
---

# OpenAPI [Beta]

OpenAPI middleware for [Fiber](https://github.com/gofiber/fiber) that generates an OpenAPI specification from the routes registered in your application.

It supports OpenAPI 3.0.x, 3.1.x and 3.2.x: set `OpenAPIVersion` to a release
such as `"3.0.3"`, `"3.1.0"` (the default) or `"3.2.0"`. `New` panics on any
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
func Learn(app *fiber.App, config ...Config)
func WithErrors(statuses ...int) TypedOption
func WithStrictBody() TypedOption
func WithStrict() TypedOption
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

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/openapi"
)
```

### Quick start

Register the middleware after your routes. By default it serves the document at
`GET /openapi.json` and a Swagger UI page at `GET /swagger`:

```go
app.Use(openapi.New())
```

`/swagger` renders the document:

![Swagger UI page served by the OpenAPI middleware, listing the documented operations grouped by tag](./img/openapi-swagger-ui.png)

Undocumented routes still get a summary from the handler name, a tag from the
group or the path and `application/json` responses. The helpers below refine
these defaults; see [Behavior and defaults](#behavior-and-defaults).

The document is built on the first request, cached, and rebuilt without a
restart when the route table changes or when a route reaches the date on which
its [`deprecation`](./deprecation.md) middleware deprecates it.

To have routes documented from what their handlers read and answer, call
`openapi.Learn(app)` before you register them. As requests come in, each route
documents the structs it [binds](#documented-from-what-handlers-bind), the
values it [reads](#documented-from-what-handlers-read) by name and the responses
it [sends](#documented-from-what-handlers-answer):

```go
app := fiber.New()
openapi.Learn(app)
app.Post("/users", func(c fiber.Ctx) error {
    var in CreateUser
    if err := c.Bind().WithAutoHandling().Body(&in); err != nil {
        return err
    }
    return c.Status(fiber.StatusCreated).JSON(User{ID: 1, Name: in.Name})
}) // documents the CreateUser body, a 201 with User and a 400
app.Use(openapi.New())
```

### Document metadata

Set the API's title, version, contact, license, servers, tags, external docs and
reusable components:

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

`SecuritySchemes` go under `components.securitySchemes`, and `Security` sets the
document-level requirement that every operation inherits:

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

Each scheme appears in the UI's **Authorize** dialog:

![The Swagger UI Authorize dialog listing an apiKey scheme with its header name and a bearerAuth HTTP scheme](./img/openapi-authorize.png)

### Customize the Swagger UI

Change the document and UI paths, the CDN asset URLs and the options passed to
`SwaggerUIBundle`:

```go
app.Use(openapi.New(openapi.Config{
    Path:             "/spec.json",
    UIPath:           "/docs",
    SwaggerStylesURL: "https://cdn.example.com/swagger-ui.css",
    SwaggerBundleURL: "https://cdn.example.com/swagger-ui-bundle.js",
    SwaggerPresetURL: "https://cdn.example.com/swagger-ui-standalone-preset.js",
    SwaggerOptions: map[string]any{
        "docExpansion": "list",
        "deepLinking":  true,
    },
}))
```

`SwaggerOptions` is merged into the `SwaggerUIBundle` call, so any Swagger UI
option works. `"filter": true` and `"docExpansion": "full"`, for example, add a
tag filter box and expand every operation on load:

![Swagger UI with a filter box narrowing the page to the catalog tag, with its operations expanded on load](./img/openapi-swagger-options.png)

`validatorUrl` defaults to `null`, since Swagger UI's validator badge would
otherwise send the document's URL to `validator.swagger.io`. To serve the assets
yourself, see [Offline and air-gapped deployments](#offline-and-air-gapped-deployments).

`DisableUI` serves the document without the Swagger UI page.

#### OAuth2 redirect page

Swagger UI's authorization code flow opens a popup that must land on a page of
your origin. `OAuth2RedirectPath` serves that page and points Swagger UI at it;
register the same path as your identity provider's redirect URI. A strict
policy can allow the page's one inline script with
`openapi.OAuth2RedirectScriptCSPSource`. `OAuth2RedirectPath` is ignored with
`DisableUI`.

### Offline and air-gapped deployments

The middleware serves the document itself, but the UI page loads its assets
from a CDN by default, each checked against its
[Subresource Integrity](https://www.w3.org/TR/SRI/) hash so that a changed file
on the CDN does not run on your origin. An asset from any other URL loads
without a hash. In an air-gapped network or under a strict
`Content-Security-Policy` those requests fail and the page stays blank, so
vendor the assets and point the config at your copies.

1. Download the pinned version:

   ```bash
   mkdir -p public/swagger-ui
   npm pack swagger-ui-dist@5.36.0
   tar -xzf swagger-ui-dist-5.36.0.tgz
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
           SwaggerStylesURL: "/swagger-ui/swagger-ui.css",
           SwaggerBundleURL: "/swagger-ui/swagger-ui-bundle.js",
           SwaggerPresetURL: "/swagger-ui/swagger-ui-standalone-preset.js",
       }))
       log.Fatal(app.Listen(":3000"))
   }
   ```

3. Check that the page references nothing external. This should print nothing:

   ```bash
   curl -s http://localhost:3000/swagger | grep -o 'https\?://[^"]*'
   ```

:::caution Override all three
An empty URL means "use the default", not "disable": each of the three fields
you leave unset still points at the CDN.
:::

#### Content-Security-Policy

The Swagger UI page has one inline script, identical on every page. Allow it by
hash with `openapi.UIScriptCSPSource` instead of `'unsafe-inline'`:

```go
c.Set(fiber.HeaderContentSecurityPolicy,
    "script-src 'self' https://unpkg.com "+openapi.UIScriptCSPSource)
```

### Domain routers

Registered on a [`Domain`](../api/app.md#domain) router, the middleware serves
the document and the Swagger UI page only for that host, on any port:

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

Every document describes the whole application, whatever host serves it; use
`Filter` to narrow it. A domain router's routes carry an operation-level
`servers` entry naming their host, so **Try it out** requests reach it. The
documentation helpers, recognized middleware and `Hidden` work on domain routers
as on the app.

OpenAPI allows one operation per path and method: when several hosts register
the same one, the document describes the first registration and lists every
host in its `servers`.

### Document a route

Wrap a route's registration in `openapi.Doc` and chain the helpers on the
`*openapi.RouteDoc` it returns. `Doc` takes the result of any registration
(`app.Get(...)`, `group.Post(...)`, `app.Domain(...).Put(...)` or
`app.RouteChain(...).Get(...)`) and panics on any other value. Given a `Group`,
it documents the group's latest registration; given the `App`, the app's latest
registration through any router, groups included. Each helper returns the same
`*RouteDoc`:

```go
openapi.Doc(app.Get("/users/:id", getUser)).
    Summary("Get a user").
    Returns(fiber.StatusOK, User{})
```

`Doc` returns its own builder, so `Name` or another registration cannot follow a
helper. Name the route before wrapping it:

```go
openapi.Doc(app.Get("/users/:id", getUser).Name("getUser")).Summary("Get a user")
```

The shortest way is to hand the route the Go types it binds: `Accepts` documents
the request body, `Returns` a response and `Params` the parameters of one
location, each from a struct:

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

The model provides:

- Components: a named struct, nested ones included, is emitted once under
  `components.schemas` and referenced with `$ref`; an anonymous struct is
  inlined. Of two types sharing a name, the second is package-qualified
  (`billing.User`).
- Constraints: `validate` tags become schema constraints; see
  [Validate rules](#validate-rules).
- Parameters: `Params` reads the `query`, `header`, `cookie` and `uri` tags
  `Bind` reads, skipping fields tagged for another location. An untagged field
  is documented under its Go name, which `Bind` matches; `Typed` documents
  tagged fields only (see [Typed routes](#typed-routes)). Of the fields `Bind`
  finds under one name, any but a cookie's in any case, only the one it fills is
  documented: a struct's own field, the first of them, before one an embedded
  struct promotes, and none when two of its embedded structs promote the name,
  at any depth. Except for cookies, an embedded struct takes its type's name or
  the name in its tag, so `struct{ Page }` hides a `page` field inside `Page`.
  `Bind` also reads the fields of the struct under that name, but not from
  headers. An embedded pointer that leads back to its own struct is read only
  under that name. The fields of an embedded pointer to an unexported
  struct (`struct{ *page }`) are left out, since `Bind` cannot allocate that
  struct and ignores them. A field is required when a `validate` rule or its tag's
  `required` option (`query:"page,required"`) makes `Bind` reject a request
  without it. A `Parameter` of the same name overrides the model. `Params`
  panics on a model that is not a struct and on the `querystring` location. See
  [Parameters and forms](#parameters-and-forms) for nested fields and the types a
  parameter can hold.
- Media types: `DefaultConsumes` and `DefaultProduces` unless given. Fields have
  the names the format's decoder reads. Forms use `form` tags, XML uses `xml`
  tags, and CBOR uses `cbor` tags, then `json` ones. MessagePack reads only
  `msgpack` tags, so a field without one keeps its Go name. A struct used for
  several formats gets a component for each, with the suffix `_form`, `_xml`,
  `_cbor` or `_msgpack`; one a parameter refers to gets `_query`, `_header`,
  `_cookie` or `_uri`. A CBOR body shares the JSON component unless the struct
  reaches a `cbor` tag or a type that CBOR writes differently, and then has a
  `_cbor` component for each struct in it; see [CBOR bodies](#cbor-bodies). For
  the types of a MessagePack body, see [MessagePack bodies](#messagepack-bodies).
- Nullability: pointer fields are nullable, spelled for the document's
  version, and so are the pointer elements of a list or map, such as the items
  of a `[]*string`. Slice and map fields are not, though a nil one marshals as
  `null`; see [Supported types](#supported-types).

:::caution Maps are raw schemas
A `map[string]any` where a schema is expected is the schema itself, not
reflected: `Returns(201, map[string]any{"id": 1})` publishes `{"id": 1}`, an
invalid schema. Pass a struct or a real schema map.
:::

Any helper that takes a schema accepts a Go value instead, so
`Parameter("filter", openapi.ParamInQuery, false, ListFilter{}, "")` works too.
The location argument of `Parameter`, `ParameterWithExample` and `Params` is an
`openapi.ParamLocation`: `ParamInPath`, `ParamInQuery`, `ParamInHeader`,
`ParamInCookie`, or `ParamInQuerystring` (3.2), which only `Parameter`,
`ParameterWithExample` and `AddParameter` take (`Params` panics on it). A
constant such as `"query"` converts implicitly; a `string` variable needs
`openapi.ParamLocation(s)`, and `ParamLocation.Normalize` returns the
lowercase, trimmed form the helpers compare. For full control, `Summary`,
`Description`, `RequestBody`, `Parameter`, `Response`, `Tags`, `Deprecated`,
`Produces` and `Consumes` remain, and the `*WithExample` helpers set schemas and
examples (including `$ref`) explicitly:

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

OpenAPI requires each entry of an `examples` map to be an Example Object: an
entry that already is one (`summary`, `description`, `value`, `externalValue` or a
`$ref`) is used as is, and any other value, such as `{"name": "bob"}` above,
becomes the `value` of one. Given both an `example` and an `examples` map, a
helper writes only `examples`, as OpenAPI allows one of the two.

A similar operation that also documents a `Location` header with
[`ResponseHeader`](#response-headers), expanded in the UI, shows where each
helper lands:

![An expanded operation in Swagger UI showing the request body example, the response schema and the documented Location response header](./img/openapi-operation-detail.png)

### Per-operation security

Attach security requirements to one operation. Several requirements combine
with OR, and a route with its own requirements gets none inferred from the
middleware on its path:

```go
openapi.Doc(app.Get("/users", listUsers)).
    Security(map[string][]string{"bearerAuth": {}})
```

Two spellings document an open route, with different meanings. `Security()`
with no argument writes `security: []`: the route needs no authentication,
whatever the document-level default or the middleware chain suggests. An empty
requirement, `Security(map[string][]string{})`, writes `security: [{}]`:
authentication is optional, so a caller may or may not present credentials.

```go
// Behind a keyauth middleware that skips this route, and public.
openapi.Doc(app.Get("/health", health)).Security()
```

### Advanced parameters

`AddParameter` takes a full `openapi.RouteParameter`, with the serialization
fields (`Deprecated`, `Style`, `Explode`, `AllowEmptyValue`, `AllowReserved`)
that `Parameter` and `ParameterWithExample` lack:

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
`query`; `simple` for `header`; `form` or `cookie` for `cookie`; none for
`querystring`, which its `Content` describes. Any other panics, in
`AddParameter` and in the parameters of `Defaults`, `PathItems` and
`Middleware`. The `cookie` style is new in OpenAPI 3.2, so older documents
leave it out and the parameter gets their default, `form`, which explodes by
default like `cookie`.

### Path parameter constraints

Path parameters come from the route pattern, and a
[route constraint](../guide/routing.md#constraints) narrows their schema without
an `AddParameter` call:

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
| `datetime(layout)` | `{"type": "string"}`, plus `format` for the `date` (`2006-01-02`) and `date-time` (RFC 3339) layouts. `15:04:05` gets none, as the `time` format requires an offset |
| `regex(p)` | `{"type": "string", "pattern": "p"}`, published as written; clients check it against one path segment. A pattern containing `/` is left out, as no segment can match it, and so is one with Go-only syntax that has no ECMA-262 equivalent (inline flags such as `(?i)`, `(?P<name>…)`, `\A`, `\z`, `\Q…\E`, `\pL`, script names such as `\p{Greek}`, POSIX classes) |
| `minLen(n)` / `maxLen(n)` / `len(n)` / `betweenLen(a,b)` | `{"type": "string"}` with `minLength` / `maxLength`; a negative lower bound restricts nothing and is left out, and a negative upper bound, which no value meets, becomes `"not": {}` |
| `min(n)` / `max(n)` / `range(a,b)` | `{"type": "integer"}` with `minimum` / `maximum` |

The UI renders the derived schema:

![An operation in Swagger UI whose path parameter is typed as string with uuid format, derived from a guid route constraint](./img/openapi-path-constraints.png)

Chained constraints (`:id<int;min(5)>`) are merged, and a custom constraint
leaves `{"type": "string"}`. The router enforces every bound of a chain, so the
tightest is documented whatever the order: the largest lower bound and the smallest
upper bound (`min(1);min(9)` documents `"minimum": 9`). An `AddParameter` schema
for the same name wins, even a plain `{"type": "string"}`; leaving `Schema` out
keeps the derived one.

The length constraints count bytes at runtime, while `minLength`/`maxLength`
count characters, so the bound is approximate for non-ASCII values.

### Response headers

`ResponseHeader(status, name, description, schema)` documents a response header
for a status, creating the response if needed:

```go
openapi.Doc(app.Post("/users", createUser)).
    Response(fiber.StatusCreated, "Created", fiber.MIMEApplicationJSON).
    ResponseHeader(fiber.StatusCreated, "Location", "URL of the created user", map[string]any{"type": "string"})
```

### Error responses

`Errors` documents a route's error responses by status, and `ErrorsFrom` those
it answers with when it returns the given errors. Both use the config's error
media type and schema (`ErrorProduces` and `ErrorSchema`, or the `Problem` of
[`ProblemDetails`](#problem-details-rfc-9457)) to match what the app's error
handler writes:

```go
var ErrUserNotFound = fiber.NewError(fiber.StatusNotFound, "No user has this ID")

openapi.Doc(app.Get("/users/:id", getUser)).
    Returns(fiber.StatusOK, User{}).
    Errors(fiber.StatusForbidden).   // described as "Forbidden"
    ErrorsFrom(ErrUserNotFound)      // a 404 described as "No user has this ID"
```

What an error documents:

- an `openapi.ErrorDocProvider` (`ErrorDocs() []openapi.ErrorDoc`): the
  statuses and descriptions it lists, for a domain error that stands for several
  statuses or that the error handler answers with a status it does not carry;
- an `*openapi.ProblemError`: its status and title;
- a `*fiber.Error`: its code, and its message unless that is the status text;
- a validator's error (`validator.ValidationErrors`, as a `StructValidator`
  returns it): the validation failure, a `400` with `ProblemDetails` (as
  `ProblemErrorHandler` answers it) or a `500` without (as the default error
  handler does);
- any other error: a `500`, as an error handler answers it, without its message,
  which is internal.

Descriptions of one status are joined with semicolons. The route's own response
for a status wins, though recognized middleware still adds its headers, such as
`WWW-Authenticate` on a `401`. Unlike `Response`, `Errors` and `ErrorsFrom` keep
the default `200` of a route that declares no other response. Both panic on a
status outside 400 to 599, and `ErrorsFrom` on a nil error.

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

Status `0` addresses the OpenAPI `default` response, which covers every status
code not listed. The response helpers accept it; the error helpers (`Errors`,
`WithErrors`) take only 400 to 599:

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

An empty description keeps an earlier call's or falls back to the status text
(`"OK"`, `"Not Found"`, or `"Default response"` for `0`). A later call for the
same status keeps its headers and links, replacing its body only when it
documents a new schema or example.

### Per-media-type content

`RequestBodyContent` and `ResponseContent` take a map of media type to
`openapi.RouteMediaType`, so each media type can have its own schema, example and
`encoding`:

```go
openapi.Doc(app.Post("/users", createUser)).
    RequestBodyContent("User payload", true, map[string]openapi.RouteMediaType{
        fiber.MIMEApplicationJSON: {Schema: User{}},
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
(`"xml": map[string]any{"name": "invoice"}`) naming the root element; without
one, Swagger UI has no element name and renders a placeholder comment instead of
an example.
:::

`RouteParameter.Content` does the same for a parameter whose value is not a plain
scalar, such as a JSON-encoded query parameter. A Parameter Object has either
`schema` or `content`, never both, so setting `Content` discards the parameter's
`Schema`/`SchemaRef`:

```go
openapi.Doc(app.Get("/users", listUsers)).
    AddParameter(openapi.RouteParameter{
        Name: "filter",
        In:   "query",
        Content: map[string]openapi.RouteMediaType{
            fiber.MIMEApplicationJSON: {Schema: Filter{}},
        },
    })
```

### Operation external docs & extensions

`OperationExternalDocs` sets the operation's `externalDocs` and panics on an
empty URL, which the External Documentation Object requires. `OperationExtension`
shallow-merges other operation fields (usually `x-*` extensions), but a key the
generator already wrote, such as the `servers` of a `Domain` route, wins. Use
`OperationServer` and `Callback` (below) for servers and callbacks:

```go
openapi.Doc(app.Get("/users", listUsers)).
    OperationExternalDocs("More info", "https://docs.example.com/list-users").
    OperationExtension(map[string]any{
        "x-rate-limit-tier": "standard",
    })
```

### Typed routes

A plain handler hides the types it works with, so `openapi.Typed` registers a
route from a handler that takes its request as a struct and returns its response
as one, and documents the route from both types.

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

Fields tagged `uri`, `query`, `header` and `cookie` become parameters, the
others the request body, and `*User` the success response. A `GET`, `HEAD`,
`TRACE`, `OPTIONS` or `CONNECT` route never binds or documents a body, whatever
`DocumentGetBodies` says. The body is documented as JSON, or as a form or XML
body when only `form` or `xml` tags bind it (a field tagged
`json:"-" form:"name"` is a form field).

- Binding: each field is filled only from the source it is tagged for. Unlike
  `c.Bind().All`, no field is matched by its Go name in another source, so a
  header, cookie or query parameter cannot set a body field such as `IsAdmin`.
  Each source decodes only its own fields, so a key named after another
  source's field, such as `ID` in the JSON body for a `uri:"id"` field, is
  ignored, not rejected. An embedded struct that is tagged for a parameter and
  not for the body is that parameter, so the body fills none of its fields.
  This holds in nested values too: a nested struct's
  parameter-only fields are left out of the type the body decodes into, or,
  where that type is kept (one with its own `UnmarshalJSON`, or
  `UnmarshalJSONFrom` with Go 1.27, one a recursive type reaches again, or one
  embedding an unexported struct), cleared after decoding, promoted fields
  included. A request that does not bind or validate
  gets a `400`, unless the binder returns its own `*fiber.Error`, such as the
  `422` for a body whose `Content-Type` it cannot decode. A route that binds a
  body or parameters documents that `400` with or without a `StructValidator`,
  since binding alone fails on a missing `required` field, a value that does
  not parse, or a malformed body or key. That includes a route that binds only
  plain strings from the path, which answers the `400` only when
  `binder.SetParserDecoder` makes the decoder stricter.
- A field tagged for several sources, such as `uri:"id" json:"id"` in a struct
  that several routes share, takes the path's value on a route that has the
  parameter, whatever the value: a `0` too, and the empty value of an optional
  parameter the request leaves out. The body, the query, a header or a cookie
  cannot replace it, so the handler gets the value a middleware checked with
  `c.Params`. On a route without the parameter, the first of the body, the query,
  the headers and the cookies that gives a value other than zero fills the field.
  When two fields name one parameter, the path fills the first, as `c.Bind` does,
  and the other one is a field of the body. That goes for the fields of two
  embedded structs too, in the order of the embeds.
- Forms: only the form binder reads the `required` option of a `form` tag. A route
  documented as a form with such a field therefore takes forms only: it answers
  `415` to a JSON, XML, CBOR or MessagePack body, also if the field has a tag for
  that format, and `400` to a request without a body. The `415` is documented. To
  take other formats too, check the field with a `StructValidator` instead. A
  route with a `json` tag on a body field is documented as JSON, so it takes both,
  and only a form has to have the field. A field behind a pointer is not required,
  unless the pointer is.
- Files: a `*multipart.FileHeader` field, or a slice of them, is filled from the
  file parts of a form only. A JSON, XML, CBOR or MessagePack body leaves it
  empty, and a strict JSON body that names it answers `400`, except in a type that
  is kept (see above), where the field is cleared.
- Custom binders: the two rules above hold for the built-in formats. A binder
  registered with `RegisterCustomBinder` has to check for itself that a required
  form field is there and that a file was uploaded.
- Shared Go names: two embedded structs can each declare a field of the same Go
  name under different tags, such as `query:"page_by"` and `query:"sort_by"`.
  Both are filled.
- Shared body names: fields of one struct that share a name in a format follow
  that format's decoder. A form fills the first of them, JSON the only one named
  by a tag or else none, and XML refuses the body when JSON reads the fields.
- Response: JSON with the status from `WithStatus` (`200` by default, or one the
  response picks; see [Statuses](#statuses)), or a media type `WithProduces`
  negotiates (see below). An `Empty` response type answers with no body (`204`
  by default).
- Options: `WithMiddleware` runs handlers before the typed one. `Typed`
  returns the route's `*RouteDoc`, so `Summary`, `Tags` and the other helpers
  chain on it.

#### Statuses

`WithStatus` lists the statuses a typed route answers with, each documented with
the response type; the first is the default. A response type implementing
`openapi.StatusCoder` picks one per request, `0` meaning the default:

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

A status without a body (`1xx`, `204`, `205`, `304`) is answered without one. An
unlisted status is still sent, but it is only documented once
[`openapi.Learn`](#documented-from-what-handlers-answer) has seen it. A status
outside 100 to 599 makes the route answer `500`. Several `WithStatus` options
add up; the first status of the first one is the default. `Typed` panics on a
listed status outside 100 to 599 and on `WithStatus()` with none.

#### Response media types

`WithProduces` lists a typed route's media types in order of preference and
documents the response under each (XML from the `xml` tags, as a `_xml`
component):

```go
openapi.Typed(app, fiber.MethodGet, "/users/:id", getUser,
    openapi.WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
```

With more than one, the route picks the first that `Accept` accepts (the first
listed when there is no `Accept`) and sets `Vary: Accept`. If `Accept` accepts
none, it answers `406 Not Acceptable` before binding or running the handler, so
an unacceptable `POST` changes nothing; the `406` is documented with the error
media type and schema. A route with one media type ignores `Accept`, and an
`Empty` response negotiates nothing.

| Format | Media types | Encoder |
|:-------|:------------|:--------|
| JSON | `application/json`, any `+json` type | `JSONEncoder` |
| XML | `application/xml`, `text/xml`, any `+xml` type | `XMLEncoder` |
| CBOR | `application/cbor`, any `+cbor` type | `CBOREncoder`, which must be configured |
| MessagePack | `application/msgpack`, `application/vnd.msgpack`, `application/x-msgpack` | `MsgPackEncoder`, which must be configured |

The `Content-Type` is the media type as listed, except that plain
`application/json` and `application/xml` get `; charset=utf-8`. `Typed` panics
on any other media type, on one listed twice, and on XML for a response that is
not a struct, as a slice or map has no root element. That check sees only the
response type: a struct with a field `encoding/xml` cannot write, such as a map,
passes it and fails with a `500` when its XML is encoded, after the handler ran.

#### Strict bodies

`WithStrictBody` makes a typed route reject a JSON body with a field its request
type lacks, nested structs included, or with data after the JSON value. It
answers `400` (with the field under `errors`; see
[Validation errors](#validation-errors)) and documents its body schemas with
`additionalProperties: false`, so clients and server agree:

```go
openapi.Typed(app, fiber.MethodPost, "/users", createUser, openapi.WithStrictBody())
```

- The body is decoded with `encoding/json` and `DisallowUnknownFields`, not the
  app's `JSONDecoder`. A body that is not JSON (a `+json` type counts) gets
  `415`, so a client cannot skip the check by sending a form.
- A key named after a parameter field, such as `ID` for a `uri:"id"` field, is
  unknown: a lenient typed route ignores it, a strict one rejects it. The
  exception is a nested type decoded as is rather than rebuilt without its
  parameter fields (one with its own `UnmarshalJSON`, one a recursive type
  reaches again, or one embedding an unexported struct): it accepts such a key
  and clears its value after decoding, so the route still never sees it.
- The schemas get their own components (`User_strict`, or
  `CreateUser_request_strict` for a body without its parameter fields), so the
  same types elsewhere are documented as before. Three kinds of type stay
  unmarked: one with its own `UnmarshalJSON`, which decodes its own fields; one
  with its own schema (`SchemaProvider`, `TypeSchemas`), which describes itself;
  and the models a custom schema names, where `allOf` would make a strict schema
  reject the fields of its other parts.
- The route documents a `400` and a `415`, with or without a `StructValidator`.

`Typed` panics when the route has no JSON body: a `GET`, `HEAD`, `TRACE`,
`OPTIONS` or `CONNECT` route, a request type without body fields, or one bound
from a form or XML.

`WithStrict` also rejects a query parameter the request type has no field for,
answering `400` with each under `errors`, and makes a JSON body strict as
`WithStrictBody` does. It needs no body, so it suits a `GET` route:

```go
openapi.Typed(app, fiber.MethodGet, "/users", listUsers, openapi.WithStrict())
// GET /users?page=2&admin=1 → 400: "admin" is not a parameter of the route
```

Query names match as the binder matches them: case-insensitively, by the name
before a `[` or `.`, so `ids[]=1` and `filter[name]=x` reach the fields `ids`
and `filter`. The binder's bracket rules apply: an empty `[]` is dropped at the
end of a key (`limit[]=2` is `limit=2`) and matches nothing elsewhere
(`li[]mit=2`), a key with unmatched brackets
(`limit[=2`) is rejected as unknown, and what follows the name must suit its
field, so a nested key (`filter[name]`, `filter.name`, `items[0]`) needs a map,
a struct or a list of them, and `q.typo` for a plain string is rejected, as the
binder would ignore it. The route documents the `400`. Only the request type's
fields count: a query parameter documented elsewhere (`AddParameter`,
`Defaults`, `PathItems`, or a `keyauth` key read from the query) is still
rejected.

#### Validation

A typed route validates its request with the app's `StructValidator` after
binding and the request transform, as `c.Bind()` does. The same `validate` tags
build the documented schema (see [Validate rules](#validate-rules)), so one set
of tags drives both the document and the checks:

```go
type structValidator struct{ validate *validator.Validate }

func (v structValidator) Validate(out any) error { return v.validate.Struct(out) }

app := fiber.New(fiber.Config{
    StructValidator: structValidator{validate: validator.New()},
    ErrorHandler:    openapi.ProblemErrorHandler,
})
```

A failure gets a `400` whose `errors` name each field as the client sent it (see
[Validation errors](#validation-errors)). A rule only in the schema, such as an
`openapi` tag's `enum:` or `pattern:` or a `SchemaProvider`, is documented but
not enforced: repeat it as a `validate` rule, or check it in a
[request transform](#transforms).

#### Error responses of a typed route

`WithErrors` and `WithErrorsFrom` document a typed route's error responses as
[`Errors` and `ErrorsFrom`](#error-responses) do:

```go
openapi.Typed(app, fiber.MethodGet, "/users/:id", getUser,
    openapi.WithErrors(fiber.StatusForbidden),
    openapi.WithErrorsFrom(ErrUserNotFound, ErrUserSuspended))
```

#### Transforms

A request type implementing `openapi.RequestTransformer` is changed after binding
and before validation, and a response type implementing
`openapi.ResponseTransformer` before encoding:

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

A type can also get its transform from an embedded pointer. If that pointer is
`nil`, as when a request leaves out all of its fields, the transform has no value
to run on and the route answers `500`. Declare the transform on the outer type
and check the pointer there when the fields are optional.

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
transform, encoding. A `nil` response from the handler is not transformed. A
transform's error is returned as is: a `*fiber.Error` or an
`*openapi.ProblemError` chooses the status, and any other error reaches the
app's error handler as a `500`. `Typed` panics when an option's transform is for
a different type than the route's.

A struct used as a request body leaves out its parameter-only fields. If that
makes it differ from the same type used as a response, the body gets its own
component with a `_request` suffix, as does every struct holding it, since its
reference changes too. Which fields are parameter-only depends on the body's
media type: a field tagged `json:"value" query:"v"` is in a JSON body but a
parameter for a form or XML body. The JSON content of a parameter keeps these
fields, and gets a component with a `_parameter` suffix if it differs from the
response.

A request body also leaves out the fields of an embedded pointer to an unexported
struct. No decoder can allocate that struct, so a typed route never fills them
either. A response still has them. To bind them, embed the struct by value or
export its type.

### Typed event streams

`openapi.TypedSSE` registers a `GET` route that streams Server-Sent Events with
the [`sse` middleware](./sse.md) and documents its events. `events` maps each
event name to a value of its data's type, and the handler sends values through
an `*openapi.SSESender`, which names each event by its data's type:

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
  starts, as on a [typed route](#typed-routes), so a bad request gets a `400`,
  not a stream; `WithStrict` rejects undeclared query parameters.
- `Send` writes strings, byte slices and `json.RawMessage` as is and other values
  as JSON, so a `[]byte` event is documented as a string and a `json.RawMessage`
  one with an empty schema. A pointer to one of those, at any depth, is sent as
  the value it points to; other data is encoded as given, so a `MarshalJSON` on a
  pointer receiver applies. A nil pointer returns `openapi.ErrNilEventData`, and
  an event type that is a pointer to itself panics. `Send` returns
  `openapi.ErrUnknownEvent` for data of a type no event has, and the stream's
  error once the stream has ended, such as when the client left.
- The status and headers are sent when the stream opens, before the handler
  runs, so a handler's error cannot become an HTTP error; the stream's `OnClose`
  receives it. `WithErrors` documents the answers given before the stream opens.
  `Stream()` returns the `*sse.Stream`, for comments, the retry delay,
  `LastEventID` and the stream's context.
- `WithSSEConfig(sse.Config{...})` sets the stream's retry delay, heartbeat,
  write timeout, `OnClose` and the rest; `TypedSSE` sets its `Handler`.
- The `200` is documented as `text/event-stream` whose items are one of the
  events: an object with the event name (`event`, an `enum` of one), its data's
  schema (`data`, a component for a struct), `id` and `retry`. OpenAPI 3.2
  writes it as `itemSchema`, earlier versions as an array of those items, as for
  any [streaming response](#streaming-responses-openapi-32). A single event needs
  no `oneOf`.

`TypedSSE` takes `WithMiddleware`, `WithStrict`, `WithRequestTransform`,
`WithErrors` and `WithErrorsFrom`. It panics on `WithStatus`, `WithProduces`,
`WithResponseTransform` or `WithStrictBody`, which shape a response or a body;
on no events; on an event name that is empty, has a line break or has
surrounding spaces (which the stream would trim); on a nil value; and on two
events of the same type, as a sent value could not name its event.

### Problem details (RFC 9457)

`openapi.ProblemErrorHandler` answers every error with an
[RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem details document
(`application/problem+json`), and the OpenAPI document describes error responses
with the matching schema:

```go
app := fiber.New(fiber.Config{ErrorHandler: openapi.ProblemErrorHandler})
app.Use(openapi.New())
```

Some middleware answers a request itself, and those responses never reach the
error handler. The `401` of `keyauth`, `basicauth` and `contrib/jwt` and the
`429` of `limiter` are plain text, so they are documented as text. If you set a
handler of your own (`ErrorHandler`, `Unauthorized` or `LimitReached`), it can
return an error for the app to answer, so they are documented as problem
details. The `503` of `timeout` is documented as both: it is text when the
middleware gives up on the handler, and problem details when the handler returns
a timeout error in time.

Set `ProblemDetails` if the middleware cannot see that your app writes problem
details, for example because your own error handler calls `ProblemErrorHandler`.
Every error response is then described with the schema. The error handler of a
mounted app is not checked. Declare the errors on that app's routes, or in
`Defaults`.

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

A status outside 100 to 599 is answered as `500`, and the `status` member always
equals the status sent. To set the problem type, detail or extension members, a
handler returns a `ProblemError`:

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
the route returns an `*openapi.ValidationError` and the handler lists the failed
fields, each named as the client sends it: its body path by its `json` tags (or
the tags of the body's format), or the parameter's name, with `in` saying where
it is read from. A field nested in a parameter is named as the binder reads it:
`filter[min_price]` in the query, `filter.min_price` in a header or a cookie. A
field several sources bind is named after the one that supplied its value, so a
field tagged `json:"email" query:"e" header:"X-Email"` that only the header set
is reported as `X-Email` in `header`; a field no source set is named by its first
parameter tag:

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

The fields come from an error shaped like go-playground/validator's
`ValidationErrors`: a slice of values with `Tag`, `Param`, `Field` and
`StructNamespace` methods. Fiber does not depend on that package, so any
validator returning that shape works. Field values are never written, and a
validator error of another shape stays a plain `400` with its message as the
`detail`.

`ValidationError` wraps both the `400` `*fiber.Error` the route answered with
before, so fiber's default error handler still writes `Bad request: …` as text,
and the validator's error, for `errors.As`. Its `Fields` hold the `openapi.FieldError`
entries (`Field`, `In`, `Rule`, `Param`, `Detail`).

Only the first 100 fields that failed are listed, in the order the validator
reported them. For a request with that many, the text names these fields too,
instead of the validator's message.

A plain handler returning what `c.Bind()` returned gets the same `400`, with
fields named by the validator's `Field` (the struct field name, or what a tag
name function gives) and no `in`. The `Problem` schema documents `errors`.

### Documented from what handlers bind

A handler that reads its input with the binder, such as `c.Bind().Header(&h)`,
documents that input once [`openapi.Learn`](#learned-at-run-time) has
seen the bind. Call it during setup, on the root app:

```go
type OrderHeaders struct {
    TenantID string `header:"X-Tenant-Id,required"`
    Region   string `header:"X-Region"`
}

func CreateOrder(c fiber.Ctx) error {
    var h OrderHeaders
    if err := c.Bind().WithAutoHandling().Header(&h); err != nil {
        return err
    }
    …
}

app := fiber.New()
openapi.Learn(app)
app.Post("/orders", CreateOrder)
app.Use(openapi.New())
```

Once a request has reached the bind, `POST /orders` documents `X-Tenant-Id` as
a required header, `X-Region` as an optional one, and a `400`. Every handler
the route is registered with counts, in the order they run. A bind is
documented as the matching helper documents its struct:

| Bind | Documented as |
|:-----|:--------------|
| `Header`, `Cookie`, `Query`, `URI` | `Params` with the header, cookie, query or path location |
| `JSON`, `XML`, `CBOR`, `MsgPack` | `Accepts` under the media type it decodes |
| `Form` | `Accepts` under `application/x-www-form-urlencoded` and `multipart/form-data` |
| `Body` | `Accepts` with no media type: the route's `Consumes`, else `DefaultConsumes` |
| `All` | split by tags as a [typed route](#typed-routes) splits its request: tagged fields as parameters, the rest as the body |

:::caution Binds publish what they read
Learning publishes every struct that the app's handlers and `Use` middleware
bind, once a request has reached the bind: the headers, cookies, query
parameters and body fields they read, internal ones included, such as a header
only a gateway sets, also in middleware you did not write. Tag a field
`openapi:"-"` to keep it out of every document; it is still bound and
validated. `Learn` has no setting that leaves out one type or one
route. The only way is `openapi:"-"` on the struct's fields, which needs a
struct whose source you can change.
:::

A bound body is not documented on a `GET` or `HEAD` route unless
`DocumentGetBodies` is set, and `All` documents no body for a method that takes
none, as a typed route does. For a struct with a
[`binding_source`](../api/bind.md#custom-precedence) tag, `All` documents only
the sources the tag lists, which are all it binds, and nothing for a tag it
rejects, as it then fails every request.

What the route declares and what its handlers bind add up, location by location:
a bound header does not hide a header the route declares. When both document a
parameter of the same name and location, the route's own declaration
(`Parameter`, `AddParameter`, `Params` or a typed route's request) wins, then
the parameters of [recognized middleware](#recognized-middleware), then the
binds, and `Defaults` last. A parameter that `PathItems` declares for the path
wins over binds and over what a recognized middleware reads. Among the binds,
those of a later handler replace those of an earlier one, whichever a request
reached first. A struct that several handlers bind the same way counts for the
first of them: with handlers that bind `A`, `B` and then `A` again, `B` wins a
clash. A header's name matches in any case, as HTTP compares header names, so a
bound `X-Tenant` and a declared `x-tenant` are one parameter, under the winner's
spelling; the names of the other locations match as written. The request body is
one schema: the route's own body wins, else the first body its handlers bind,
those of the `Use` handlers in front of it first. If one handler binds several
bodies, JSON comes first.

The binds of a `Use` handler apply to every route its prefix covers, at a
segment boundary: `app.Use("/api", mw)` documents the binds of `mw` on
`/api/orders` but not on `/apiary`, and `DisableMiddlewareInference` does not
stop them. They come before the binds of the route's own handlers, so the
handler closest to the route wins a clash. A prefix with an optional segment
covers no route: `app.Use("/api/:version?", mw)` runs `mw` before
`/api/v1/orders`, but documents its binds on no route, so declare them on the
routes.

The `400` of a failed bind is documented when the route answers it:

- A bind with auto handling (`WithAutoHandling`) answers a request that does
  not bind with a `400` itself, so the route documents a `400` (`Bad Request`,
  with `ErrorSchema`) unless it, or a `Defaults` entry, declares one.
  `DisableValidationResponses` does not remove it.
- With a `StructValidator`, bound input counts as input: the route gets the
  validator's `400`, as a route that declares a body or parameters does.
- Otherwise no `400` is documented: a bind without auto handling returns its
  error to the handler, which the default error handler answers with a `500`.

Either way, `Body` fails a body whose media type no binder reads with
`ErrUnprocessableEntity`, which the default error handler answers with a `422`.

### Documented from what handlers read

When a handler reads a value by name, [`openapi.Learn`](#learned-at-run-time)
documents it with the type the handler parses it into:

```go
app := fiber.New()
openapi.Learn(app)
app.Get("/orders/:id", func(c fiber.Ctx) error {
    id := fiber.Params[int](c, "id")
    full := fiber.Query[bool](c, "full")
    tenant := c.Get("X-Tenant")
    …
})
app.Post("/avatar", func(c fiber.Ctx) error {
    avatar, err := c.FormFile("avatar")
    …
})
app.Use(openapi.New())
```

After one request to each route, `GET /orders/{id}` has an integer `id`, an
optional boolean query parameter `full` and an optional `X-Tenant` header, and
`POST /avatar` has a multipart body with a file.

| Read | Documented as |
|:-----|:--------------|
| `c.Query`, `fiber.Query[V]` | an optional query parameter |
| `c.Get`, `fiber.GetReqHeader[V]` | an optional header |
| `c.Cookies` | an optional cookie |
| `c.FormValue` | a form field, or an optional query parameter if the method has no body, because `FormValue` looks in the query first |
| `c.FormFile` | a file in a `multipart/form-data` body |
| `fiber.Params[V]` | the type of the path parameter, unless the route constrains it already, as `:id<int>` does |

A value that you read as text and parse yourself is documented as a string, so
prefer `fiber.Query[int](c, "page")` to `strconv.Atoi(c.Query("page"))`. The
default value you pass is not published. If the route also binds a form, the
form values and files its handlers read are added to that form. Other media
types the bind accepts, such as JSON with `Bind().Body`, stay documented next to
it.

Reads never replace existing documentation. A parameter that the route, one of
its binds, `Defaults`, `PathItems` or a [recognized
middleware](#recognized-middleware) already documents stays as it is, and so
does the header, parameter or cookie of a security scheme that the route
requires. A declared body does not change either. A strict typed route rejects
query parameters that its request type does not have, so they are left out.

What a `Use` handler reads is documented on every route its prefix covers, like
its [binds](#documented-from-what-handlers-bind). If it parses a path parameter,
the type applies only to routes that have the parameter in the same position.
With `app.Use("/users/:id", mw)`, the `id` of `/users/:id/posts` gets the type
and the `id` of `/users/:user/posts/:id` does not.

These reads are not learned:

- reads after `c.Next()` has returned, and reads in the app's `ErrorHandler`;
- reads by Fiber's own middleware, such as the logger. A handler of yours that
  runs inside `timeout`, `skip`, `sse`, `adaptor` or `combine` is learned as
  usual;
- the header extractors of the [`extractors`](../guide/extractors.md) package,
  and methods that return every value, such as `c.Queries()`;
- form values that a `Use` handler reads, such as a method override, because
  every route behind it would get a form;
- headers that clients and proxies send on their own: `Accept`, `Authorization`,
  `Baggage`, `Cache-Control`, `Connection`, `Cookie`, `Date`, `DNT`,
  `Early-Data`, `Expect`, `Forwarded`, `From`, `Host`, `Keep-Alive`,
  `Last-Event-ID`, `Max-Forwards`, `Origin`, `Pragma`, `Priority`, `Range`,
  `Referer`, `Save-Data`, `TE`, `Traceparent`, `Tracestate`, `Trailer`,
  `Transfer-Encoding`, `True-Client-IP`, `Upgrade`, `Upgrade-Insecure-Requests`,
  `User-Agent`, `Via`, `X-Real-IP`, `X-Request-ID` and `X-Requested-With`, and
  headers that start with `Accept-`, `Access-Control-`, `CF-`, `Content-`,
  `If-`, `Proxy-`, `Sec-`, `X-Amzn-`, `X-B3-` or `X-Forwarded-`;
- names that look like data, by the rules for the [key names of a
  map](#documented-from-what-handlers-answer), and any beyond the first 64 names
  of a route, because a handler can take a name from the request. Names with
  brackets, such as `filter[status]` and `ids[]`, are accepted in the query and
  in a form.

:::caution The names are published
All other names that your handlers and middleware read are published, including
internal ones, such as a header that turns on debugging. Return `false` from
`InferParameter` to keep a name out:

```go
openapi.Config{InferParameter: func(r *fiber.Route, in openapi.ParamLocation, name string) bool {
    return name != "X-Debug"
}}
```

`in` is `query`, `header`, `cookie`, or `form` for a form field. If a handler
takes names from the request, give the config to [`Learn`](#learned-at-run-time)
as well.
:::

### Documented from what handlers answer

[`openapi.Learn`](#learned-at-run-time) also documents each response, with the
status and the media type it was sent with:

```go
type User struct {
    ID   int    `json:"id"`
    Name string `json:"name"`
}

app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
    status := fiber.StatusInternalServerError
    if e, ok := errors.AsType[*fiber.Error](err); ok {
        status = e.Code
    }
    return c.Status(status).JSON(fiber.Map{"error": err.Error()})
}})
openapi.Learn(app)
app.Post("/users", func(c fiber.Ctx) error {
    if taken(c) {
        return fiber.NewError(fiber.StatusConflict, "name taken")
    }
    return c.Status(fiber.StatusCreated).JSON(User{ID: 1})
})
app.Use(openapi.New())
```

After one request of each kind, `POST /users` has a `201` with the `User`
component and a `409` with an object whose `error` is a string, although the
route declares nothing.

A value sent with `c.JSON`, `c.XML`, `c.CBOR` or `c.MsgPack` is described by
what it contains:

| Value sent | Documented as |
|:-----------|:--------------|
| a struct, a list or a map of a Go type | the same as with `Returns` |
| `fiber.Map`, `map[string]any` | an object with the keys that were sent; keys that every value had are `required` |
| another map with untyped data in it, such as `map[string]Account` | an object whose `additionalProperties` describe the entries; the keys are left out |
| a struct with fields of type `any` | its component, narrowed with `allOf` to what the fields held on this route |
| `[]any` | a list of the types its elements had |
| several types for one status | `anyOf` |

Other responses are described by their status and media type:

| Response | Documented as |
|:---------|:--------------|
| `SendStatus`, `SendString`, `Render`, the default error handler | a string under the media type that was sent |
| `NoContent`, a status without a body | the status without content |
| `Redirect`, or a `201` or `202` with a `Location` | the status with the `Location` header |
| `SendFile`, `Download`, bytes | a binary string under the media type that was sent, or `*/*` for a status with more than 8 media types |
| JSON, XML, CBOR or MessagePack that Fiber did not encode, such as a stored document sent with `c.Send`, or that a middleware other than `compress` replaced | the media type without a schema |
| a body without a valid media type | `*/*` |
| server-sent events and other streams | the media type, as text or as a binary string |
| a WebSocket upgrade | a `101` |

The document shows each response as it finally went out. If a handler returns an
error after it encodes a value, or if a middleware changes the body, the end
result counts. `Location` is the only header that is learned, and not on a
`200`, where it has no meaning.

Set the status and the media type before or together with the value, as in
`c.Status(400).JSON(problem, "application/problem+json")`. If they are set
afterwards, the first response with them can be documented without its schema,
until another one follows.

Errors and redirects are documented on the route the request was for, no matter
who sent them. Suppose your own middleware refuses a request with a `401`. The
route that was requested then documents the `401`. Other routes only do so once
a request to them is refused as well, and a route the middleware lets through,
such as `/login`, never does. To document a refusal on every route from startup,
use `Defaults` or `Config.Middleware`. If a `Use` handler in front of the route
answers successfully, for example with a file, a page or a cached copy, that is
not the route's own answer and it is not learned.

Whatever the route declares takes precedence, followed by `Defaults` and
`Config.Middleware`. Learned responses fill in the rest:

- `Response(201, "Created")` keeps its description and gets the learned body. So
  do the errors of `Errors` and `ErrorsFrom`, unless `ErrorSchema` describes
  them.
- A media type that you declare, for example with `Produces`, is kept. It gets
  the learned schema if the route has sent that media type.
- Any other status is added. This is also how the errors of a [typed
  route](#typed-routes) get documented.
- A learned response takes precedence over the one a [recognized
  middleware](#recognized-middleware) adds for the same status, although the
  middleware still adds its headers, and over the `400` of a failed bind.
- The default `200` (or `204` for `DELETE`) disappears once the route itself has
  answered with a status below 400 other than `304`.

:::caution Key names are published
Learning publishes the Go types a route sends and the key names of a `fiber.Map`
or a `map[string]any`, but never the values.

Some maps use data as their keys. If a key does not look like a field name, the
whole map is documented as an object without properties. That applies to a key
that is empty, is longer than 64 bytes, starts with a digit, has more than 4
digits or digits in more than one place, or contains anything other than ASCII
letters, digits, `_`, `-`, `.` and `$`. This keeps out emails, dates, UUIDs and
most IDs.

Keys that look like ordinary words are still published. Examples are user names,
IDs made of letters, and the keys of a map that a handler echoes from the
client, to which every client can add its own. Return `false` from `InferKey` to
keep a key out, whatever its depth in the response:

```go
config := openapi.Config{InferKey: func(r *fiber.Route, key string) bool {
    return r.Path != "/echo" || key == "name" || key == "tags"
}}
openapi.Learn(app, config)
app.Use(openapi.New(config))
```

`New` leaves the other keys out of its document. `Learn` treats them as if they
had never been sent, so a client cannot use up the limits below with them and
turn the object into one without properties. You can also send a struct or a
`map[string]User`, whose keys are never published, or declare the response with
`Returns`. A field tagged `openapi:"-"` is left out here too.
:::

There are limits to what is kept, so clients cannot make the document grow. A
route keeps up to 64 combinations of a status and a media type, with up to 8
media types per status for values that Fiber encoded and 8 for other bodies. A
response keeps up to 64 keys per object, 8 types in one place, the first 32
elements of a list, 8 levels of nesting and 512 parts (types, keys and lists) in
total. Beyond a limit the schema gets less specific, such as an object without
properties or any value, and stays that way for as long as the process runs.

These responses are not learned:

- answers to a request that no route was for, such as the `404` of an unmatched
  path or a middleware's refusal of such a request;
- answers of automatic `HEAD` routes;
- the answer of a [`timeout`](./timeout.md), and anything the abandoned handler
  sends afterwards;
- anything a handler sends on a connection it dropped or took over, and the
  events of a stream, which [`TypedSSE`](#typed-event-streams) describes.

A `500` is learned like any other status, even when a bug causes it.

### Learned at run time

`openapi.Learn(app)` makes the app report what its handlers bind, read and
answer. Calling it again does nothing. Learning starts at setup, so nothing is
lost before the document is first fetched.

You can give it the config of `New`. It only uses `InferParameter` and
`InferKey`, and does not store the names and keys that they refuse. These two
then also run while requests are served, so they have to be fast and safe for
concurrent use. If the app serves several documents, names and keys that `Learn`
refuses are missing from all of them.

For each route, `Learn` stores only what is new: a bind whose struct, source,
media type and auto handling setting the route has not combined before, a name
it has not read before, or a response that adds something to the earlier ones.
The served document is then rebuilt on its next request, and
`App.RoutesRevision()` does not change.

Everything is stored under the route, which means its method, path pattern and
host patterns, and never under the URL of a request. The store therefore grows
with the routes you register and the types they bind and send, not with traffic.
A route that you remove or register again while the app runs leaves its old
entries in the store. After registering it again, it documents nothing until
requests reach it.

The routes of a mounted app are learned under their full paths. Their handlers
run with the root app's context, so call `Learn` on the root app and not on the
mounted one.

With `Learn` on, do not bind or read from the context in a goroutine while the
handler that started it calls `c.Next()`. That is a data race, and what the
goroutine binds or reads can end up on another route or be missed. Read the
values first and pass them to the goroutine.

Each method of a route is a route of its own, so it is learned separately. This
also applies to the binds and reads of a `Use` handler, which cover the routes
under its prefix only for the methods it has run for. A middleware that has only
seen `POST` requests documents them on the `POST` routes it covers. The `GET`
routes follow once a `GET` request has passed through it.

These binds are not learned:

- binds after `c.Next()` has returned, and binds in the app's `ErrorHandler`,
  because `c.Route()` may then return the route of another handler;
- the binds of a typed route's own handlers, those given with `WithMiddleware`
  included, as the route documents its request type already (the binds of a
  `Use` handler in front of one are learned);
- the binds of the automatic `HEAD` route of a `GET` route, which is not
  documented;
- binds into maps and other values that are not structs, such as those of the
  logger's `${reqHeaders}` tag and of `Redirect().WithInput()`;
- `Custom` and `RespHeader`, and the binds a custom binder makes with the context
  while `Body` runs it: the `Body` bind is learned instead;
- binds on a context without a route, because the request matched no route, not
  even a `Use` route, or failed before it was routed.

The document only fills in as requests arrive, and it starts empty again when
the process restarts. The order of the requests makes no difference: instances
that serve the same kinds of requests end up with the same document. There are
two exceptions: a route that reaches one of the limits above, and one that sets
the status or the media type [after the
value](#documented-from-what-handlers-answer). If something has to be documented
from startup, declare it on the route with `Params`, `Accepts` and `Returns`, or
use a [typed route](#typed-routes). `openapi.Generate` leaves out what was
learned, so its result does not depend on the requests the app has served.

Learning costs a few tens of nanoseconds per bind, 50 to 100 per read and about
200 per response. A small `fiber.Map` takes about 500, because it is compared
key by key. Nothing is allocated for what the route has already learned, unless
the response changes after a value was encoded for it.

### Operation id, callbacks and servers

`OperationID` sets a route's `operationId`, which otherwise comes from its `Name`
or its method and path; an id already in use gets a numeric suffix. `Callback`
documents a named callback with a Callback Object, and `OperationServer` adds a
Server Object (a map with a `url`) to the operation, replacing the servers the
document or a [`Domain` router](#domain-routers) would give it; a route with its
own servers is not widened by another host sharing its path. The server's `name`
is written for 3.2 only, as for `Servers`.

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

`Filter` keeps a route when it returns `true`, so one app can serve a public and
an internal document, or one per version. It receives a copy of each route the
middleware documents, not of `Use` routes, so a kept route keeps the security its
middleware implies. A dropped route leaves no schema or security scheme behind.

```go
public := openapi.New(openapi.Config{
    Title:  "Public API",
    Filter: func(r *fiber.Route) bool { return !strings.HasPrefix(r.Path, "/internal") },
})
app.Group("/docs").Use(public)
app.Group("/internal-docs", auth).Use(openapi.New(openapi.Config{Title: "Internal API"}))
```

### Read a route's documentation

The `openapi.Doc` helpers store what they record on the route as an
`openapi.Operation` (fields `Summary`, `Description`, `Consumes`, `Produces`,
`Responses`, `RequestBody`, `Parameters`, `ParameterModels`, `Errors`, `Tags`,
`Security`, `ExternalDocs`, `OperationExtensions`, `Callbacks`, `Servers`,
`OperationID`, `Deprecated` and `Hidden`; `RequestBody` is a
`*openapi.RouteRequestBody`, `ParameterModels` holds the
`openapi.RouteParameterModel` entries `Params` adds, and `Errors` the
`openapi.ErrorDoc` entries `Errors` and `ErrorsFrom` add).
`openapi.OperationOf(route)` returns it, or `nil` for a route never documented.
Every copy of the route shares the `Operation`, so read it but do not modify it.
A `Filter` can use it to build a document from the tags a route was given:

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

`Generate` returns an app's document, encoded with the app's JSON encoder,
without starting a server: write it to a file in CI, diff it against the last
release or feed a client generator. It prepares the app as serving does, so
mounted apps are included, and its bytes match what `New` serves for the same
config, apart from what [`Learn`](#learned-at-run-time) learned,
which it leaves out.

```go
data, err := openapi.Generate(app, openapi.Config{Title: "Pets", Version: "2.1.0"})
if err != nil {
    log.Fatal(err)
}
_ = os.WriteFile("openapi.json", data, 0o644)
```

YAML is not generated; convert the JSON with any tool.

### Edit the finished document

`Extensions` adds `x-` fields to the document root and `InfoExtensions` to the
`info` object (`New` panics on a key not starting with `x-`). For anything else,
`Transform` receives the finished document as a generic map before encoding;
change it in place, or return an error to fail the request. It runs on a fresh
copy for every build, with numbers as `json.Number`. A failed build is cached
like a successful one: every request fails with the same error, and `Transform`
does not run again until the route table changes, another route in the document
becomes [deprecated](./deprecation.md) or [`Learn`](#learned-at-run-time) stores
something new.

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

`openapi.Doc(group)` documents only the group's latest registration, so what
every route under a prefix shares goes in `Defaults`:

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

An entry applies to the routes under `PathPrefix`, at a segment boundary. A
route's own declarations win, and among entries the first to set something wins;
a parameter counts as set by its name and location, a header's name in any
case, so a later entry's `X-Tenant` or `x-tenant` header does not replace an
earlier one's. `Security` applies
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
meaning (and `TRACE` never has one). `DocumentGetBodies` documents a `GET` or
`HEAD` body anyway, for an API that reads one.

### Hide a route

`Hidden()` excludes a route from the document, for internal or admin endpoints:

```go
openapi.Doc(app.Get("/internal/metrics", metricsHandler)).Hidden()
```

### QUERY routes (OpenAPI 3.2)

The HTTP `QUERY` method maps to the OpenAPI `query` operation, which exists only
in 3.2. Register the route with `app.Query(...)` and select 3.2; it is documented
like any other operation and, unlike `GET`, may carry a request body:

```go
app.Use(openapi.New(openapi.Config{OpenAPIVersion: "3.2.0"}))

openapi.Doc(app.Query("/search", searchHandler)).
    Summary("Search").
    RequestBody("Search criteria", true, fiber.MIMEApplicationJSON)
```

When `OpenAPIVersion` is a `3.0.x` or `3.1.x` release, `QUERY` routes are
omitted, as those versions cannot represent the operation.

### Custom HTTP methods (OpenAPI 3.2)

A route for a method with no Path Item field (`PURGE`, `LINK`, `CONNECT`, or any
entry of the app's `RequestMethods`) is written under the path's
`additionalOperations`, keyed by the method as registered. That exists only in
3.2; `3.0.x` and `3.1.x` documents omit these routes.

```go
app := fiber.New(fiber.Config{RequestMethods: append(fiber.DefaultMethods[:len(fiber.DefaultMethods):len(fiber.DefaultMethods)], "PURGE")})
openapi.Doc(app.Add([]string{"PURGE"}, "/cache/:key", purge)).Summary("Purge a cache entry")
app.Use(openapi.New(openapi.Config{OpenAPIVersion: "3.2.0"}))
```

### Streaming responses (OpenAPI 3.2)

A sequential media type (`text/event-stream`, `application/jsonl`,
`application/x-ndjson`) is read item by item. A media type entry's `ItemSchema`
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

The middleware emits a few typed 3.2 fields when `OpenAPIVersion` is a `3.2.x`
release (and `License.Identifier` for 3.1+):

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
query string as one value. It is only valid with `content`, so the middleware
wraps the `Schema` you supply (default `{"type": "string"}`) in an
`application/x-www-form-urlencoded` entry; set `Content` to pick another media
type:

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

`querystring` parameters are dropped from `3.0.x` and `3.1.x` documents, where
the location does not exist. In 3.2 an operation keeps one `querystring`
parameter and no `query` ones; see
[Paths and parameters](#paths-and-parameters).

Other 3.2 additions, such as the device-authorization flow and
`components.mediaTypes`, need no special API: supply them through `Components`
or `SecuritySchemes`.

### Validation

The documentation helpers reject arguments that could only produce an invalid
document, at registration time, so a mistake panics at startup instead of
yielding a malformed spec in production:

| Helper | Panics when |
|:-------|:------------|
| `Consumes`, `Produces`, `RequestBody*`, `Response*`, `RequestBodyContent`, `ResponseContent` | a media type is not a parseable `type/subtype` |
| `Parameter*`, `AddParameter` | the name is empty, `In` is not `path`/`query`/`header`/`cookie`/`querystring`, `Style` is not one the location allows, or `Content` holds more than one media type |
| `Response*`, `ResponseHeader`, `ResponseLink`, `ResponseContent` | the status is outside 100 to 599 (`0` is allowed and means `default`) |
| `ResponseHeader`, `ResponseLink` | the header or link name is empty |
| `RequestBodyContent`, `ResponseContent` | two media types are the same once trimmed (`"application/json"` and `" application/json"`) |
| `Params` | the model is not a struct, or the location is not `path`/`query`/`header`/`cookie` |
| `Errors`, `ErrorsFrom`, `Typed` with `WithErrors`, `WithErrorsFrom` | a status is outside 400 to 599, or an error is nil |
| `Typed` with `WithStrictBody` | the route has no JSON body |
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
| `Defaults[i].Responses`, `Middleware[i].Responses` | a status is outside 100 to 599 (`0` is allowed and means `default`) |
| `Defaults[i].Parameters`, `PathItems[path].Parameters`, `Middleware[i].Parameters` | the name is empty, or `In` is set to something other than `path`/`query`/`header`/`cookie`/`querystring` |

An empty `In` is allowed there and documents a query parameter.

### Behavior and defaults

Anything a route sets explicitly wins over these defaults.

#### What is filled in for you

- Responses: a route that declares none gets `200 OK`, or `204 No Content`
  for `DELETE`. Declaring any response turns this off, and so does a
  [learned](#documented-from-what-handlers-answer) one with a status below 400.
- Summary: derived from the handler's function name: `listUsers` becomes
  `List users` and `(*Server).GetUserByID` becomes `Get user by ID`. A typed
  route uses the handler passed to `Typed`, and a closure falls back to
  `"METHOD /path"`. This puts Go function names in a public document; set
  `DisableHandlerSummaries` if they are internal.
- Tags: from the enclosing group, the last segment of its name
  (`Name("users.")` tags `users`), or else the last static segment of its
  prefix, skipping parameters and version markers (`/api/v1/users` tags
  `users`). The innermost group wins. A route without a group tag, such as one
  registered on the app itself, is tagged with the first static segment of its
  path that is not `api` or a version, so `/users/:id` gets the tag `users`.
  This needs another operation that shares the segment, or an entry for it in
  `Tags`. `DisablePathTags` turns off the tags from paths, and
  `DisableGroupTags` those from groups as well. Tags in use are declared at the
  top level automatically.
- Media types: a response without one documents `DefaultProduces`, and a
  request body the route's `Consumes`, then `DefaultConsumes`. A status without
  a body (`1xx`, `204`, `205`, `304`) gets no content, and a request body is
  never invented. `DisableDefaultMediaTypes` turns the defaults off.
- `operationId`: `OperationID`, else the route's `Name` (each run of
  characters other than ASCII letters, digits, `_`, `-` and `.` becomes one `_`,
  and a leading digit gets an `op_` prefix), else the method and path
  (`GET /users/{id}` → `getUsersId`). A duplicate gets a numeric suffix.
- Validation errors: with a `StructValidator` configured, a route that
  declares a body or parameters, or whose handlers
  [bind them](#documented-from-what-handlers-bind), gets a `400`.
  `DisableValidationResponses` turns this off. A [typed route](#typed-routes)
  that binds a body or parameters, and a route whose handler binds with auto
  handling, as [learned](#learned-at-run-time), get one without a validator
  too, since they answer `400` to a request that does not bind, and
  `DisableValidationResponses` leaves that one in. A `400` that a `Defaults`
  entry documents replaces that one, but not a validator's or a strict route's.
- Error bodies: inferred error responses use `ErrorProduces` and
  `ErrorSchema`, which should match your app's error handler. If that is
  `ProblemErrorHandler`, problem details are documented automatically.
- Title: the app's `AppName`, or `Fiber API` if it has none.
- Not Acceptable: a typed route with several `WithProduces` media types gets
  a `406`.

#### Recognized middleware

Fiber middleware among a route's handlers, or registered with `Use` ahead of it
on a prefix that covers its path, documents itself:

| Middleware | `InferMiddleware` name | Adds to the operation |
|:-----------|:-----------------------|:----------------------|
| `keyauth` | `MiddlewareKeyAuth` | a scheme and a requirement for each source of its extractor, any one of which is enough, and a `401` with `WWW-Authenticate` |
| `gofiber/contrib/v3/jwt` | `MiddlewareJWT` | a `bearerAuth` requirement and scheme, and a `401` with `WWW-Authenticate` |
| `basicauth` | `MiddlewareBasicAuth` | a `basicAuth` requirement and scheme, and a `401` with `WWW-Authenticate` |
| `csrf` | `MiddlewareCSRF` | on unsafe methods, a `403` and the header, query parameter or cookie it reads its token from, which is required if it is the only source; `NewCrossOriginProtection` needs no token, so it only adds the `403` |
| `limiter` | `MiddlewareLimiter` | the `X-RateLimit-*` headers on `2xx` responses and a `429` with `Retry-After`; if the limiter's `DisableHeaders` or the config's `DisableRateLimitHeaders` is set, only the `429` |
| `requestid` | `MiddlewareRequestID` | the header it sets |
| `etag` | `MiddlewareETag` | an `ETag` header on the `200`, except for `PUT`, and a `304` on `GET` and `HEAD` |
| `cache` | `MiddlewareCache` | the header with the cache status |
| `idempotency` | `MiddlewareIdempotency` | on unsafe methods, the header it reads its key from and its `ReplayHeader`; with `RequireKey`, the header is required and a `400` is added |
| `session` | `MiddlewareSession` | the cookie, header or query parameter it reads the session ID from, and the `Set-Cookie` or other header it sends the ID back in |
| `responsetime` | `MiddlewareResponseTime` | the header it sets |
| `cors` | `MiddlewareCORS` | the `Access-Control-Allow-Origin` response header |
| `compress` | `MiddlewareCompress` | the `Content-Encoding` response header |
| `timeout` | `MiddlewareTimeout` | a `503` |
| `recover` | `MiddlewareRecover` | a `500` |
| `earlydata` | `MiddlewareEarlyData` | a `425 Too Early`, on unsafe methods |
| `ipfilter` | `MiddlewareIPFilter` | a `403` |
| `healthcheck` | `MiddlewareHealthcheck` | its `200` and `503` responses in its `ResponseFormat`, when it is the handler of a route |
| `deprecation` | `MiddlewareDeprecation` | `deprecated` once the `Deprecation` date has passed, and those of the `Deprecation`, `Sunset` and `Link` headers that it is configured to send |
| `paginate` | `MiddlewarePaginate` | the query parameters it reads, with their names and defaults (and their bounds, with `Strict`), a `400`, and the `Link` header if `LinkHeader` is set |

- Settings: each middleware is documented the way it was configured. Routes
  behind differently configured instances show different settings, and a route
  behind two instances shows what both of them do.
- API keys: a `keyauth` that reads `extractors.FromHeader("X-API-Key")` becomes
  an `apiKeyAuth` scheme for that header. One that accepts a bearer token or
  that header, through an extractor chain, gives two requirements, either of
  which is enough. If the app reads more than one API key, each scheme is named
  after its header, parameter or cookie, such as `apiKeyAuth_X-Admin-Key`. To
  choose the name yourself, declare a scheme for the same key in
  `SecuritySchemes`. OpenAPI has no scheme for a key that is read from a form, a
  path parameter or a custom extractor, so such a route only documents the
  `401`. Give it a `Security`.
- Other names: if a proxy in front renames a header, set the new name in the
  config. It then applies to every route the middleware is on. The settings are
  `KeyAuthLookup`, `CSRFHeader`, `RateLimitHeaders` or
  `DisableRateLimitHeaders`, `RequestIDHeader`, `CacheHeader`,
  `IdempotencyKeyHeader`, `SessionLookup`, `ResponseTimeHeader` and
  `HealthcheckProduces`.
- Skipped routes: a middleware's own `Next` function is not visible, so a
  recognized middleware is documented as always applying. Return `false` from
  `InferMiddleware` to leave one out for a route, or give the route an explicit
  `Security()`. It receives the names in the table above (the
  `openapi.Middleware*` constants), or the `Name` of a `MiddlewareDoc`:

  ```go
  openapi.Config{InferMiddleware: func(r *fiber.Route, name string) bool {
      return !(name == openapi.MiddlewareKeyAuth && r.Path == "/health")
  }}
  ```

- Groups: the handlers in a [`combine`](./combine.md) group are recognized too.
  Those in `All` are documented as if the route listed them itself, and those in
  `Any` as alternatives, each with its own requirement. So
  `combine.Any(apiKey, jwt)`, where `apiKey` is a `keyauth` that reads a header,
  asks for `apiKeyAuth` or `bearerAuth`. An alternative that gives no
  requirement, such as an `ipfilter`, is left out. If it lets clients in without
  credentials, document that with an explicit `Security(...)` that has an empty
  requirement. A parameter that only some of the alternatives need, such as the
  CSRF token, is optional. Input that a
  handler in the group [binds](#learned-at-run-time) is the exception: it is
  documented as if every request needed it, unless the route declares it. A
  `Middleware` entry can describe a handler in a group, but `New` panics if you
  give it the group itself.
- Precedence: an explicit `Security(...)` replaces every inferred
  authentication detail, the `401` included. For a `Middleware` entry that sets
  `Security`, that means its requirement, its `SecuritySchemes` and its `401` and
  `403`; its other parameters, headers and responses stay. A route's own headers
  and responses are kept. For a status, the route's own response wins, then a
  `Middleware` entry's, then the built-in one, so a `MiddlewareDoc` with a `429`
  replaces the limiter's generic answer. Headers a middleware writes, such as
  `Retry-After`, are added to whichever response is chosen.
- Coverage: a `Use` prefix covers a route only when every request the route
  answers passes it, so `/admin` covers `/admin/x` but not `/administrators`. A
  wildcard followed by literal segments covers only routes whose later segments
  match the rest (`/files/+/private` covers `/files/x/private`, not
  `/files/public`), and a parameter after the wildcard is never claimed. A
  segment mixing literal text with a wildcard or parameter (`/files/prefix*`,
  `/files/:name.json`) covers only the identical route segment, and a final `+`
  covers only a route whose rest cannot be empty, so `/+` does not cover `/`. A
  declared response header keeps its own spelling and schema over an inferred
  one of any casing. Middleware on a `Domain` router covers that host's routes.
- Your own middleware: only the `fiber` module's middleware is recognized by
  default, not a fork or a package of yours. Describe yours in `Middleware` with
  one instance of its handler, and every handler its constructor builds is
  recognized:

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

  A `MiddlewareDoc` can also add `Parameters`. `Middleware` holds at most 44
  entries (64 minus the 20 middleware recognized by default), and `New` panics
  on more, on an entry without a `Handler`, or on two entries whose handlers the
  same constructor built, since only one could ever be recognized.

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
- A header parameter's name matches in any case, as HTTP compares header names:
  `X-Tenant` and `x-tenant` are one parameter of an operation, under the
  spelling of the declaration that wins, also among `Defaults` entries. Query,
  path and cookie parameter names match as written. The binder matches a path
  parameter in any case, so one from a model or a typed route does too:
  `uri:"ID"` describes the `id` of `/users/:id`.
- A `querystring` parameter (3.2) must be its operation's only `querystring`
  parameter, and no `query` parameter can share the operation; path, header and
  cookie parameters can. In 3.2 the last `querystring` parameter declared is
  kept, as a later declaration overrides an earlier one, and the other
  `querystring` and `query` ones are dropped silently; before 3.2 every
  `querystring` one is. A parameter without `In` is a `query` one.
- `PathItems` parameters belong to every operation of the path and come before
  the operation's own, so the same rule applies to them. A shared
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
  `Domain(...).Use` is called), so document them in the sub-app before then:
  the copies are fixed at that point, and a later `openapi.Doc` on the sub-app's
  route changes neither the parent's document nor `Generate(parent)`. The mount
  (`app.Use("/api", subApp)`) is not a route, so it has nothing to document.
- The document describes the whole application, wherever the middleware is
  registered. Use `Filter` to narrow it.
- Registering the same method and path twice in a row merges the handlers into
  one route, documented by the latest registration.

#### Serving

- The middleware answers only `GET` and `HEAD`. The document is built on the
  first request, cached, and rebuilt when the route table changes.
- The document and the UI page carry an `ETag` and `Cache-Control: no-cache`, so
  clients revalidate and refetch only after a change. An `If-Match` that does not
  name that `ETag` is answered with `412 Precondition Failed`
  ([RFC 9110, Section 13.1.1](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.1)).
  Directives an earlier middleware has set in `Cache-Control`, such as
  `private`, stay in front of `no-cache`.
- Generating the document while routes are being registered is safe.
- `New` validates its config at startup and panics on:
  - an `OpenAPIVersion` that is not a 3.0.x, 3.1.x or 3.2.x release;
  - `Path` equal to `UIPath`, or an `OAuth2RedirectPath` equal to either;
  - a `Servers` entry the specification rejects (a variable without a
    `Default`, a `Default` outside its `Enum`, or an undeclared `{name}` in the
    URL); an empty `Default` is accepted when `Enum` lists `""`;
  - an `Extensions` or `InfoExtensions` key that does not start with `x-`;
  - a `Tag.Parent` that names no other tag of `Tags`, or parents that lead back
    to the tag;
  - a nil key in `TypeSchemas`;
  - more than 44 `Middleware` entries, or one without a `Handler`;
  - a `KeyAuthLookup` whose `In` is not `header`, `query` or `cookie`, or a
    `SessionLookup` whose `In` is not `cookie` or `header`, or either with an
    empty `Name`;
  - an invalid status or parameter in `Defaults`, `PathItems` or `Middleware`
    (see [Validation](#validation-1)).
- OpenAPI 3.0 allows no keys beside a `$ref`, so a described reference is
  written as `{"allOf": [{"$ref": …}], "description": …}` there.

## Config

| Property | Type | Description | Default |
|:---|:---|:---|:---|
| Next | `func(fiber.Ctx) bool` | Skips the middleware when it returns `true`. | `nil` |
| Title | `string` | Document title. | the app's `AppName`, else `"Fiber API"` |
| Version | `string` | API version. | `"1.0.0"` |
| Description | `string` | API description. | `""` |
| ServerURL | `string` | Server URL; `Servers` takes precedence. | `""` |
| Path | `string` | Route of the document. | `"/openapi.json"` |
| UIPath | `string` | Route of the documentation page. | `"/swagger"` |
| SwaggerStylesURL | `string` | Swagger UI stylesheet URL. | `"https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui.css"` |
| SwaggerBundleURL | `string` | Swagger UI script URL. | `"https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-bundle.js"` |
| SwaggerPresetURL | `string` | Swagger UI standalone preset URL; always loaded. | `"https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-standalone-preset.js"` |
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
| ProblemDetails | `bool` | Documents error responses as RFC 9457 problem details: an unset `ErrorSchema` becomes `Problem{}` and an unset `ErrorProduces` `application/problem+json`. Pair it with an error handler that calls `ProblemErrorHandler`. | `false`, or `true` if the app's `ErrorHandler` is `ProblemErrorHandler` |
| DisableDefaultMediaTypes | `bool` | Keeps an empty `DefaultProduces`, `DefaultConsumes` or `ErrorProduces` empty, so a response or body without a media type has no content. Set `ErrorProduces` yourself for `ErrorSchema` to apply. | `false` |
| DisableMiddlewareInference | `bool` | Stops documenting recognized middleware. | `false` |
| DisableValidationResponses | `bool` | Stops documenting the `400` of a `StructValidator`; a typed route, and a route whose handlers bind with auto handling, still document the `400` of a request that does not bind. | `false` |
| RequestIDHeader | `string` | Header the `requestid` middleware sets. | the middleware's own, else `"X-Request-ID"` |
| CacheHeader | `string` | Header the `cache` middleware sets. | the middleware's own, else `"X-Cache"` |
| CSRFHeader | `string` | Header the `csrf` middleware reads its token from. | the middleware's own, else `"X-Csrf-Token"` |
| IdempotencyKeyHeader | `string` | Header the `idempotency` middleware reads its key from. | the middleware's own, else `"Idempotency-Key"` |
| SessionLookup | `*APIKeyLookup` | Where `session` keeps its ID: `In` is `cookie` or `header`. | `nil` (where the middleware keeps it) |
| HealthcheckProduces | `string` | Media type of the `healthcheck` answer. | the middleware's own, else `"text/plain; charset=utf-8"` |
| ResponseTimeHeader | `string` | Header the `responsetime` middleware sets. | the middleware's own, else `"X-Response-Time"` |
| KeyAuthLookup | `*APIKeyLookup` | Where `keyauth` reads its key: `In` is `header`, `query` or `cookie`. | `nil` (where the middleware reads it) |
| InferMiddleware | `func(*fiber.Route, string) bool` | Returns `false` to leave a recognized middleware off a route. | `nil` |
| InferParameter | `func(*fiber.Route, ParamLocation, string) bool` | Returns `false` to leave out a parameter or form field that a handler [reads](#documented-from-what-handlers-read). | `nil` |
| InferKey | `func(*fiber.Route, string) bool` | Returns `false` to leave out a key of the maps that a route [answers](#documented-from-what-handlers-answer) with, at any depth. | `nil` |
| Middleware | `[]MiddlewareDoc` | Describes middleware of your own. | `nil` |
| Filter | `func(*fiber.Route) bool` | Keeps a route when it returns `true`. | `nil` |
| Transform | `func(map[string]any) error` | Edits the finished document. | `nil` |
| Extensions | `map[string]any` | `x-` fields on the document root. | `nil` |
| InfoExtensions | `map[string]any` | `x-` fields on `info`. | `nil` |
| PathItems | `map[string]PathItem` | Summary, description and parameters of a path, keyed by OpenAPI path. | `nil` |
| Defaults | `[]Defaults` | Tags, security, parameters and responses by path prefix. | `nil` |
| DisableUI | `bool` | Serves only the document. | `false` |
| OAuth2RedirectPath | `string` | Route of Swagger UI's OAuth2 redirect page; ignored with `DisableUI`. | `""` |
| TypeSchemas | `map[reflect.Type]any` | Schema of your choice for a Go type, written inline. | `nil` |
| SchemaName | `func(reflect.Type) string` | Names a model's component; `""` keeps the default. | `nil` |
| DocumentGetBodies | `bool` | Documents `GET` and `HEAD` request bodies. | `false` |
| RateLimitHeaders | `RateLimitHeaders` | Headers the `limiter` middleware sets. | `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset` |
| DisableRateLimitHeaders | `bool` | Stops documenting the limiter headers; the `429` stays. | `false` (the middleware's own `DisableHeaders` decides) |
| DisableGroupTags | `bool` | Stops tagging routes after their group, and after their path. | `false` |
| DisablePathTags | `bool` | Stops tagging routes after their path only. | `false` |
| DisableHandlerSummaries | `bool` | Stops deriving summaries from handler names. | `false` |

Fields marked 3.1+ or 3.2 are left out of older documents, as are `Server.Name`
(3.2) and `License.Identifier` (3.1+). A License with both `Identifier` and
`URL` keeps the one its version supports.

`Path`, `UIPath` and `OAuth2RedirectPath` resolve against the mount prefix:
`app.Group("/v1").Use(openapi.New())` serves `/v1/openapi.json` and `/v1/swagger`,
while a global `app.Use(openapi.New())` answers only `/openapi.json` and
`/swagger`. A prefix may have parameters: `app.Use("/:tenant?", openapi.New())`
serves `/acme/openapi.json` and `/openapi.json`. The pages are where the router
matches the prefix followed by their path, so a value sent for a required
parameter is never one: `app.Use("/tenants/:tenant", openapi.New())` answers
`/tenants/acme/openapi.json` and not `/tenants/openapi.json`. For this match,
[`RoutePatternMatch`](../guide/utils.md#routepatternmatch) reads the built-in
constraints of the prefix, but not those of `RegisterCustomConstraint`, which
only the router checks. A trailing slash (`/swagger/`) also matches, except under
`StrictRouting`.

Pinned to one route, such as `app.Get("/openapi.json", openapi.New())`, the
middleware serves only the document, so the UI page needs its own registration.

## Default Config

```go
var ConfigDefault = Config{
    Version:          "1.0.0",
    Path:             "/openapi.json",
    UIPath:           "/swagger",
    OpenAPIVersion:   "3.1.0",
    SwaggerStylesURL: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui.css",
    SwaggerBundleURL: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-bundle.js",
    SwaggerPresetURL: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-standalone-preset.js",
    DefaultProduces:  "application/json",
    DefaultConsumes:  "application/json",
    ErrorProduces:    "text/plain; charset=utf-8",
    RateLimitHeaders: RateLimitHeaders{
        Limit:     "X-RateLimit-Limit",
        Remaining: "X-RateLimit-Remaining",
        Reset:     "X-RateLimit-Reset",
    },
}
```

`Title` and the header names of recognized middleware are empty here, because
the document takes them from the app and from the middleware.

A field left at its zero value falls back to its default, so an empty string
never means "disable", except that `DisableDefaultMediaTypes` keeps an empty
`DefaultProduces`, `DefaultConsumes` and `ErrorProduces` empty.

A `SchemaRef` is emitted as a `$ref`, so define its target under `Components`.
When both `Example` and `Examples` are given, `Examples` wins, as OpenAPI allows
only one.

## Automatic Schema Inference

A Go value passed to `Accepts`, `Returns`, `Params` or any helper that takes a
schema is reflected into a JSON Schema. `SchemaOf` does the same, except that it
inlines nested structs instead of referencing components and leaves pointer
fields, pointer elements and fields tagged `openapi:"nullable"` non-nullable.

`SchemaOf` cannot know where its schema is used, so it describes the JSON the
server writes. For a request body, pass the model itself: `SchemaOf` also lists
the fields a request carries elsewhere, such as one tagged `uri:"id"`, and can
mark them required. Use `SchemaOf` when you want the schema as a map, for example
to edit it.

Given a struct:

```go
type User struct {
    ID        int       `json:"id"`
    Name      string    `json:"name"`
    Email     string    `json:"email" openapi:"format:email,description:User email address"`
    CreatedAt time.Time `json:"created_at"`
}
```

Pass the model for the request body. The response can take the generated schema:

```go
openapi.Doc(app.Post("/users", createUser)).
    RequestBodyWithExample("Create user", true, User{}, "", nil, nil, fiber.MIMEApplicationJSON).
    ResponseWithExample(201, "Created", openapi.SchemaOf(User{}), "", nil, nil, fiber.MIMEApplicationJSON)
```

The **Schema** tab of a response renders what `SchemaOf` produced, here for a
model with a few more fields:

![The Schema tab in Swagger UI showing properties generated by SchemaOf, with date-time and email format badges and required markers](./img/openapi-schemaof-model.png)

Or register it once under `Components` and reuse it with `$ref` in responses. A
request body still takes the model, which gets a component of its own, such as `main.User`:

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
| `int`, `int8` to `int64`, `uint` to `uint64` | `integer` |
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
`Params`) refers back to its component with a `$ref`, made nullable with an
`anyOf` for a pointer field. `SchemaOf` has no components, so there the cycle
becomes a bare `{"type": "object"}`.

In JSON, a slice of a byte type with its own `MarshalText` or `MarshalJSON`, such
as `type Role uint8`, is an `array` and not base64: `encoding/json` writes each
element with that method. A request body or the content of a parameter lists it
only if the type also has an `UnmarshalText` or `UnmarshalJSON`, or the slice has
an `UnmarshalJSON`, as `encoding/json` reads base64 otherwise.

A slice or map field is documented as non-null, but `encoding/json` writes a nil
one as `null`: tag it `omitempty` or keep it non-nil (`Items: []Item{}`), and use
a pointer field for a value meant to be `null`.

#### CBOR bodies

A CBOR body is described as `github.com/fxamacker/cbor/v2` writes it with its
default options. It ignores `MarshalJSON`, `MarshalText` and `json:",string"`, so
these types differ from the table above:

| Go type | OpenAPI type |
|:--------|:-------------|
| implements `cbor.Marshaler` | `{}` (custom output cannot be predicted) |
| implements `encoding.BinaryMarshaler`, such as `netip.Addr` or `url.URL` | `string` (format: `byte`), a CBOR byte string |
| implements only `json.Marshaler` or `encoding.TextMarshaler` | the schema of its kind |
| a slice or array of bytes, such as `[16]byte`, `net.IP` or `json.RawMessage` | `string` (format: `byte`), a CBOR byte string |
| `json.Number` | `string` |
| a number or boolean with `json:",string"` | `integer`, `number` or `boolean` |
| `time.Time` | `integer`, the Unix time in seconds |
| `big.Int` | `integer` |
| a struct with `cbor:",toarray"` on its `_` field, or with `cbor:",toindefarray"`, which the default options refuse to write | `array` with one item for each field |

For a field that differs, the `example`, `enum`, `default`, `format` and `pattern`
of its `openapi` tag are left out of the CBOR schema, as they describe the JSON
value. A zero `time.Time` is written as `null`: tag it `omitzero` or use a pointer.
A schema cannot tell an integer key (`cbor:"1,keyasint"`) from the text key `"1"`,
so an object with both documents neither.

The items of such an array have the order of the fields and carry their names as
`title`. The decoder takes no other number of items, so a field that is hidden, or in
a request read from elsewhere than the body, is an item without a schema: send
`null` or a value of its type. OpenAPI 3.0 cannot describe an item by its place, so
there every item accepts the schema of any field. A typed route ignores the value
of an item that it reads from elsewhere, and also reads its request type from an
object with the names of the fields, unless the type has an `UnmarshalJSON`. It
reads a struct inside the request type only from the array, as the decoder does.

The middleware does not see the options of your encoder. If it is set up
differently, for example to write times as text, give the type a
[schema of its own](#types-that-describe-themselves), which applies to every
format.

#### MessagePack bodies

A MessagePack body is described as `github.com/shamaton/msgpack/v3` writes it. It
calls no method of a type and ignores `json` tags, so these types differ from the
table of supported types:

| Go type | OpenAPI type |
|:--------|:-------------|
| implements `json.Marshaler`, `encoding.TextMarshaler` or `encoding.BinaryMarshaler` | the schema of its kind |
| a slice or array of `byte`, such as `[16]byte`, `net.IP` or `json.RawMessage` | `string` (format: `byte`), a MessagePack binary |
| a slice or array of another type whose kind is `uint8` | `array` of `integer` |
| `json.Number` | `string` |
| `time.Time` | `{}`: it is written as the timestamp extension, which no OpenAPI type stands for |

The `openapi` tag of a field that differs is read as for CBOR. The fields of a
struct with only unexported ones, such as `netip.Addr` or `big.Int`, are not
written, so it is an `object` without properties.

`github.com/vmihailenco/msgpack/v5` calls `MarshalBinary` and `MarshalText`. If
you use it, or register an extension with `AddExtCoder`, give the types it writes
differently a [schema of their own](#types-that-describe-themselves).

#### Parameters and forms

Fiber's binder reads parameters and form bodies, and it treats some types
differently from `encoding/json`:

| Go type | OpenAPI type |
|:--------|:-------------|
| implements `encoding.TextUnmarshaler`, also with a pointer receiver | `string` |
| implements only `json.Marshaler` or `encoding.TextMarshaler` | the schema of its kind, as the binder calls neither |
| `[]byte` | `array` of `integer`, one number per byte |
| `any`, `func`, `chan`, `uintptr`, complex numbers, `**T`, arrays, lists of lists, maps with a non-string key, and maps whose values do not fit one parameter, such as structs | left out, as the binder never fills them |

A type from the last row is documented when it has a
[schema of its own](#types-that-describe-themselves), since a converter set with
`binder.SetParserDecoder` may read it.

No request can name a field whose tag holds a `.`, or in the query and in forms a
`[` or `]`, so such a field is left out. A `*multipart.FileHeader` is documented
only in a form.

How a nested struct or a map is documented depends on where it is sent:

- In the query it is one parameter with `style: deepObject`. A `Filter` field
  tagged `query:"filter"` documents `filter[min]=1&filter[max]=2`. The names
  inside come from the `query` tags, in a component such as `Filter_query`.
- In a form body it is one property, and the media type's `encoding` gives it the
  same style. An `Encoding` the route sets for the property wins.
- In a header or a cookie each field of the struct is a parameter with a dotted
  name (`X-Filter.Min`), since no OpenAPI style describes such an object. A map or
  a list of structs has no fixed names there and is left out, and so is a struct
  when neither it nor a field in it has a tag for that location.

A list of structs is documented as an array. The binder reads it by index
(`items[0][name]=a`), which no OpenAPI style can express. The same goes for a
`[]time.Time`, whose first item is `times[0]`.

The document also shows two options of a binder tag. `required`, as in
`form:"name,required"`, makes the field required. `default:`, as in
`query:"page,default:1"` or `default:a|b` for a list, sets the schema's `default`
and satisfies a `validate:"required"`, unless it is a zero value such as `0` or
`false`, which the validator refuses. An `openapi:"default:value"` directive
replaces the documented default.

A typed route binds each field on its own, so it fills some fields that `Bind`
does not, such as the `page` of an embedded `Page`. When its form body differs
from the struct's own component for that reason, it gets a component with a
`_typed` suffix.

### Struct field tags

- `json:"name"` sets the property name; `json:"-"` skips the field
- `json:",omitempty"` and `json:",omitzero"` make the field optional
  (not in `required`)
- `json:",string"` documents the field as `string`
- `openapi:"description:text"` sets the property description
- `openapi:"example:value"` sets the property example (auto-converted to the correct type;
  a list, map or struct is written as JSON, such as `example:[1,2]`)
- `openapi:"format:fmt"` sets the format (e.g., `email`, `uuid`, `date-time`)
- `openapi:"enum:a|b|c"` sets allowed enum values (pipe-separated); on a list or map
  they are the values of its elements
- `openapi:"default:value"` (converted to the field's type), `openapi:"pattern:regex"`,
  `openapi:"title:text"` and `openapi:"multipleOf:n"` set the keyword of the same name;
  `openapi:"uniqueItems"` marks a list whose items must differ; `openapi:"nullable"`
  allows `null` (except in `SchemaOf`)
- `openapi:"x-name:value"` adds an extension to the property; a value that is JSON
  (`5`, `true`, `[1,2]`, `{"a":1}`) is kept as such and anything else as text
- `openapi:"readOnly"`, `openapi:"writeOnly"` and `openapi:"deprecated"` set the
  flag of the same name
- `openapi:"-"` leaves the field out of every schema and parameter list, responses
  included, and on an embedded struct every field the struct promotes; binding
  and validation still treat them as normal fields. A hidden field still shadows
  the deeper fields of its name (the name its tag gives it in a body, and for the
  parameter binders the parameter's name, its tag name, else its Go name, in any
  case, but a cookie's tag name as written), which the decoders and binders then
  never fill, so none of them is documented in its place. A binder does not see a
  field tagged `-` for it, or one of a type it does not decode, such as a `func`,
  so there such a field shadows nothing
- `validate:"..."` turns the rules a `StructValidator` enforces into
  constraints; see [Validate rules](#validate-rules)

Combine several `openapi` directives with commas:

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
| `eq=v`, `ne=v` | a one-value `enum`, a `not` with the value of every `ne` |
| `unique` | `uniqueItems` on a list |
| `port` | an integer from 1 to 65535 |
| `email`, `uuid`, `url`, `uri`, `ipv4`, `ipv6`, `hostname`, `base64`, RFC 3339 `datetime` | `format`, unless the `openapi` tag set one |
| `startswith`, `endswith`, `contains`, `alpha`, `alphanum`, `numeric`, `number`, `hexadecimal`, `hexcolor`, `e164`, `ascii`, `jwt` | `pattern`; a schema holds one, so the first rule wins |
| `required_with`, `required_with_all`, `required_without`, `required_without_all`, `required_if`, `required_unless` | `if`/`then` entries under `allOf`, in 3.1+ documents only. As in the validator, a field counts as present when it holds a value: a non-empty string, a non-zero number, `true`, an array with such an item, or a non-null pointer, slice or map. A missing property, or a `null` where one is allowed, counts as what its field is left with: the binder's default or else the zero value, so `required_if=Active false` also holds without `active`. A pointer without a default is left `nil`, which equals `nil` but neither `0` nor `false`. A slice or map is compared by its length, so `required_if=Tags 0` holds for an empty list and for none, an array by the length of its type, and a boolean is true only for the value `true`. A rule is left out when no schema can tell which values equal its own, as for a `[]byte` in JSON and a length above 0, or a `json:",string"` float and a number other than 0. A rule does not apply to such a float in a spelling that can hide a 0, such as `0x0p0` or `1e-500` |

The tag's structure is followed: rules after `dive` apply to the elements, rules
between `keys` and `endkeys` are skipped, and after `omitempty` the rules an
empty value would break are left out: `min`, `gte`, `gt`, `len`, `oneof`, `eq`,
`port`, `startswith`, `endswith`, `contains`, an `ne` with the empty value and
every `pattern` rule but `ascii`. A number keeps a rule that 0 meets, such as
`gte=0` or `oneof=0 1`. On a pointer field `omitempty` leaves every rule in, as
the validator skips only a nil pointer. `omitzero` leaves the same rules out, on
a pointer field too, as the validator also skips a pointer to an empty value. A
`[]byte` gets base64 character counts (item counts in a parameter or a form,
where it is a list of numbers), a number quoted with `json:",string"` gets no
bounds, and a rule the schema cannot
express is ignored. Neither of those two gets an `enum` from `oneof`, `eq` or
`ne`, since the validator compares the bytes or the number and not its JSON
text. A byte slice that marshals itself, such as `net.IP`, gets no bounds and
no `enum` either, as its text can be of any length, and in a parameter
`json:",string"` changes nothing. The same holds for a number, a boolean, a list
or a map with a `MarshalText` or a `MarshalJSON`, such as a `type Level int`
written as `"debug"`, and for one a parameter or a form reads with an
`UnmarshalText`: the validator compares the Go value and not its text, so the
bounds, `enum` and `pattern` rules are left out. List the texts with the
`openapi` tag instead: `openapi:"enum:debug|info"`. The rules stay for a type
that hands the validator its text: all of them when it has a `ValidatorValue`
method, which is taken to return that text, and otherwise `oneof`, `eq` and `ne`
with a value the validator could not compare with the Go value, such as
`oneof=debug info` on a number or `oneof=01 02` on an integer, as used with
`RegisterCustomTypeFunc`. Neither applies to a number quoted with
`json:",string"`. Rules after `dive` treat an element as they would a field of
its type, so a `[]byte` element gets base64 counts and `omitempty` keeps every
rule on a pointer element.

On a `time.Duration`, which JSON holds as a number of nanoseconds, a limit such
as `min=1s` is documented in nanoseconds: `minimum: 1000000000`.

The tag is read with the validator's syntax. A rule with alternatives, such as
`eq=red|eq=blue`, is one the schema leaves out, as any of them may hold, and
`0x2C` and `0x7C` in a rule's parameter stand for a comma and a pipe:
`eq=a0x2Cb` is the value `a,b`.

### Describing the struct itself

A blank field tagged `openapi` sets what the object says about itself: `title`,
`description`, `deprecated`, an `x-` extension, or an `example` that is JSON and
replaces the assembled one. In a component for another format than JSON, such as
`Pet_cbor`, the assembled one stays when the `example` has a name or a type that the
component does not have. No example is assembled for a struct that CBOR writes as an
array.

```go
type Pet struct {
    _    struct{} `openapi:"title:Pet,description:A pet in the shop,x-resource:pets"`
    Name string   `json:"name"`
}
```

### Types that describe themselves

Reflection cannot know that a decimal is written as a string, or that an ID has a
shape. A type implementing `openapi.SchemaProvider` returns its own schema (from
a value or a pointer receiver, called on a zero value); a named struct becomes a
component like any model. For a type you cannot add a method to, such as
`time.Duration`, `Config.TypeSchemas` maps the Go type to a schema, written
inline and winning over both the provider and the built-in mapping:

```go
func (Money) OpenAPISchema() map[string]any {
    return map[string]any{"type": "string", "pattern": `^-?\d+(\.\d+)?$`, "example": "12.50"}
}

app.Use(openapi.New(openapi.Config{TypeSchemas: map[reflect.Type]any{
    reflect.TypeFor[time.Duration](): map[string]any{"type": "integer", "format": "int64", "description": "nanoseconds"},
}}))
```

An integer schema for `time.Duration` counts as nanoseconds: a rule such as
`min=1s` adds its limit in nanoseconds, whatever unit the schema describes.

A Go value, or its `reflect.Type`, in a schema position of either map (an item of
`oneOf`, `anyOf` or `allOf`, `items`, `properties`, a `discriminator` mapping) is
replaced by its type's schema, so a provider can stand for one of several types.
`openapi.OneOf`, `AnyOf`, `AllOf` and `WithDiscriminator` build those maps:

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
on a clash. `Config.SchemaName` picks the name instead (return `""` to keep the
default for a type); a chosen name is also numbered on a clash and restricted
to the characters a component name allows.

### XML bodies

A media type of `application/xml`, `text/xml` or ending in `+xml` is described by
`xml` tags instead of `json` ones, as a form media type is by `form` tags (the
component is named with an `_xml` suffix): `xml:"name"` names the property,
`xml:",attr"` marks an attribute, `xml:"items>item"` a list wrapped in an element,
`xml:"-"` skips the field and `omitempty` makes it optional. A tagged
`XMLName xml.Name` field names the root element. Fields that are not elements of
their own (`,any`, `,comment` and `,innerxml`) are left out. The fields of an
embedded struct are part of the outer one, whatever its tag says besides `-`, and
its `XMLName` names the outer element when that has none.

The types are described as `encoding/xml` writes them, which differs from the
[supported types](#supported-types) of JSON in these:

| Go type | OpenAPI type |
|:--------|:-------------|
| implements `xml.Marshaler`, or `xml.MarshalerAttr` in an attribute | `{}` (custom output cannot be predicted) |
| implements `json.Marshaler` | `string` with a value-receiver `MarshalText`, `{}` with a pointer-receiver one, else the schema of its kind |
| `[]byte`, or a slice of another type whose kind is `uint8` | `string`, the bytes as they are and not base64 |
| `[N]byte` | `string`; `encoding/xml` writes it but cannot read it, so a request with one fails |
| `json.Number` | `string` |

The `openapi` tag of a field that differs is read as for [CBOR](#cbor-bodies). A
`[]byte` gets no bounds from `validate`, which counts bytes and not characters.
