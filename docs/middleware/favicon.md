---
id: favicon
---

# Favicon

Favicon middleware for [Fiber](https://github.com/gofiber/fiber) that drops repeated `/favicon.ico` requests or serves a cached icon from memory. Mount it before your logger to suppress noisy requests and avoid disk reads.

It handles only `GET`, `HEAD`, and `OPTIONS` to the configured URL; other methods return `405 Method Not Allowed`. A configured icon is served with the configured `Cache-Control`, unless an earlier middleware has set one; without `File` or `Data`, requests for the URL are answered with `204 No Content`. A request the server refused while reading it, such as one over `BodyLimit`, passes through untouched, so its error response does not carry the icon's `Cache-Control`.

The icon's `Content-Type` is the first of these that applies, worked out once when `New` runs:

1. `ContentType`, when set. `New` panics when it is not a media type.
2. The extension of `File`, when the icon is read from `File` and the extension names an image type.
3. The icon's bytes, when they are a raster image: ICO, PNG, GIF, JPEG, WebP or BMP. Content sniffing never reports SVG.
4. The extension of `URL`, when it names an image type.
5. `image/x-icon`.

So `File: "./favicon.svg"` is served as `image/svg+xml`, which browsers need to render an SVG icon, while an SVG passed as `Data` needs a `URL` that ends in `.svg`, or `ContentType`. A `.svgz` extension names no type, since the compressed file would need a `Content-Encoding`.

:::note
Each instance serves one icon at one URL: the default `/favicon.ico` or a [custom URL](#config). Mount one instance per icon, as in the SVG example below, or use the Static middleware for many icons.
:::

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/favicon"
)
```

Once your Fiber app is initialized, use the middleware like this:

```go
// Initialize default config
app.Use(favicon.New())

// Or extend your config for customization
app.Use(favicon.New(favicon.Config{
    File: "./favicon.ico",
    URL: "/favicon.ico",
}))

// An SVG icon with an ICO fallback, one instance for each:
// <link rel="icon" href="/favicon.svg" type="image/svg+xml">
app.Use(favicon.New(favicon.Config{
    File: "./public/favicon.svg",
    URL:  "/favicon.svg", // served as image/svg+xml, from the file's extension
}))
app.Use(favicon.New(favicon.Config{
    File: "./public/favicon.ico", // served at /favicon.ico as image/x-icon
}))

// An icon passed as Data, at a URL with no image extension, takes its type from ContentType
app.Use(favicon.New(favicon.Config{
    Data:        svgIcon,
    URL:         "/icon",
    ContentType: "image/svg+xml",
}))
```

## Config

| Property     | Type                    | Description                                                                      | Default                    |
|:-------------|:------------------------|:---------------------------------------------------------------------------------|:---------------------------|
| Next         | `func(fiber.Ctx) bool` | Next defines a function to skip this middleware when it returns true.              | `nil`                      |
| Data         | `[]byte`                | Raw data of the favicon file. This can be used instead of `File`.                | `nil`                      |
| File         | `string`                | File holds the path to an actual favicon that will be cached. `New` panics if the file cannot be read. | ""                         |
| URL          | `string`                | URL for favicon handler.                                                         | "/favicon.ico"             |
| FileSystem   | `fs.FS`                 | FileSystem is an optional alternate filesystem from which to load the favicon file (e.g. using `os.DirFS` or an `embed.FS`). | `nil`                      |
| CacheControl | `string`                | CacheControl defines how the Cache-Control header in the response should be set. | "public, max-age=31536000" |
| ContentType  | `string`                | ContentType sets the Content-Type the icon is served with, parameters included. `New` panics when it is not a media type. Left empty, the type comes from `File`'s extension, the icon's bytes or `URL`'s extension, as listed at the top of this page. | ""                         |
| MaxBytes     | `int64`                 | MaxBytes limits the maximum size of the cached favicon asset. `New` panics if the icon, from `File` or `Data`, is larger. | `1048576`                  |

## Default Config

```go
var ConfigDefault = Config{
    Next:         nil,
    File:         "",
    URL:          fPath,
    CacheControl: "public, max-age=31536000",
    ContentType:  "",
    MaxBytes:     1024 * 1024,
}
```
