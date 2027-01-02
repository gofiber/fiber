---
id: compress
---

# Compress

Compression middleware for [Fiber](https://github.com/gofiber/fiber) that automatically compresses responses with `gzip`, `deflate`, `brotli`, or `zstd` based on the client's [Accept-Encoding](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Accept-Encoding) header.

:::note
Bodies smaller than 200 bytes remain uncompressed because compression would likely increase their size and waste CPU cycles. [See the fasthttp source](https://github.com/valyala/fasthttp/blob/497922a21ef4b314f393887e9c6147b8c3e3eda4/http.go#L1713-L1715).
:::

## Behavior

- Skips compression for responses that already define `Content-Encoding`, for range requests, `206` responses, status codes without bodies, `text/event-stream` responses, or when either side sends `Cache-Control: no-transform`. fasthttp holds a streamed body's encoder, 9 MB for `br` and 18 MB for `zstd`, until the client has read the stream, and an event stream ends only once the client is noticed gone; exclude other long-lived streams with `Next`. A file of at most 1 MiB is encoded at once instead. Over [HTTP/2](../api/fiber.md#http2), one client can ask for many longer ones at the same time: bound them with the app's [`WriteTimeout`](../api/fiber.md#writetimeout). A request that repeats `Cache-Control` on several lines is read as one list (RFC 9110 §5.3), so the directive counts on any of them.
- The encoding is negotiated from the `Accept-Encoding` header with its weights, wildcard and list syntax honored (RFC 9110 §12.5.3): the coding the client weighs highest wins, and among equal weights the middleware prefers `br`, then `zstd`, `gzip` and `deflate`. An element with no `q` parameter, or an unparsable one, carries the default weight of `1`, and a weight above `1` counts as `1`. A request that repeats `Accept-Encoding` on several lines is read as one comma-separated list (RFC 9110 §5.3). A request without the header, or one that gives every supported coding a weight of `0`, is not compressed. The client's header is left untouched for later handlers.
- A stream that is encoded has no length, so a client cannot tell that a file was truncated while it was sent. Without a coding, it sees the response break off.
- A `HEAD` request is compressed as the `GET` would be, so that its `Content-Encoding`, `Content-Length`, `ETag` and `Vary` are those of the `GET` ([RFC 9110, Section 9.3.2](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.2)); the encoded content is not sent. A `HEAD` therefore costs the compression a `GET` does. That holds for a file as well ([`SendFile`](../api/ctx.md#sendfile), [static](./static.md)): the file server, which answers a `HEAD` with the length of the file and without opening it for reading, is asked for the stream it sends the `GET`, so the `HEAD` carries the `Content-Encoding` of that `GET` and, like it, no `Content-Length`. Nothing is read of the file for it, unless middleware registered after this one reads the file of a `GET`, as [etag](./etag.md) does to make its tag and [cache](./cache.md) to store the response: the `HEAD` then costs what the `GET` does and carries the same `ETag` and `Content-Length`. A `HEAD` whose `GET` would not be encoded, one without an acceptable coding, with a `Range` or with `Cache-Control: no-transform`, is answered by the file server as before. A `HEAD` answered with a `Content-Length` of 200 bytes or more but without the content, as an upstream behind the [proxy](./proxy.md) or a `net/http` handler does, goes out without that length and with its `ETag` weak when the `GET` would be encoded, and so does a `304` that names a length: it is not the length of the encoded content ([RFC 9110, Section 8.6](https://www.rfc-editor.org/rfc/rfc9110#section-8.6)).
- For a file whose content type the middleware compresses, a `Range` whose `If-Range` holds a date is ignored by [`SendFile`](../api/ctx.md#sendfile) and [static](./static.md), and the whole file is sent, uncompressed as for any request with a `Range`: it has the same `Last-Modified` compressed and as stored, so a client that holds a part of the compressed file would get the rest of the stored one ([RFC 9110, Section 13.1.5](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.5)). This holds for a client that accepts no coding as well; not where `Next` skips the request or `LevelDisabled` is set. Set a strong `ETag` to let clients resume such a file when it was not compressed, since a range asked for with an entity tag, or without `If-Range`, is served as before; a compressed response has a weak tag, which clients may not send in `If-Range`. Files of other types, such as video, resume by the date as before. A `net/http` handler (see [adaptor](./adaptor.md)) and an upstream of the [proxy](./proxy.md) middleware are given no such `Range`, whatever type of file they serve, and so send the whole file. A `206` that another handler makes itself is passed on.
- `Content-Digest` and `Repr-Digest` are dropped when compression runs, and from a `304` or `HEAD` that stands for a compressed response: they are digests of the unencoded bytes, and a client checks them against the encoded ones ([RFC 9530](https://www.rfc-editor.org/rfc/rfc9530)). Set them in middleware registered before this one for a digest of the encoded content.
- When compression runs, a strong `ETag` the response already carries becomes a weak one (`W/`), as nginx leaves it when it compresses: the tag names the unencoded bytes, so it is no strong validator of the encoded ones ([RFC 9110, Section 8.8.1](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.1)), and whoever made it, a handler or the [etag](./etag.md) middleware registered after this one, compares the next request's conditions with it, which a tag made anew of the encoded bytes would never match. A `304` for a request the middleware would encode the `200` of carries the tag weak as well, unless the `304` itself shows that the `200` is left alone, by a `Content-Encoding`, a `Cache-Control: no-transform` or the `text/event-stream` type. A `304` has no content to measure and its type is not checked against the ones fasthttp compresses, so its tag is weak also where the `200` keeps a strong one because its content is below the 200 bytes compression starts at or of a type fasthttp does not compress; the weak tag still matches `If-None-Match`, and never `If-Match`. A weak `ETag` is left as it is. On every response the middleware handles, compressed or not, `Accept-Encoding` is merged into `Vary` unless the header holds `*` or already names it, in any letter case. Several `Vary` lines count as one list (RFC 9110 §5.3).
- With the [etag](./etag.md) middleware, the order decides what the tag is made of. Registered before this one (`app.Use(etag.New())`, then `app.Use(compress.New())`), `etag` makes its tag of the encoded content the client receives: prefer this order. Registered after this one, it makes it of the unencoded content. The tag is weak either way: `If-None-Match` is answered `304`, and an `If-Match` that names it, which compares strongly and so never matches a weak tag ([RFC 9110, Section 13.1.1](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.1)), is answered `412`.
- fasthttp compresses on worker goroutines. Set [`InlineCompression`](../api/fiber.md#inlinecompression) in the app's `fiber.Config` to compress `gzip`, `deflate` and `br` responses that are not streamed on the goroutine serving the request instead, which is faster on a server with idle CPUs and costs stack memory per connection. It is a setting of the server, so it applies to every compress middleware of the app, though not to requests over HTTP/2; the config of a mounted sub-app does not set it.
- Request-body decompression is still handled by Fiber's request APIs (for example `c.Body()`), and those decoders enforce the app `BodyLimit` for compressed payloads.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/compress"
)
```

Once your Fiber app is initialized, use the middleware like this:

```go
// Initialize default config
app.Use(compress.New())

// Or extend your config for customization
app.Use(compress.New(compress.Config{
    Level: compress.LevelBestSpeed, // 1
}))

// Skip middleware for specific routes
app.Use(compress.New(compress.Config{
    Next:  func(c fiber.Ctx) bool {
      return c.Path() == "/dont_compress"
    },
    Level: compress.LevelBestSpeed, // 1
}))
```

## Config

| Property | Type                   | Description                                                 | Default            |
|:-------- |:-----------------------|:------------------------------------------------------------|:-------------------|
| Next     | `func(fiber.Ctx) bool` | Skips this middleware when the function returns `true`.     | `nil`              |
| Level    | `Level`                | Compression level to use.                                   | `LevelDefault (0)` |

Possible values for the "Level" field are:

- `LevelDisabled (-1)`: Compression is disabled.
- `LevelDefault (0)`: Default compression level.
- `LevelBestSpeed (1)`: Best compression speed.
- `LevelBestCompression (2)`: Best compression.

## Default Config

```go
var ConfigDefault = Config{
    Next:  nil,
    Level: LevelDefault,
}
```

## Constants

```go
// Compression levels
const (
    LevelDisabled        Level = -1
    LevelDefault         Level = 0
    LevelBestSpeed       Level = 1
    LevelBestCompression Level = 2
)
```
