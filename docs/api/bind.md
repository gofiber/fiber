---
id: bind
title: 📎 Bind
description: Binds the request and response items to a struct.
sidebar_position: 4
toc_max_heading_level: 4
---

Bindings parse request bodies, query parameters, cookies, headers, path parameters, and response headers into structs or [maps](#binding-into-maps).

:::info
Bound string values alias the request buffers, so they are valid only within the handler:
copy the data you need to keep. The [`Immutable`](./ctx.md) setting does not apply to
bound values. [Read more...](../#zero-allocation)
:::

The examples print bound strings with `%q`: a value from the request can carry line breaks and terminal escape sequences, which printed as they are could forge log lines.

## Binders

- [All](#all)
- [Body](#body)
  - [CBOR](#cbor)
  - [Form](#form)
  - [JSON](#json)
  - [MsgPack](#msgpack)
  - [XML](#xml)
- [Cookie](#cookie)
- [Header](#header)
- [Query](#query)
- [RespHeader](#respheader)
- [URI](#uri)

### All

The `All` function binds data from URL parameters, the request body, query parameters, headers, and cookies into `out`. Sources are applied in the following order using struct field tags.

#### Precedence Order

The binding sources have the following precedence:

1. URL Parameters (URI)
2. Request Body (e.g., JSON or form data)
3. Query Parameters
4. Request Headers
5. Cookies

:::info
The request body is only included as a binding source when the request has both a non-empty body **and** a non-empty `Content-Type` header. Without a `Content-Type` the body is not read, so a streamed body stays available to [`BodyStream`](./ctx.md#bodystream).
:::

Each source fills only the top-level fields of `out` that are still at their zero value, so the first source in the order that provides a non-zero value for a field wins. A non-zero value you set on `out` before the call is never overwritten. A zero one counts as unset, so a source can fill it, and a zero value from an earlier source (`0`, `""`, `false`) does not stop a later source from filling the field. A nested struct, slice or map that an earlier source set, even partly, is kept as a whole, so a later source cannot fill its remaining zero fields; [`MergeNested`](#mergenested) makes nested structs merge field by field instead. Fields promoted from an embedded struct, or from an embedded pointer to an exported struct type, merge one by one like the fields of `out` itself, also into the struct such a pointer points to when you set it before the call, so don't point it at a value shared between requests. An embedded struct that a built-in bind tag names, such as `json:"meta"`, counts as a nested struct, and so does one that implements `encoding.TextUnmarshaler`, which the sources decode from one value. A configured [`StructValidator`](#validation) runs once, on the merged struct.

A route parameter that the request omitted, such as an optional `:id?`, is not bound by `All`, so it leaves its field unset and a later source can fill it. A parameter whose `uri` tag has a [`default`](#default-fields) or `required` option is still supplied as an empty string, as [`URI`](#uri) does it: a default stays unused, and a later source cannot fill a pointer or slice field.

`out` must be a non-nil pointer to a struct. Anything else, such as a map, returns `fiber.ErrUnprocessableEntity`. If a source fails to bind, `All` stops and returns that error without trying the remaining sources.

```go title="Signature"
func (b *Bind) All(out any) error
```

```go title="Example"
type User struct {
    Name      string                `query:"name" json:"name" form:"name"`
    Email     string                `json:"email" form:"email"`
    Locale    string                `header:"Accept-Language"`
    Theme     string                `json:"theme" cookie:"theme"`
    ID        int                   `uri:"id" query:"id" json:"id" form:"id"`
}

app.Post("/users", func(c fiber.Ctx) error {
    user := new(User)

    if err := c.Bind().All(user); err != nil {
        return err
    }

    // All available data is now bound to the user struct
    return c.JSON(user)
})
```

:::caution
A source with no tag for a field still fills it from a key that matches the field's Go name, in any letter case for query, form and JSON (the default XML decoder needs the exact name, `<Locale>`). With the struct above, `?locale=fr`, a JSON `{"locale":"fr"}` and a form field `LOCALE=fr` all fill `Locale`, and since the body and the query come before the headers, they win over `Accept-Language`. So don't bind a value the client must not choose, such as a role or user ID that an authenticating proxy sends in a header, or a session ID: read it from the one source you trust, such as `c.Get("X-User-Role")` behind a proxy that overwrites that header. To keep a field to the sources it is tagged for, tag it `-` for each of the others, as in `uri:"-" query:"-" json:"-" form:"-" xml:"-" cookie:"-"`, plus `cbor:"-"` and `msgpack:"-"` if you configure those decoders. A `json:"-"` tag also leaves the field out of `c.JSON`.
:::

#### Custom Precedence

By default, the `All` method binds data in the following precedence order: `URI params -> Body -> Query -> Headers -> Cookies`.
If you need to override this behavior, you can define a custom precedence order for your struct using the `binding_source` tag.

```go title="Example"
type CustomPrecedenceReq struct {
    // Specify the priority for binding using the binding_source tag.
    // In this example, query parameters take highest priority, followed by headers.
    // The tag can be placed on any top-level field in the struct.
    Name string `binding_source:"query,header,cookie,body,uri" query:"name" header:"x-name" json:"name"`
}

app.Post("/users", func(c fiber.Ctx) error {
    req := new(CustomPrecedenceReq)
    if err := c.Bind().All(req); err != nil {
        return err
    }
    // req.Name will take the value from the query parameter if it exists, otherwise header, etc.
    return c.JSON(req)
})
```

:::info
For maximum performance, Fiber caches the precedence resolution per `reflect.Type` to reduce repeated parsing overhead.
The `binding_source` tag must be placed on a **top-level** field of the struct (tags inside embedded structs are ignored), and a struct may only contain **one** `binding_source` tag.

- The valid source names are `uri`, `body`, `query`, `header`, and `cookie`. They are case-sensitive, surrounding spaces are ignored, and a name listed twice counts once, at its first position.
- If you omit sources from the tag (e.g., `binding_source:"query"`), the omitted sources (body, header, etc.) will **not** be bound at all.
- If an invalid source name is provided in the tag (e.g., `binding_source:"invalid"`), or the struct carries more than one `binding_source` tag, `All` returns a plain error. It is not a `*BindError`: the mistake is in your struct, not in the request, so the default error handler answers with 500, even when `WithAutoHandling` is on.

:::

### Body

Binds the request body to a struct.

Use tags that match the content type. For example, to parse a JSON body with an `Email` field, declare `json:"email"`.

| Content-Type                        | Struct Tag |
| ----------------------------------- | ---------- |
| `application/x-www-form-urlencoded` | `form`     |
| `multipart/form-data`               | `form`     |
| `application/json`                  | `json`     |
| `application/xml`                   | `xml`      |
| `text/xml`                          | `xml`      |
| `application/vnd.msgpack`           | `msgpack`  |
| `application/cbor`                  | `cbor`     |

The decoder is chosen from the `Content-Type` header. The media type is matched case-insensitively and its parameters, such as `charset`, are ignored. A structured syntax suffix selects the matching format, so `application/vnd.api+json` binds as JSON, `application/problem+xml` as XML and `application/foo+cbor` as CBOR. Where a subtype has several, the one after the last `+` counts ([RFC 6838, Section 4.2](https://www.rfc-editor.org/rfc/rfc6838#section-4.2)): `application/did+ld+json` binds as JSON. MsgPack matches only `application/vnd.msgpack`, not a `+msgpack` suffix. [Custom binders](#mimetypes-and-body) are consulted first. If no decoder matches, or the header is empty, `Body` returns `fiber.ErrUnprocessableEntity` (422). MsgPack and CBOR bodies also need a decoder in the app config, see [MsgPack](#msgpack) and [CBOR](#cbor).

The JSON, XML, MsgPack and CBOR decoders are given what [`c.Body()`](./ctx.md#body) returns, with the request's `Content-Encoding` undone. A body that cannot be read that way fails the bind with the status `c.Body()` answers it with, whichever method decodes it (`Body`, `JSON`, `XML`, `MsgPack`, `CBOR` or `All`): `fiber.ErrUnsupportedMediaType` (415) for a coding other than `gzip` (or `x-gzip`), `deflate`, `br` (or `brotli`), `zstd` and `identity`, or for more than one coding besides `identity`, `fiber.ErrNotImplemented` (501) for `compress` or `x-compress` alone, both with an `Accept-Encoding` response header that names the codings accepted ([RFC 9110 §12.5.3](https://www.rfc-editor.org/rfc/rfc9110#section-12.5.3)), and `fiber.ErrRequestEntityTooLarge` (413) for a streamed body that is larger than [`BodyLimit`](./fiber.md#bodylimit) or one that is larger than [`DecompressedBodyLimit`](./fiber.md#decompressedbodylimit) once decompressed. If that is negative, every coding but `identity` is refused with `415`. These are returned as they are in both error-handling modes, and [`WithAutoHandling`](#withautohandling) sets their status instead of `400`. A body that is not in the coding it names is a parse failure like any other. A [custom context](./app.md#newwithcustomctx) is read through its own `Body` method, which it may replace, and the decoder is given whatever that method returns, so these errors are not returned for it, except by `All` as said below. One that keeps the `Body` of `DefaultCtx` gets the text of the error in the body's place, which the decoder reads as the payload, and that method sets the status on the response, with `Accept-Encoding` for `415` and `501`; `WithAutoHandling` replaces that status with `400` when the decoder fails. `All` reads a streamed body itself before it calls `Body`, so for a custom context too it fails with `fiber.ErrRequestEntityTooLarge` (413), in both error-handling modes, when a streamed body is larger than `BodyLimit`, whatever its media type.

An XML, MsgPack or CBOR decoder that panics on a body fails the bind, as one that returns an error does. The client picks the decoder with its `Content-Type`, so a decoder's bug would otherwise be open to it on every route that binds a body. For the same reason an XML body fails the bind with an `*xml.UnsupportedTypeError`, before `XMLDecoder` runs, if the destination holds a struct that embeds itself (`type Comment struct { *Comment }`) or a slice of itself: `encoding/xml` follows such a type until the stack overflows, which ends the server. Tag the field `xml:"-"` to bind the rest. A panic while decoding JSON is not recovered: `encoding/json` returns an error for a body it cannot decode, so the panic comes from a method of your own, such as an `UnmarshalJSON`, or from a destination type the package cannot fill: one that embeds a nil pointer to a type with its own `UnmarshalJSON` or `UnmarshalText` (`struct { *time.Time }`), or a pointer to an unexported struct under a `json` name. Use a named field or embed the value instead. The panic goes on to the [Recover](../middleware/recover.md) middleware if you use it.

```go title="Signature"
func (b *Bind) Body(out any) error
```

```go title="Example"
type Person struct {
    Name  string `json:"name" xml:"name" form:"name" msgpack:"name"`
    Email string `json:"email" xml:"email" form:"email" msgpack:"email"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Body(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"

    // ...
})
```

Test the handler with these `curl` commands:

```bash
# JSON
curl -X POST -H "Content-Type: application/json" --data "{\"name\":\"john\",\"email\":\"john@doe.com\"}" localhost:3000

# MsgPack
curl -X POST -H "Content-Type: application/vnd.msgpack" --data-binary $'\x82\xa4name\xa4john\xa5email\xacjohn@doe.com'  localhost:3000

# XML
curl -X POST -H "Content-Type: application/xml" --data "<login><name>john</name><email>john@doe.com</email></login>" localhost:3000

# Form URL-Encoded
curl -X POST -H "Content-Type: application/x-www-form-urlencoded" --data "name=john&email=john@doe.com" localhost:3000

# Multipart Form
curl -X POST -F name=john -F email=john@doe.com http://localhost:3000
```

### CBOR

> **Note:** Before using any CBOR-related features, make sure to follow the [CBOR setup instructions](../guide/advance-format.md#cbor). Fiber does not ship a CBOR implementation: until `CBORDecoder` is set in the app config, binding fails with `binder.ErrUnimplementedCBOR`.

Binds the request CBOR body to a struct.

Use the struct tag that matches the content type. For example, to parse a CBOR body with an `Email` field, declare `cbor:"email"`.

```go title="Signature"
func (b *Bind) CBOR(out any) error
```

```go title="Example"
// Field names should start with an uppercase letter
type Person struct {
    Name  string `cbor:"name"`
    Email string `cbor:"email"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().CBOR(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"

    // ...
})
```

Test it with this `curl` command, once `CBORDecoder` is set:

```bash
curl -X POST -H "Content-Type: application/cbor" --data-binary $'\xa2dnamedjohneemailljohn@doe.com' localhost:3000
```

### Form

Binds the request or multipart form body data to a struct.

Use the struct tag that matches the content type. For example, to parse a form body with an `Email` field, declare `form:"email"`.

```go title="Signature"
func (b *Bind) Form(out any) error
```

```go title="Example"
type Person struct {
    Name  string `form:"name"`
    Email string `form:"email"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Form(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"

    // ...
})
```

Run tests with the following `curl` commands for both `application/x-www-form-urlencoded` and `multipart/form-data`:

```bash
curl -X POST -H "Content-Type: application/x-www-form-urlencoded" --data "name=john&email=john@doe.com" localhost:3000
```

```bash
curl -X POST -H "Content-Type: multipart/form-data" -F "name=john" -F "email=john@doe.com" localhost:3000
```

:::info
If you need to bind multipart file, you can use `*multipart.FileHeader`, `*[]*multipart.FileHeader` or `[]*multipart.FileHeader` as a field type. A request without that part leaves the field `nil` or empty and does not fail the bind, so check the field before you use it.
:::

```go title="Example"
type Person struct {
    Name  string                `form:"name"`
    Email string                `form:"email"`
    Avatar *multipart.FileHeader `form:"avatar"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Form(p); err != nil {
        return err
    }
    if p.Avatar == nil { // no "avatar" part in the request
        return fiber.NewError(fiber.StatusBadRequest, "avatar is required")
    }

    log.Printf("%q", p.Name)            // "john"
    log.Printf("%q", p.Email)           // "john@doe.com"
    log.Printf("%q", p.Avatar.Filename) // "file.txt"

    // ...
})
```

Run tests with the following `curl` command:

```bash
curl -X POST -H "Content-Type: multipart/form-data" -F "name=john" -F "email=john@doe.com" -F 'avatar=@filename' localhost:3000
```

:::info
`Form` reads only the request body, never the query string. A `multipart/form-data` body is read with the app's [`BodyLimit`](fiber.md#bodylimit) as its size limit, or for a `Content-Encoding: gzip` body with [`DecompressedBodyLimit`](fiber.md#decompressedbodylimit), which bounds its size after decompression. A larger body fails with an error that wraps `fiber.ErrRequestEntityTooLarge` (413) and `fasthttp.ErrBodyTooLarge`, in both error-handling modes, and so does a larger urlencoded body under [`StreamRequestBody`](fiber.md#streamrequestbody). A form under a `Content-Encoding` that the form parser would not undo as [`c.Body()`](./ctx.md#body) does (any coding on a urlencoded form, or anything but one `gzip` (or `x-gzip`) on a multipart form) is not bound and fails with `binder.ErrFormContentEncoding`. If `DecompressedBodyLimit` is negative, any compressed form fails with `fiber.ErrUnsupportedMediaType` (415) instead.

On a form request, `Form` and `Body` also lowercase the case-insensitive parts of the request's own `Content-Type` (the media type and the parameter names, never the `boundary` value), so copy a value you read earlier from `Get(HeaderContentType)` if you need it to outlive the call, see [FormValue](./ctx.md#formvalue). Other body types leave the header untouched.

A multipart form keeps its parts by name, not in the order they were sent, so they are bound in the sorted order of their names, and the same part wins on every bind of the form. A name in bracket notation is bound under its dotted key, together with the names that give the same key: of `user.role` and `user[role]`, a field takes the value of `user[role]`, the last, and a slice takes those of both. A file field takes the first file of its key, as it does when one name is sent twice, so of `user.avatar` and `user[avatar]` it gets the file of `user.avatar`. Of the keys that address one field, such as `role` and `Role`, the one whose first name sorts last wins, so of `team.name`, `team[Name]` and `team[name]` it is `team[Name]`. Files go by their keys instead: of the file parts `avatar` and `Avatar` the file of `avatar` wins, and of `user.avatar` and `user[Avatar]` that of `user.avatar`, whose key sorts after `user.Avatar`.
:::

#### Nested and Array Form Fields

A form body is a flat list of key/value pairs, so structure lives in the field name. The notations below work for both `application/x-www-form-urlencoded` and `multipart/form-data`, and identically for [query parameters](#query).

| Notation           | Example                      | Binds to                             |
| ------------------ | ---------------------------- | ------------------------------------ |
| Repeated key       | `colors=red&colors=blue`     | slice of scalars                     |
| Empty brackets     | `colors[]=red&colors[]=blue` | slice of scalars                     |
| Bracket field      | `address[city]=Berlin`       | field of a nested struct             |
| Dot field          | `address.city=Berlin`        | field of a nested struct             |
| Indexed brackets   | `items[0][sku]=A1`           | field of a struct slice element      |
| Dot index          | `items.0.sku=A1`             | field of a struct slice element      |
| Mixed index/field  | `items[0].sku=A1`            | field of a struct slice element      |
| Map key            | `attributes[color]=red`      | entry of a [map field](#map-fields)  |
| Dot map key        | `attributes.color=red`       | entry of a [map field](#map-fields)  |

Bracket and dot notation are interchangeable and can be nested up to 64 segments deep (`items[0][sku]` has three). A key with more segments fails a bind into a struct with `binder.ErrKeyTooDeep`; map destinations are not limited:

```go title="Struct"
type Address struct {
    City string `form:"city"`
    Zip  string `form:"zip"`
}

type Item struct {
    SKU string `form:"sku"`
    Qty int    `form:"qty"`
}

type Order struct {
    Colors  []string `form:"colors"`
    Address Address  `form:"address"`
    Items   []Item   `form:"items"`
}
```

```bash title="curl"
curl -X POST http://localhost:3000/orders \
  --data "colors[]=red&colors[]=blue" \
  --data "address[city]=Berlin&address.zip=10115" \
  --data "items[0][sku]=A1&items[0].qty=2&items.1.sku=B2&items.1.qty=5"
```

```go title="Result"
Order{
    Colors:  []string{"red", "blue"},
    Address: Address{City: "Berlin", Zip: "10115"},
    Items:   []Item{{SKU: "A1", Qty: 2}, {SKU: "B2", Qty: 5}},
}
```

:::caution
An index only ever addresses a struct field. `colors[0]=red` and `colors.0=red` do **not** fill a `[]string`. With the default decoder the value is dropped and no error is returned; after `SetParserDecoder(ParserConfig{IgnoreUnknownKeys: false})` the same input fails with `schema: invalid path "colors.0"`. Use a repeated key or `colors[]` for slices of scalars.

Indexes above 1000 are rejected: `items.1001.sku=A1` fails with `schema: index exceeds parser limit`.

A struct with a slice of structs inside a slice element, or below a field that refers back to its own type (`Children []Category`, `Mother, Father *Person`), gets a slice for every element or level a key reaches, so for such a struct the keys are limited by the memory their indexes can make a bind allocate. Every index after a key's first, such as the `3` in `items[0][variants][3][sku]`, counts as its value plus one, and so does a first index that does not follow the first field name in a struct that refers back to its own type, such as the `1000` in `mother[father][phones][1000][number]`. Keys that share everything up to an index count it once, and each counted element weighs as much as the largest element of such a slice in the struct. Keys that add up to more than 8 MiB fail the bind with `binder.ErrTooManyElements`. For example, 30 lines of 50 variants of 160 bytes each, sent as `lines[l][variants][v][field]`, count 30 times 1 + 2 + ... + 50, that is 38,250 elements or about 6 MiB, and still bind. Only the key is read, so a numeric map key at such a position, such as the `2026` in `items[0][stock][2026]`, counts as well.
:::

:::note
The struct field tag never contains the brackets or the index. `colors[]`, `colors[0]` and `colors.0` all resolve against `form:"colors"`.
:::

#### Map Fields

A `map[string]T` field collects every key under its name. Everything after the field name becomes the map key, as sent: `attributes[color]` and `attributes.color` both give `color`, and `attributes[a][b]` gives `a.b`. Values are converted like any other field, so `T` can be any scalar a struct field could hold, or a slice of one. Other map fields, such as `map[string]Address`, `map[int]string`, `map[string]any`, a nested map or a pointer to a map, are skipped without an error. Query strings work the same with `query` tags.

```go title="Struct"
type Filter struct {
    Attributes map[string]string   `form:"attributes"`
    Tags       map[string][]string `form:"tags"`
    Limits     map[string]int      `form:"limits"`
}
```

```bash title="curl"
curl -X POST http://localhost:3000/products \
  --data "attributes[color]=red&attributes.size=m" \
  --data "tags[sale]=yes&tags[sale]=new&limits[max]=5"
```

```go title="Result"
Filter{
    Attributes: map[string]string{"color": "red", "size": "m"},
    Tags:       map[string][]string{"sale": {"yes", "new"}},
    Limits:     map[string]int{"max": 5},
}
```

A map of slices keeps repeated values, and splits comma-separated ones when `EnableSplittingOnParsers` is on. A map of single values keeps the last value. A value that can't be converted fails the bind with the full key in the error, such as `"limits.max"`, and a map with no matching keys is left `nil`, or fails the bind when the tag has `required`. A map that is already set is added to, not replaced, so don't pre-fill the field with a map other requests share.

### JSON

Binds the request JSON body to a struct.

Use the struct tag that matches the content type. For example, to parse a JSON body with an `Email` field, declare `json:"email"`.

```go title="Signature"
func (b *Bind) JSON(out any) error
```

```go title="Example"
type Person struct {
    Name  string `json:"name"`
    Email string `json:"email"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().JSON(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"

    // ...
})
```

Run tests with the following `curl` command:

```bash
curl -X POST -H "Content-Type: application/json" --data "{\"name\":\"john\",\"email\":\"john@doe.com\"}" localhost:3000
```

### MsgPack

> **Note:** Before using any MsgPack-related features, make sure to follow the [MsgPack setup instructions](../guide/advance-format.md#msgpack).

Binds the request MsgPack body to a struct.

Use the struct tag that matches the content type. For example, to parse a MsgPack body with an `Email` field, declare `msgpack:"email"`.

> Fiber does not bundle a MsgPack implementation. Set `MsgPackDecoder` in the app config to the `Unmarshal` function of the library you picked; until then, binding fails with `binder.ErrMsgPackNotConfigured`. Libraries such as [shamaton-msgpack](https://github.com/shamaton/msgpack) read `msgpack` struct tags. If you use another library, you may need to update the struct tags accordingly.

A body that is cut short, declares more data than it holds, or nests its arrays and maps more than 10,000 deep fails the bind before the decoder gets it. See the [MsgPack guide](../guide/advance-format.md#msgpack).

```go title="Signature"
func (b *Bind) MsgPack(out any) error
```

```go title="Example"
type Person struct {
    Name  string `msgpack:"name"`
    Email string `msgpack:"email"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().MsgPack(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"

    // ...
})
```

Run tests with the following `curl` command, once `MsgPackDecoder` is set:

```bash
curl -X POST -H "Content-Type: application/vnd.msgpack" --data-binary $'\x82\xa4name\xa4john\xa5email\xacjohn@doe.com'  localhost:3000
```

### XML

Binds the request XML body to a struct.

Use the struct tag that matches the content type. For example, to parse an XML body with an `Email` field, declare `xml:"email"`.

```go title="Signature"
func (b *Bind) XML(out any) error
```

```go title="Example"
// Field names should start with an uppercase letter
type Person struct {
    Name  string `xml:"name"`
    Email string `xml:"email"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().XML(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"

    // ...
})
```

Run tests with the following `curl` command:

```bash
curl -X POST -H "Content-Type: application/xml" --data "<login><name>john</name><email>john@doe.com</email></login>" localhost:3000
```

### Cookie

This method is similar to [Body Binding](#body), but for cookie parameters.
Use the struct tag `cookie`. For example, to parse a cookie into an `Age` field, declare `cookie:"age"`.

```go title="Signature"
func (b *Bind) Cookie(out any) error
```

```go title="Example"
type Person struct {
    Name string `cookie:"name"`
    Age  int    `cookie:"age"`
    Job  bool   `cookie:"job"`
}

app.Get("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Cookie(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name) // "Joseph"
    log.Println(p.Age)       // 23
    log.Println(p.Job)       // true
})
```

Run tests with the following `curl` command:

```bash
curl --cookie "name=Joseph; age=23; job=true" http://localhost:8000/
```

A tagged field binds the cookie [`c.Cookies`](./ctx.md#cookies) returns for its tag: a name sent more than once binds its first value, so a slice field gets the elements of that one cookie, and only the exact spelling counts. With `token=a; Token=b`, a `cookie:"token"` field gets `a`, and `Token=b` alone binds nothing; neither does `Auth.token` for a field promoted from an embedded `Auth`. A field of a nested struct, of a slice of structs or of a map binds from its dotted path with every tag spelled as written and an index in plain digits, such as `auth.token`, `items.0.token` or `meta.key`, so `auth.Token` or `items.00.token` binds nothing; cookie names are not read in bracket notation. A field without a `cookie` tag matches its Go name ignoring case, so tag a field whose value has to be the one `c.Cookies` returns.

### Header

This method is similar to [Body Binding](#body), but for request headers.
Use the struct tag `header`. For example, to parse a request header into an `Email` field, declare `header:"email"`.

```go title="Signature"
func (b *Bind) Header(out any) error
```

```go title="Example"
type Person struct {
    Name     string   `header:"name"`
    Email    string   `header:"email"`
    Products []string `header:"products"`
}

app.Get("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Header(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"
    // Depending on fiber.Config{EnableSplittingOnParsers: false} - default
    log.Printf("%q", p.Products) // ["shoe,hat"]
    // With fiber.Config{EnableSplittingOnParsers: true}
    // log.Printf("%q", p.Products) // ["shoe" "hat"]

    // ...
})
```

Run tests with the following `curl` command:

```bash
curl "http://localhost:3000/" -H "name: john" -H "email: john@doe.com" -H "products: shoe,hat"
```

Header names are matched case-insensitively, and lines whose names differ only in letter case count as one header, also with [`DisableHeaderNormalizing`](./fiber.md#disableheadernormalizing). A map keeps the names as they are stored. A field promoted from an embedded struct binds from its own name only: with an embedded `Auth`, `Auth.X-Token` is not read for its `header:"X-Token"` field. A header sent on several lines, such as `-H "products: shoe" -H "products: hat"`, fills a slice with one element per line, with or without `EnableSplittingOnParsers`. With `EnableSplittingOnParsers`, each line's value is also split at its commas, the spaces and tabs around each element are removed and empty elements are skipped, so `products: shoe, hat,` followed by `products: glove` gives `["shoe", "hat", "glove"]`. A value made only of empty elements, such as `products: ,`, binds as an empty value does. Quoted strings are not parsed: a comma inside one splits as well, so `"a, b"` gives two elements.

### Query

This method is similar to [Body Binding](#body), but for query parameters.
Use the struct tag `query`. For example, to parse a query parameter into an `Email` field, declare `query:"email"`.

```go title="Signature"
func (b *Bind) Query(out any) error
```

```go title="Example"
type Person struct {
    Name     string   `query:"name"`
    Email    string   `query:"email"`
    Products []string `query:"products"`
}

app.Get("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Query(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"
    // Depending on fiber.Config{EnableSplittingOnParsers: false} - default
    log.Printf("%q", p.Products) // ["shoe,hat"]
    // With fiber.Config{EnableSplittingOnParsers: true}
    // log.Printf("%q", p.Products) // ["shoe" "hat"]

    // ...
})
```

Run tests with the following `curl` command:

```bash
curl "http://localhost:3000/?name=john&email=john@doe.com&products=shoe,hat"
```

:::info
`EnableSplittingOnParsers` applies to the Cookie, Form, Header, Query, and RespHeader binders. The Header and RespHeader binders also remove the spaces and tabs around each element and skip empty elements (see [Header](#header)); the Cookie, Form and Query binders keep each element as written. A value whose key is longer than 1,024 bytes is not split: a slice of strings or a map of them gets it as one element. A slice of numbers, such as `[]int`, reads a comma-separated value as a list either way, with splitting on or off. For more parser settings, please refer to [Config](fiber.md#enablesplittingonparsers)
:::

#### Array Query Parameters

Fiber supports several formats for passing array values via query parameters. The following table gives an overview:

| Format                   | Example                                        | Requires `EnableSplittingOnParsers` |
| ------------------------ | ---------------------------------------------- | ----------------------------------- |
| Repeated key             | `?colors=red&colors=blue`                      | No                                  |
| Bracket notation         | `?colors[]=red&colors[]=blue`                  | No                                  |
| Comma-separated          | `?colors=red,blue`                             | **Yes**                             |
| Indexed bracket notation | `?posts[0][title]=Hello&posts[1][title]=World` | No                                  |
| Nested bracket notation  | `?preferences[tags]=golang,api`                | No (comma splitting: **Yes**)       |
| Dot notation             | `?user.name=Alice&posts.0.title=Hello`         | No                                  |
| [Map key](#map-fields)   | `?attributes[color]=red&attributes.size=m`     | No (comma splitting: **Yes**)       |

##### Repeated Key

The most common approach. Repeat the same query key for each value:

```text
GET /api?colors=red&colors=blue&colors=green
```

```go title="Struct"
type Filter struct {
    Colors []string `query:"colors"`
}
// Result: Colors = ["red", "blue", "green"]
```

```bash title="curl"
curl "http://localhost:3000/api?colors=red&colors=blue&colors=green"
```

A repeated key bound into a field that is not a slice keeps its **last** value, so `?name=a&name=b` gives `b`.

##### Bracket Notation

Append `[]` to the key name. This is common in PHP-style and JavaScript frameworks:

```text
GET /api?colors[]=red&colors[]=blue&colors[]=green
```

```go title="Struct"
type Filter struct {
    Colors []string `query:"colors"`
}
// Result: Colors = ["red", "blue", "green"]
```

```bash title="curl"
curl "http://localhost:3000/api?colors[]=red&colors[]=blue&colors[]=green"
```

:::note
The struct field tag stays `query:"colors"` (without brackets). Fiber strips a `[]` at the end of the key. Anywhere else it stays, so `col[]ors` matches no field.
:::

##### Comma-Separated Values

Pass multiple values in a single parameter, separated by commas. This format requires [`EnableSplittingOnParsers`](fiber.md#enablesplittingonparsers) to be set to `true`.

```text
GET /api?colors=red,blue,green
```

```go title="Struct"
type Filter struct {
    Colors []string `query:"colors"`
}
```

```go title="App Setup"
// EnableSplittingOnParsers is required for comma splitting
app := fiber.New(fiber.Config{
    EnableSplittingOnParsers: true,
})
// Result: Colors = ["red", "blue", "green"]
```

Without `EnableSplittingOnParsers`, the entire string `"red,blue,green"` is treated as a **single** element. With it, only slice fields are split: a `string` field keeps its commas.

```go title="Default behavior (EnableSplittingOnParsers: false)"
// GET /api?colors=red,blue,green
// Result: Colors = ["red,blue,green"]  ← single element
```

```bash title="curl"
curl "http://localhost:3000/api?colors=red,blue,green"
```

You can also mix comma-separated values with repeated keys when splitting is enabled:

```text
GET /api?hobby=soccer&hobby=basketball,football
```

```go
type Query struct {
    Hobby []string `query:"hobby"`
}
// With EnableSplittingOnParsers: true
// Result: Hobby = ["soccer", "basketball", "football"]  ← 3 elements
```

##### Indexed Bracket Notation (Nested Structs)

Use indexed brackets to bind arrays of nested structs:

```text
GET /api?posts[0][title]=Hello&posts[0][author]=Alice&posts[1][title]=World&posts[1][author]=Bob
```

```go title="Struct"
type Post struct {
    Title  string `query:"title"`
    Author string `query:"author"`
}

type Request struct {
    Posts []Post `query:"posts"`
}
// Result: Posts = [{Title: "Hello", Author: "Alice"}, {Title: "World", Author: "Bob"}]
```

```bash title="curl"
curl "http://localhost:3000/api?posts[0][title]=Hello&posts[0][author]=Alice&posts[1][title]=World&posts[1][author]=Bob"
```

##### Nested Bracket Notation (Without Index)

Use bracket notation to access fields of a nested struct:

```text
GET /api?preferences[tags]=golang,api
```

```go title="Struct"
type Preferences struct {
    Tags *[]string `query:"tags"`
}

type Profile struct {
    Prefs *Preferences `query:"preferences"`
}
// With EnableSplittingOnParsers: true
// Result: *Prefs.Tags = ["golang", "api"]
```

```bash title="curl"
curl "http://localhost:3000/api?preferences[tags]=golang,api"
```

:::note
Pointer fields (`*[]string`, `*Preferences`) let you distinguish between a missing parameter (`nil`) and an empty one. When the parameter is present, Fiber allocates the pointer automatically.
:::

##### Dot Notation

Nested fields and indexes have a dot equivalent, and the two can be mixed within one request. Empty brackets are the exception, `colors[]` has no dot form:

```text
GET /api?user.name=Alice&posts.0.title=Hello&posts[1].title=World
```

```go title="Struct"
type Post struct {
    Title string `query:"title"`
}

type User struct {
    Name string `query:"name"`
}

type Request struct {
    User  User   `query:"user"`
    Posts []Post `query:"posts"`
}
// Result: User = {Name: "Alice"}, Posts = [{Title: "Hello"}, {Title: "World"}]
```

Query and form binding share the same decoder, so the full notation reference in [Nested and Array Form Fields](#nested-and-array-form-fields) applies here too, including the caveat that an index never fills a slice of scalars.

### RespHeader

This method is similar to [Body Binding](#body), but for response headers.
Use the struct tag `respHeader`. For example, to parse a response header into an `Email` field, declare `respHeader:"email"`.

It reads the headers of the response being built, such as those set by earlier handlers or middleware, not the request headers.

```go title="Signature"
func (b *Bind) RespHeader(out any) error
```

```go title="Example"
type Person struct {
    Name     string   `respHeader:"name"`
    Email    string   `respHeader:"email"`
    Products []string `respHeader:"products"`
}

app.Get("/", func(c fiber.Ctx) error {
    // Response headers, set here for the example
    c.Set("name", "john")
    c.Set("email", "john@doe.com")
    c.Set("products", "shoe,hat")

    p := new(Person)

    if err := c.Bind().RespHeader(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)  // "john"
    log.Printf("%q", p.Email) // "john@doe.com"
    // Depending on fiber.Config{EnableSplittingOnParsers: false} - default
    log.Printf("%q", p.Products) // ["shoe,hat"]
    // With fiber.Config{EnableSplittingOnParsers: true}
    // log.Printf("%q", p.Products) // ["shoe" "hat"]

    // ...
    return nil
})
```

With `EnableSplittingOnParsers`, a response header value is split as a request header value is, see [Header](#header).

### URI

This method is similar to [Body Binding](#body), but for path parameters.
Use the struct tag `uri`. For example, to parse a path parameter into an `Email` field, declare `uri:"email"`.

```go title="Signature"
func (b *Bind) URI(out any) error
```

```go title="Example"
// GET http://example.com/user/111
app.Get("/user/:id", func(c fiber.Ctx) error {
    param := struct {
        ID uint `uri:"id"`
    }{}

    if err := c.Bind().URI(&param); err != nil {
        return err
    }

    // ...
    return c.SendString(fmt.Sprintf("User ID: %d", param.ID))
})
```

:::note
`URI` binds the values as `c.Params` returns them. With [`UnescapePath`](fiber.md#unescapepath) off (the default) they are still percent-encoded, so `/user/a%20b` binds `a%20b`.

Tag a field `uri:"*"` or `uri:"+"` for the first wildcard or plus parameter of the route, and `uri:"*2"` for the second wildcard.
:::

## Binding into Maps

The Cookie, Form, Header, Query, RespHeader, and URI binders can fill a `map[string]string` or a `map[string][]string` instead of a struct. Pass the map or a pointer to it. The keys are the names found in the request, so no struct tags are needed. `Body` does the same for form content types; JSON, XML, CBOR, and MsgPack bodies are decoded by their own library.

```go title="Example"
// GET /?color=red&color=blue&size=m
app.Get("/", func(c fiber.Ctx) error {
    all := make(map[string][]string)
    if err := c.Bind().Query(&all); err != nil {
        return err
    }
    log.Println(all["color"]) // [red blue]

    last := make(map[string]string)
    if err := c.Bind().Query(&last); err != nil {
        return err
    }
    log.Println(last["color"]) // blue

    return nil
})
```

- `map[string]string` keeps only the **last** value of a repeated key and never splits values on commas. `map[string][]string` keeps every value and, with [`EnableSplittingOnParsers`](fiber.md#enablesplittingonparsers), splits comma-separated ones.
- Bound keys are added to the map and replace entries of the same name. Other entries stay in place.
- A nil map passed by value fails with `binder.ErrMapNilDestination`. Pass a pointer, such as `&m`, and Fiber allocates the map. A nil pointer to a map fails as well.
- Only `map[string]string` and `map[string][]string` themselves are filled. A map with string or slice elements of any other type, such as `map[string][]int` or a named type like `type Headers map[string]string`, fails with `binder.ErrMapNotConvertible`. Maps with other element kinds, for example `map[string]int` or `map[string]any`, are left untouched and no error is returned. A map field of a struct follows [Map Fields](#map-fields) instead.
- `Query` and `Form` rewrite bracket notation to dots, so the key `filter[name]` is stored as `filter.name` and `ids[]` as `ids`.
- File fields of a multipart form are not added to a map.
- [`All`](#all) needs a pointer to a struct, and the [struct validator](#validation) is skipped for maps.

## BindError

When a bind method fails to parse (e.g. invalid JSON, bad type conversion), the behavior depends on the error-handling mode. In **manual handling** (the default), the binder returns a `*BindError` wrapping the underlying error; use `errors.As` to extract it and branch on the binding source or field. An error that is, or wraps, a `*fiber.Error`, such as one returned by a custom binder's `Parse` or by a custom `JSONDecoder`, is returned as that `*fiber.Error` instead. In **automatic handling** (enabled via `WithAutoHandling`), parse failures are instead converted to a `*fiber.Error` with HTTP status 400; `*BindError` is never surfaced to the caller in that mode. If you are using `WithAutoHandling`, check for `*fiber.Error` or an HTTP 400 response rather than using `errors.As` for `*BindError`. The default error handler answers a `*BindError` with `500 Internal Server Error`, so return a client error yourself, as in the example below, when the request is at fault.

```go
type BindError struct {
    Err    error  // underlying error; use errors.As to inspect
    Source string // "uri", "query", "body", "header", "cookie", or "respHeader"; the binder's name for Custom
    Field  string // struct field or tag key that failed (best-effort, may be empty)
}
```

Source constants: `BindSourceURI`, `BindSourceQuery`, `BindSourceHeader`, `BindSourceCookie`, `BindSourceBody`, `BindSourceRespHeader`.

### Branching on source

Use `errors.As` to extract `*BindError` and branch on `Source` for RFC-correct status codes (e.g. 404 for URI failures vs 400 for body/query):

```go title="Example"
// With manual handling mode (default behavior)
// Will not work with WithAutoHandling()
var req struct {
    ID   int    `uri:"id"`
    Name string `json:"name"`
}
if err := c.Bind().All(&req); err != nil {
    var be *fiber.BindError
    if errors.As(err, &be) && be.Source == fiber.BindSourceURI {
        return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "not found"})
    }
    return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid request"})
}
```

### Inspecting the underlying error

`BindError` unwraps to the error of the decoder, so `errors.As` and `errors.Is` see through it. Fiber re-exports the types you are most likely to look for:

- The Cookie, Form, Header, Query, RespHeader, and URI binders (and `Body` for form content) fail with a `fiber.MultiError`, a `map[string]error` keyed by the request key that failed. Its entries are a `fiber.ConversionError` when a value cannot be converted to the field type, a `fiber.EmptyFieldError` when a [`required`](#required-fields) key is missing or empty, and a `fiber.UnknownKeyError` for a key that names no field (only reported when `IgnoreUnknownKeys` is `false`, see [SetParserDecoder](#setparserdecoder)). Not every failure is a `MultiError`: a key with unmatched square brackets, such as `?a[=1`, is refused earlier with a plain `binder.ErrUnmatchedBrackets`, a key of more than 64 segments with `binder.ErrKeyTooDeep`, and keys whose nested indexes add up past the [limit](#nested-and-array-form-fields) with `binder.ErrTooManyElements`, so keep a fallback for other errors.
- With the default `JSONDecoder`, a JSON body fails with the errors of `encoding/json`: `*fiber.UnmarshalTypeError` for a value of the wrong JSON type, `*fiber.SyntaxError` for malformed JSON, and `*fiber.InvalidUnmarshalError` for a destination that is not a non-nil pointer.

`Field` is taken from a `ConversionError`, `UnknownKeyError`, `EmptyFieldError`, `MultiError` (one of its keys, so any of them when several fields failed; the message gives the error of that key and counts the others), or `UnmarshalTypeError`. For any other error it stays empty.

The message of a `BindError`, and of the `*fiber.Error` that `WithAutoHandling` returns for a failed bind, ends after 4,096 bytes with `...`, because a decoder can quote a rejected body in full. `BindError.Err` keeps the whole text.

The request keys these errors name are copies, so you can keep the error after the handler returns. The error of a converter of your own is kept as it is: if its text holds the value it got, which aliases the request buffers, copy the value with `strings.Clone` first.

```go title="Example"
var req struct {
    Age int `query:"age,required"`
}
if err := c.Bind().Query(&req); err != nil {
    var fields fiber.MultiError
    if errors.As(err, &fields) {
        problems := make(map[string]string, len(fields))
        for key, fieldErr := range fields {
            var empty fiber.EmptyFieldError
            if errors.As(fieldErr, &empty) {
                problems[key] = "required"
            } else {
                problems[key] = "invalid"
            }
        }
        return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"errors": problems})
    }
    return err
}
```

### Validation vs binding errors

Validation errors (from `StructValidator`) are **not** wrapped in `BindError`. Use `errors.As(err, &be)` to distinguish: it succeeds only for parsing/binding failures, not for validation failures.

## Custom

To use custom binders, you have to use this method.

You can register them using the [RegisterCustomBinder](./app.md#registercustombinder) method of the Fiber instance.

```go title="Signature"
func (b *Bind) Custom(name string, dest any) error
```

```go title="Example"
app := fiber.New()

// My custom binder
type customBinder struct{}

func (cb *customBinder) Name() string {
    return "custom"
}

func (cb *customBinder) MIMETypes() []string {
    return []string{"application/yaml"}
}

func (cb *customBinder) Parse(c fiber.Ctx, out any) error {
    // parse YAML body
    return yaml.Unmarshal(c.Body(), out)
}

// Register custom binder
app.RegisterCustomBinder(&customBinder{})

type User struct {
    Name string `yaml:"name"`
}

// curl -X POST http://localhost:3000/custom -H "Content-Type: application/yaml" -d "name: John"
app.Post("/custom", func(c fiber.Ctx) error {
    var user User
    // Use Custom binder by name
    if err := c.Bind().Custom("custom", &user); err != nil {
        return err
    }
    return c.JSON(user)
})
```

`Custom` returns `fiber.ErrCustomBinderNotFound` when no binder is registered under `name`. With manual handling, an error returned by `Parse` comes back as a `*BindError` whose `Source` is the binder's name (when the binder is reached through `Body`, the `Source` is `BindSourceBody`). An error that is, or wraps, a `*fiber.Error` is the exception: that `*fiber.Error` comes back as it is, without a `*BindError` around it, and the error that wrapped it is dropped. Return `fiber.NewError(...)` from `Parse` to choose the status of the response. With `WithAutoHandling`, every error from `Parse`, a `*fiber.Error` included, comes back as a `*fiber.Error` with status `400` and the message `Bad request: ...`. A form past `BodyLimit` that `Parse` hands to [`c.Bind().Form()`](#form) fails as it does there, in both modes. The [struct validator](#validation) runs on `dest` after a successful `Parse`.

### MIMETypes and Body

[`Body`](#body) consults the registered custom binders before its own content-type
switch, so `MIMETypes` decides how a binder can be reached:

| `MIMETypes()` returns              | `Bind().Custom(name, dest)` | `Bind().Body(dest)`               |
| ---------------------------------- | --------------------------- | --------------------------------- |
| a content type no built-in handles | yes                         | yes, for that content type        |
| a content type a built-in handles  | yes                         | yes, the built-in no longer runs  |
| `nil`                              | yes                         | no                                |

Returning `nil` makes a binder opt-in: it is reachable only by name, and the
built-in decoders keep handling `Body`.

`Body` compares each entry of `MIMETypes()` with the media type normalized as
described under [Body](#body): lower case, without parameters, and with a
structured syntax suffix resolved. List the entries in that form.
`Application/YAML` and `application/toml; charset=utf-8` never match, and neither
does `application/vnd.api+json`, which a request reaches as `application/json`.

### Overriding a built-in format

Claiming a content type that already has a decoder takes precedence over the
built-in one for every `Bind().Body()` call in the application, not only on the
route you had in mind. `Body` uses the first registered binder whose `MIMETypes()`
contains the request's content type, so a second binder claiming
`fiber.MIMEApplicationJSON` never runs.

To decode strictly on selected routes instead, return `nil` and call the binder
by name:

```go title="Example"
type strictJSON struct{}

func (strictJSON) Name() string        { return "strict" }
func (strictJSON) MIMETypes() []string { return nil }

func (strictJSON) Parse(c fiber.Ctx, out any) error {
    d := json.NewDecoder(bytes.NewReader(c.Body()))
    d.DisallowUnknownFields()
    return d.Decode(out)
}

app.RegisterCustomBinder(strictJSON{})

// curl -X POST http://localhost:3000/strict -H "Content-Type: application/json" -d '{"name":"John","admin":true}'
app.Post("/strict", func(c fiber.Ctx) error {
    var user User
    // Rejects the unknown "admin" field; c.Bind().JSON(&user) still accepts it
    if err := c.Bind().Custom("strict", &user); err != nil {
        return err
    }
    return c.JSON(user)
})
```

## Options

For more control over error handling, you can use the following methods.

:::note
`c.Bind()` returns the same `Bind` for the whole request, so a setting made with one of these methods stays in effect for every later bind of that request, in a handler or in middleware, until you change it back.
:::

### WithAutoHandling

If you want to handle binder errors automatically, you can use `WithAutoHandling`.
If binding fails, it will return a `*fiber.Error` with the message `Bad request: ...` and set HTTP status to `400 Bad Request`.
This function does not panic, so you must still return on error explicitly.

If the connection fails or times out while a [streamed](./fiber.md#streamrequestbody) body is read, the message is `Bad request: the body could not be read`. The error of the connection names its addresses, so only manual handling returns it.

```go title="Signature"
func (b *Bind) WithAutoHandling() *Bind
```

Auto handling covers failures to bind the request data. A validation error is converted to `400 Bad Request` only by [`All`](#all); the other bind methods return the validator's error as is, which the default error handler answers with 500. Errors that point at a mistake in your code, such as `ErrCustomBinderNotFound` or an invalid `binding_source` tag, are returned unchanged as well.

### WithoutAutoHandling

To handle binder errors manually, you can use the `WithoutAutoHandling` method.
It's the default behavior of the binder.

```go title="Signature"
func (b *Bind) WithoutAutoHandling() *Bind
```

### SkipValidation

To enable or disable validation, use `SkipValidation`.
By default, validation is enabled (`skip = false`).
The setting is not limited to one call: it applies to every later bind of the request until you call `SkipValidation` again.

```go title="Signature"
func (b *Bind) SkipValidation(skip bool) *Bind
```

### ValidationSkipped

`ValidationSkipped` reports the setting `SkipValidation` made, so code that changes it for its own binds, such as a middleware, can put back what it found.

```go title="Signature"
func (b *Bind) ValidationSkipped() bool
```

```go
skipped := c.Bind().ValidationSkipped()
c.Bind().SkipValidation(true)
defer c.Bind().SkipValidation(skipped)
```

### MergeNested

By default, [`All`](#all) keeps a nested struct that an earlier source set, even partly, as a whole. `MergeNested(true)` makes it merge nested structs field by field, like the fields of `out` itself: the first source that provides a non-zero value for a nested field wins, and a later source fills the nested fields that are still zero.
Like the other options, the setting applies to every later `All` of the request until you call `MergeNested` again. It changes nothing for the other bind methods.

```go title="Signature"
func (b *Bind) MergeNested(merge bool) *Bind
```

```go title="Example"
type Address struct {
    City string `json:"city" query:"city"`
    Zip  string `json:"zip" query:"zip"`
}

type User struct {
    Name    string  `json:"name"`
    Address Address `json:"address" query:"address"`
}

app.Post("/users", func(c fiber.Ctx) error {
    user := new(User)
    if err := c.Bind().MergeNested(true).All(user); err != nil {
        return err
    }
    return c.JSON(user)
})
```

```bash
curl -X POST "http://localhost:3000/users?address.zip=10001&address.city=Boston" \
  -H "Content-Type: application/json" -d '{"name":"Alice","address":{"city":"New York"}}'
# {"name":"Alice","address":{"city":"New York","zip":"10001"}}
# Without MergeNested: {"name":"Alice","address":{"city":"New York","zip":""}}
```

The merge follows struct fields and pointers to structs, at any depth, including an embedded struct that a bind tag names. A slice, a map and an array are still kept as a whole, elements that are structs included, and so are a type with only unexported fields, such as `time.Time`, and a type that implements `encoding.TextUnmarshaler`, which the sources decode from one value: a body `"start":"09:00:00"` is not filled up from a query `?start=10:30:15`.

:::caution
Every other nested struct with exported fields is merged, also one whose fields only make sense together. With a field of type `sql.NullString`, a body `{"note":{"String":"","Valid":true}}` and a query `?note.String=x` give `{String: "x", Valid: true}`, a value neither source sent. Leave `MergeNested` off for such a struct, or bind it on its own.

A pointer to a struct that is already set is filled in place, whether you set it on `out` before the call or an earlier source did. Don't point it at a value shared between requests, and don't let a custom binder, a converter or an `UnmarshalJSON` method do so, for example at an entry of a cache: a later source would write its values into that entry. A pointer back to a struct that is being merged, such as one to `out`, is not followed.
:::

### MergesNested

`MergesNested` reports the setting `MergeNested` made, so code that changes it for its own binds, such as a middleware, can put back what it found.

```go title="Signature"
func (b *Bind) MergesNested() bool
```

## Reading the body yourself

To decode a body yourself, as a middleware may, read it the way the body binders do.

### BodyBytes

`BodyBytes` returns the request body with its content codings undone and a streamed body held to `BodyLimit`. It fails as the body binders fail, whatever the response already holds: `ErrUnsupportedMediaType` for a `Content-Encoding` the body cannot be decoded from, `ErrNotImplemented` for one that is not implemented (both setting `Accept-Encoding` to the accepted codings), `ErrRequestEntityTooLarge` past `BodyLimit` or `DecompressedBodyLimit`, and a bind error for any other read failure. That includes a multipart form which the server has parsed already and which cannot be written back, because a line of a part starts with the form's delimiter. Unlike `c.Body()`, it never returns the text of an error in the body's place.

```go title="Signature"
func (b *Bind) BodyBytes() ([]byte, error)
```

### DecoderMediaType

`DecoderMediaType` returns the media type [`Body`](#body) picks its decoder by: lower-cased, without parameters, and with a structured syntax suffix read from its last `+`, so `application/vnd.api+json` and `application/did+ld+json` are `application/json`. It is the binder's decoder key, not the type as sent: for those requests [`c.MediaType()`](./ctx.md#mediatype) returns `application/vnd.api+json` and `application/did+ld+json`. Like other values read from the context, the returned string is only valid within the handler unless [`Immutable`](./fiber.md#immutable) is on.

```go title="Signature"
func (b *Bind) DecoderMediaType() string
```

```go
if c.Bind().DecoderMediaType() != fiber.MIMEApplicationJSON {
    return fiber.ErrUnsupportedMediaType
}
body, err := c.Bind().BodyBytes()
if err != nil {
    return err
}
```

## SetParserDecoder

Configures the decoder behind the Cookie, Form, Header, Query, RespHeader, and URI binders (and `Body` for form content) through schema options, and lets you add custom types for parsing. JSON, XML, CBOR, and MsgPack bodies are not affected. The function lives in the `github.com/gofiber/fiber/v3/binder` package.

```go title="Signature"
func SetParserDecoder(parserConfig binder.ParserConfig)
```

The call is global and replaces the whole configuration. Fields you leave out are not kept at Fiber's defaults, they fall back to their zero values. Fiber starts with `IgnoreUnknownKeys: true` and `ZeroEmpty: true`, so set both explicitly when you only want to add a converter.

`binder.ParserConfig` has the following fields:

```go
type ParserConfig struct {
    IgnoreUnknownKeys bool
    ParserType        []ParserType
    ZeroEmpty         bool
    SetAliasTag       string // ignored: every binder uses its own tag (query, form, header, ...)
}

type ParserType struct {
    CustomType any
    Converter  func(string) reflect.Value
    ConverterE func(string) (reflect.Value, error)
}
```

- `IgnoreUnknownKeys`: when `false`, a request key that names no field fails the bind with `schema: invalid path "<key>"`. Fiber's default is `true`.
- `ParserType` registers a converter for the type of `CustomType`. Fiber uses `ConverterE` when it is set and `Converter` otherwise. A converter can reject a value by returning an invalid `reflect.Value{}`. `ConverterE` can also reject a value by returning an error, which is stored in `fiber.ConversionError.Err`.
- `ZeroEmpty`: when `true`, an empty value sets the field to its zero value, which for a slice field is one zero element and for a pointer field a non-nil pointer to the zero value. When `false`, an empty value leaves a plain field unchanged and a slice field empty, while a pointer field still gets a non-nil pointer to the zero value. Fiber's default is `true`.

In the default error-handling mode, use `errors.As` to extract `fiber.MultiError` as shown in [Inspecting the underlying error](#inspecting-the-underlying-error). Call `errors.Is` or `errors.As` on the map entry for the failed request key to inspect the error from `ConverterE`.

```go title="Example"

type CustomTime time.Time

// String returns the time in string format
func (ct *CustomTime) String() string {
    t := time.Time(*ct).String()
    return t
}

// Converter for CustomTime type with format "2006-01-02"; its error ends up in the bind error
var timeConverter = func(value string) (reflect.Value, error) {
    v, err := time.Parse("2006-01-02", value)
    if err != nil {
        return reflect.Value{}, err
    }
    return reflect.ValueOf(CustomTime(v)), nil
}

customTime := binder.ParserType{
    CustomType: CustomTime{},
    ConverterE: timeConverter,
}

// Add custom type to the Decoder settings
binder.SetParserDecoder(binder.ParserConfig{
    IgnoreUnknownKeys: true,
    ParserType:        []binder.ParserType{customTime},
    ZeroEmpty:         true,
})

// Example using CustomTime with non-RFC3339 format
type Demo struct {
    Date  CustomTime `form:"date" query:"date"`
    Title string     `form:"title" query:"title"`
    Body  string     `form:"body" query:"body"`
}

app.Post("/body", func(c fiber.Ctx) error {
    var d Demo
    if err := c.Bind().Body(&d); err != nil {
        return err
    }
    fmt.Println("d.Date:", d.Date.String())
    return c.JSON(d)
})

app.Get("/query", func(c fiber.Ctx) error {
    var d Demo
    if err := c.Bind().Query(&d); err != nil {
        return err
    }
    fmt.Println("d.Date:", d.Date.String())
    return c.JSON(d)
})
```

Run tests with the following `curl` commands:

```bash
# Body Binding
curl -X POST -F title=title -F body=body -F date=2021-10-20 http://localhost:3000/body

# Query Binding
curl -X GET "http://localhost:3000/query?title=title&body=body&date=2021-10-20"
```

## Validation

Validation is also possible with the binding methods. You can specify your validation rules using the `validate` struct tag.

Specify your struct validator in the [config](./fiber.md#structvalidator).

The validator must implement the `StructValidator` interface, which requires a `Validate` method that takes an `any` type and returns an error.

```go title="Interface"
type StructValidator interface {
    Validate(out any) error
}
```

### Setup Your Validator in the Config

```go title="Example"
import "github.com/go-playground/validator/v10"

type structValidator struct {
    validate *validator.Validate
}

// Validate method implementation
func (v *structValidator) Validate(out any) error {
    return v.validate.Struct(out)
}

// Setup your validator in the Fiber config
app := fiber.New(fiber.Config{
    StructValidator: &structValidator{validate: validator.New()},
})
```

Fiber only runs `StructValidator` for struct destinations (or pointers to structs).
Binding into maps and other non-struct types skips the validator step.

Validation runs after a bind succeeds, on the value you passed in. If binding fails, the validator is not called. [`All`](#all) validates once, on the merged struct. The validator's error is returned as is: it is not wrapped in a [`BindError`](#validation-vs-binding-errors), and the default error handler answers it with `500 Internal Server Error` (only [`All`](#all) under [`WithAutoHandling`](#withautohandling) converts it to a `400 Bad Request`), so return a client error yourself when the request is at fault, as shown in the [Validation guide](../guide/validation.md). To bypass the validator, use [`SkipValidation`](#skipvalidation).

### Usage of Validation in Binding Methods

```go title="Example"
type Person struct {
    Name string `json:"name" validate:"required"`
    Age  int    `json:"age" validate:"gte=18,lte=60"`
}

app.Post("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().JSON(p); err != nil { // Receives validation errors
        return err
    }

    return c.JSON(p)
})
```

## Default Fields

You can set default values for fields in the struct with the `default:` option of the field's tag, as in `query:"name,default:john"`. A separate `default` struct tag is not read. Supported types:

- `bool`
- Float variants (`float32`, `float64`)
- Int variants (`int`, `int8`, `int16`, `int32`, `int64`)
- Uint variants (`uint`, `uint8`, `uint16`, `uint32`, `uint64`)
- `string`
- A slice of the above types. Use `|` to separate slice items.
- A pointer to one of the above types (**pointers to slices and slices of pointers are not supported**).

Defaults are applied by the decoder behind the `query`, `form`, `header`, `cookie`, `respHeader`, and `uri` tags. They have no effect on JSON, XML, CBOR, or MsgPack bodies. A default applies when the key is absent from the source. A key that is present but empty, such as `?name=`, does not get it: with Fiber's default `ZeroEmpty` a plain field gets its zero value, a slice field gets one zero element (`?ids=` gives `[0]` for an `[]int`) and a pointer field gets a non-nil pointer to the zero value. The `uri` tag is the exception: the binder supplies every parameter of the matched route, an optional one the request omitted as an empty string, so a default never applies to a route parameter. It applies only to a `uri` name that the route does not declare.

```go title="Example"
type Person struct {
    Name     string     `query:"name,default:john"`
    Email    string     `query:"email"`
    Products []string   `query:"products,default:shoe|hat"`
}

app.Get("/", func(c fiber.Ctx) error {
    p := new(Person)

    if err := c.Bind().Query(p); err != nil {
        return err
    }

    log.Printf("%q", p.Name)     // "john"
    log.Printf("%q", p.Email)    // "john@doe.com"
    log.Printf("%q", p.Products) // ["shoe" "hat"]

    // ...
})
```

Run tests with the following `curl` command:

```bash
curl "http://localhost:3000/?email=john@doe.com"
```

## Required Fields

Add the `required` option to a tag to make the bind fail when the key is missing or empty. It works with the `query`, `form`, `header`, `cookie`, `respHeader`, and `uri` tags. On a `uri` tag, a route parameter that the request omitted, such as an optional `:id?`, counts as empty. A field cannot have both `required` and `default`.

```go title="Example"
type Search struct {
    Term string `query:"term,required"`
}
```

A missing `term` fails with a [`*BindError`](#binderror) that wraps a `fiber.MultiError` holding a `fiber.EmptyFieldError` (message `term is empty`). With `WithAutoHandling`, the response is `400 Bad Request` with the message `Bad request: term is empty`.
