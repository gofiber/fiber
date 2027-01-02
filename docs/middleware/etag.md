---
id: etag
---

# ETag

ETag middleware for [Fiber](https://github.com/gofiber/fiber) that helps caches validate responses and saves bandwidth by avoiding full retransmits when content is unchanged.

## Signatures

```go
func New(config ...Config) fiber.Handler
func Generate(body []byte) []byte
func GenerateWeak(body []byte) []byte
```

`GenerateWeak` builds the validator the middleware sets, quotes included (`W/"13-1831710635"` for `Hello, World!`), from the body length and a CRC-32 checksum of the body, so a handler can compute one itself. `Generate` returns the same tag in the strong form (`"13-1831710635"`). Two bodies can share a length and a checksum, so it is no strong validator ([RFC 9110, Section 8.8.1](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.1)): do not send it as one. Both return `nil` for a body longer than `math.MaxUint32` bytes.

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/etag"
)
```

Once your Fiber app is initialized, use the middleware like this:

```go
// Initialize default config
app.Use(etag.New())

// GET / -> ETag: W/"13-1831710635"
app.Get("/", func(c fiber.Ctx) error {
    return c.SendString("Hello, World!")
})

// Or extend your config for customization
app.Use(etag.New(etag.Config{
    Next: func(c fiber.Ctx) bool { return c.Path() == "/video" },
}))
```

Every tag the middleware makes is weak. For a strong one, which `If-Match` and `If-Range` need, set an `ETag` of your own in the handler, such as a revision number: the middleware leaves it alone.

The middleware sets an `ETag` only on a `200` response with a non-empty body. It skips the response, without comparing `If-None-Match`, when the handler already set an `ETag` (in any letter case) and for Server-Sent Events (`text/event-stream`) responses and other streams that declare no length, whose body it would otherwise have to buffer to its end. A stream of known length, such as `SendFile` serves, is read into memory to hash it, and one that ends early, fails or runs past that length is sent on without an `ETag`. Each concurrent request for a large file therefore holds the whole file in memory until the client has read it, and over [HTTP/2](../api/fiber.md#http2) one connection can have [100 requests](../api/fiber.md#maxconcurrentstreams), so skip such routes with `Next`.

The `304` and the `206` that [`SendFile`](../api/ctx.md#sendfile) and the [static](./static.md) middleware answer a `GET` with, for an `If-Modified-Since` or a `Range`, carry the `ETag` as the `200` does ([RFC 9110, Section 15.4.5](https://www.rfc-editor.org/rfc/rfc9110#section-15.4.5) and [Section 15.3.7](https://www.rfc-editor.org/rfc/rfc9110#section-15.3.7)). The tag is made of the whole file. For a `304` the file is read into memory, as for a `200`. A `206` gets it only if the request carries `If-None-Match`: the file is then read in blocks and not kept. Without that field it goes out without the tag, though the RFC asks for one, since a client that fetches a large file in parts would have all of it read for each. An `If-None-Match` that names the tag is answered `304` ahead of the `Range` ([Section 13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)). A file over `math.MaxUint32` bytes is answered without the tag.

A matching `If-None-Match` yields `304 Not Modified` only for `GET` and `HEAD` requests, the methods RFC 9110 defines it for. Other methods pass through unchanged, with the `ETag` header still set, except on the response to a `PUT`: a validator there would have to be that of the representation the request saved ([RFC 9110, Section 9.3.4](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.4)), which only the handler knows, so the middleware sets none and leaves one the handler set. They are not answered with `412 Precondition Failed`: the middleware runs after the handler, over the response it produced, so the method has already been applied and the status whose purpose is to prevent that would misreport what happened.

A `GET` or `HEAD` that carries `If-Match` is answered `412 Precondition Failed` when it names entity tags, before `If-None-Match` is looked at ([RFC 9110, Section 13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)). The comparison is strong ([Section 13.1.1](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.1)): `*` holds for any response the middleware tags, and the tag it makes is weak, which no tag matches, so every request whose `If-Match` names entity tags is refused. The `412` carries the `ETag` and no content, and none of the freshness the response was given, by its handler, by the [cache](./cache.md) middleware on a hit or by middleware around this one: an `Expires` that lies in the future is removed, as is an `X-Accel-Expires` other than zero, and a `Cache-Control`, a `Cache-Control` for one class of caches such as `CDN-Cache-Control`, or a `Surrogate-Control` unless it holds `no-store`, `no-cache` or `private`, or gives shared caches no freshness (`s-maxage=0`, or `max-age=0` without `s-maxage`). No cache keys on `If-Match`, so under a `public, max-age` a shared cache would store the refusal and hand it to every client that asks for the response. What keeps a cache from storing or reusing the refusal stays, as nginx stores a response of any status under `proxy_cache_valid any` unless a field says not to. A response that no longer refuses the request when it goes out, such as one a handler turns into a fallback page, keeps all of them. Where the `If-Match` holds, a request without `If-None-Match` is answered `304` when the response's `Last-Modified` is no later than its `If-Modified-Since` ([Section 13.1.3](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.3)): the [cache](./cache.md) behind this middleware sends a stored response whole for a request with `If-Match`, unless it is one this middleware does not tag, and the file server the whole file for one whose `If-Match` names entity tags, so neither answers that field itself. A response the middleware does not tag is not judged, unless it is a file, see below, and neither is one that already carries an `ETag`, such as one the handler set. For a request whose `If-Match` names entity tags, [`SendFile`](../api/ctx.md#sendfile) and the [static](./static.md) middleware behind this one send the whole file, whatever `Range` the request names, since the tag is made of all of it. For a `HEAD` they read the file as for a `GET`, so that the `HEAD` is answered as the `GET` would be, without the content. The middleware judges the response that the handlers between them leave it, and it refuses with `412` a file it makes no tag of, as `SendFile` and `static` do without it: one without content, or one that a compression middleware between them turns into a stream. `If-Match: *` holds without a tag to compare, so the `Range` applies to it, and the `206` carries the tag of the whole file if the request has an `If-None-Match` as well.

A `412` may keep a `Cache-Control: public, max-age=0`, which lets a shared cache store it as long as it asks the app again before each use. The `412` has the `ETag` of the page, so the app then confirms it with a `304`, and the cache goes on serving the refusal. If a cache in front of the app stores a `412` and forwards `If-Match`, let it store only the statuses you need, such as `200`, or remove `If-Match` from requests for pages.

Register this middleware before the [compress](./compress.md) middleware, so that the tag is made of the encoded content the client receives:

```go
app.Use(etag.New())
app.Use(compress.New())
```

Registered after `compress`, the middleware makes its tag of the unencoded content, and `If-None-Match` is answered `304` all the same.

Entity tags in requests must be quoted per RFC 9110. For example:

```text
If-None-Match: "example-etag"
```

## Config

| Property | Type                    | Description                                                                                                        | Default |
|:---------|:------------------------|:-------------------------------------------------------------------------------------------------------------------|:--------|
| Weak     | `bool`                  | Deprecated: has no effect. Every tag the middleware makes is weak. | `false` |
| Next     | `func(fiber.Ctx) bool` | Next defines a function to skip this middleware when it returns true.                                                | `nil`   |

## Default Config

```go
var ConfigDefault = Config{
    Next: nil,
}
```
