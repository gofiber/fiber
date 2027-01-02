---
id: static
---

# Static

The Static middleware serves assets such as images, CSS, and JavaScript. It answers `GET` and `HEAD` requests and passes every other method to the next handler.

:::info
By default, it serves `index.html` when a directory is requested. Customize this behavior in the [Config](#config) options.
:::

Each download holds an open file until the client has read it. Over [HTTP/2](../api/fiber.md#http2), one connection can have [100 of them](../api/fiber.md#maxconcurrentstreams) and read nothing: bound them with the app's [`WriteTimeout`](../api/fiber.md#writetimeout).

## Signatures

```go
func New(root string, cfg ...Config) fiber.Handler
```

## Examples

Import the package:

```go
import(
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/static"
)
```

### Serving files from a directory

```go
app.Get("/*", static.New("./public"))
```

<details>
<summary>Test</summary>

```sh
curl http://localhost:3000/hello.html
curl http://localhost:3000/css/style.css
```

</details>

### Serving files from a directory with `Use`

```go
app.Use("/", static.New("./public"))
```

<details>
<summary>Test</summary>

```sh
curl http://localhost:3000/hello.html
curl http://localhost:3000/css/style.css
```

</details>

:::note
With [`SkipUnmatchedRoutes`](../api/fiber.md#skipunmatchedroutes) enabled, a request that matches no route is answered before any middleware runs, so files behind `app.Use` return `404` or `405` by default. Register the middleware as a route instead: `app.Get("/*", static.New("./public"))`, or `app.Get("/static*", ...)` for a prefix.
:::

### Serving a single file

```go
app.Use("/static", static.New("./public/hello.html"))
```

<details>
<summary>Test</summary>

```sh
curl http://localhost:3000/static # will show hello.html
curl http://localhost:3000/static/john/doe # will show hello.html
```

</details>

### Serving files using an fs.FS

Serve a directory through the `FS` option with `os.OpenRoot`, whose file system refuses a symbolic link that points outside the directory. `os.DirFS("files")` follows such a link, so a link inside `files` would serve, and with `Browse` list, whatever it points to.

```go
root, err := os.OpenRoot("files")
if err != nil {
    log.Fatal(err)
}

app.Get("/files*", static.New("", static.Config{
    FS:     root.FS(),
    Browse: true,
}))
```

<details>
<summary>Test</summary>

```sh
curl http://localhost:3000/files/css/style.css
curl http://localhost:3000/files/index.html
```

</details>

### Serving files using embed.FS

```go
//go:embed path/to/files
var myfiles embed.FS

app.Get("/files*", static.New("path/to/files", static.Config{
    FS:     myfiles,
    Browse: true,
}))
```

With `FS` set, the first argument names the directory inside the file system to serve, and `""` serves its root. An `embed.FS` keeps the path it embedded, so pass that path.

<details>
<summary>Test</summary>

```sh
curl http://localhost:3000/files/css/style.css
curl http://localhost:3000/files/index.html
```

</details>

### Serving pre-compressed files

```go
app := fiber.New(fiber.Config{
    CompressedFileSuffixes: map[string]string{
        "gzip": ".gz",
        "br":   ".br",
        "zstd": ".zst",
    },
})

app.Get("/assets*", static.New("./dist", static.Config{
    Compress: true,
}))
```

With `Compress`, a file that has a compressed copy next to it under the suffix of the requested encoding, such as `app.js.gz` for `app.js`, is served from that copy. Any other file is compressed when a client first asks for it, and the result is kept in memory: the server writes nothing next to your files. Every `200`, `206` and `304` for a file then carries `Vary: Accept-Encoding`, whether this client got the file compressed, as stored, or a part of it, which `ByteRange` cuts from the stored file ([RFC 9110 §15.3.7](https://www.rfc-editor.org/rfc/rfc9110#section-15.3.7)), so a cache keeps the answers apart. A strong `ETag` set in front of `static` names the file as stored, so it goes out weak (`W/`) with a compressed file, and with a `304` that stands for one ([RFC 9110 §8.8.3](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.3)): `If-None-Match` still matches it, while `If-Match` and `If-Range`, which need a strong tag, do not. The date of a file is the same compressed and as stored, so with `ByteRange` a request whose `If-Range` holds a date gets the whole file, whether or not it accepts a coding ([RFC 9110 §13.1.5](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.5)). To let clients resume a file that goes out as stored, set a strong `ETag` in front of `static`.

- The suffixes are set on the app with `CompressedFileSuffixes`, not on the middleware. Only the `gzip`, `br` and `zstd` keys are allowed; entries you leave out or set to `""` get Fiber's defaults (`.fiber.gz`, `.fiber.br`, `.fiber.zst`), under which no copy is looked for. Any other key, a suffix that is only whitespace or contains a path separator or `..`, or two suffixes that are equal case-insensitively make `fiber.New` panic.
- A copy whose original was modified a second or more after it counts as stale and is not used, so compress the files after the build writes them.
- The compressed copies in memory take at most 64 MiB for the whole process, `SendFile` and files from an `FS` included. Past that, the copy that was not asked for the longest makes room, and its file is compressed again for the next client that asks. A copy that is being sent cannot make room, however slowly the client reads it: while such copies take the 64 MiB, other files go out as they are stored. Clients that ask for a file while it is compressed wait for that copy. A file larger than 8 MiB, or one that compression hardly makes smaller, such as an image, goes out as it is stored; a copy next to it is sent whatever its size.
- Without `Compress`, the original is served and the copies are not used.

:::caution Delete the copies that earlier versions wrote
Earlier versions wrote the compressed copy of a file next to it. It stayed there when the file was deleted, under a name that a route guarding the file does not cover. In a directory you serve, a name that ends in `.fiber.gz`, `.fiber.br`, `.fiber.zst`, `.fasthttp.gz`, `.fasthttp.br` or `.fasthttp.zst` is now handled like a missing file, but another server for the same directory would still send it, so delete those files:

```sh
find ./dist/ -type f \( -name '*.fiber.gz' -o -name '*.fiber.br' -o -name '*.fiber.zst' \
  -o -name '*.fasthttp.gz' -o -name '*.fasthttp.br' -o -name '*.fasthttp.zst' \) -delete
```

Run it for every directory you serve files from, and for every directory that a symbolic link in one of them leads to: `find` does not follow those links, but the file server may have.

With suffixes of your own in `CompressedFileSuffixes`, the copies were written under those, where nothing tells them from the ones your build made. Delete them all and run the build again.
:::

<details>
<summary>Test</summary>

```sh
curl -H "Accept-Encoding: gzip" --compressed http://localhost:3000/assets/app.js
```

</details>

### SPA (Single Page Application)

```go
// Serve dist through os.OpenRoot, unlike os.DirFS("dist"), so a symbolic
// link cannot lead outside it, for the files and the fallback alike
dist, err := os.OpenRoot("dist")
if err != nil {
    log.Fatal(err)
}

app.Use("/web", static.New("", static.Config{FS: dist.FS()}))

app.Get("/web*", func(c fiber.Ctx) error {
    return c.SendFile("index.html", fiber.SendFile{FS: dist.FS()})
})
```

<details>
<summary>Test</summary>

```sh
curl http://localhost:3000/web/css/style.css
curl http://localhost:3000/web/index.html
curl http://localhost:3000/web
```

</details>

:::caution
To define static routes using `Get`, append the wildcard (`*`) operator at the end of the route. Under a `/static*` or `/static+` route the rest of the path must start at a segment boundary, so `/static-v2/app.js` or `/staticapp.js` are no longer served; only `/static` and paths below `/static/` are.

A route whose first parameter is a wildcard strips the text before it, as `/static*` does: under `/assets/*.js` the path `/assets/app.js` serves `app.js`. After a named parameter, a directory root takes the file name from the wildcard that ends the route: under `/:lang/*` the path `/en/app.js` serves `app.js`. A parameter there that matched an empty segment, as in `//app.js` under `/:lang?/*`, is answered with `404 Not Found`, as an empty first segment is on a root mount. A route with a named parameter and no trailing wildcard, such as `app.Use("/:tenant", ...)` or a sub-app mounted on it, does not tell where the file name starts, so a directory root serves nothing there; register it as `Get("/*", ...)` inside the sub-app instead. A root that is a single file is served on such a route.
:::

:::info
The file server resolves the path the router matched. A handler that changes the path before `static` on the same route, such as a rewrite registered in the same `Use`, does not move it off that route: a path that no longer starts with the route's prefix, or no longer matches the pattern before the wildcard of a route such as `/:lang/*`, is answered with `404 Not Found`. After `c.OverrideParam` has changed the wildcard of a route such as `/:lang/*`, a directory root serves the new value only if the path ends in it, and answers with `404 Not Found` otherwise. Fiber normalizes request paths before routing (see [Path normalization](../guide/routing.md#path-normalization)), so middleware mounted on `/static/private` also guards `/static/%70rivate/secret.txt` and `/static/x/../private/secret.txt`. With `Browse`, the title and links of a directory listing follow that path as well. On a route whose prefix holds a parameter, such as `/:lang/*`, each listing links below its own prefix, so `Browse` turns the file cache off for that route, files included, as a negative `CacheDuration` would. A routed prefix there that holds `%`, `\`, `?`, `#` or a control character is answered with `404 Not Found`, since fasthttp decodes the prefix when it writes the links and a browser drops a tab or line break from them.

A miss, with no `NotFoundHandler` set, goes on to the next handler, which finds the response as it was before `static`, a `Content-Type` set by then included. A `NotFoundHandler` finds it the same way. So do not call the handler of `static` yourself once `c.Next()` has returned an error: a miss would run the handlers behind the one that refused the request.

Escapes the router leaves encoded, such as `%20`, `%40` or `%25`, also remain encoded for file lookup. This keeps routing, including path-scoped authorization middleware, and static-file resolution on the same resource name. Consequently, `/static/hello%20world.txt` does not serve `hello world.txt`; enable [`UnescapePath`](../api/fiber.md#config) when encoded spellings should resolve to decoded file names.

A path that cannot name a file inside the root is answered with `404 Not Found`:

- an escape that represents a slash, a backslash or a control character, so `/static/private%2Fsecret.txt` never reaches `private/secret.txt` unless `UnescapePath` decodes it for the router as well;
- a malformed escape such as `%zz`;
- an escape of an unreserved character. The router decodes every one of those when it normalizes a path, so one still in the routed path can only have been forged by a stray `%`, and it is rejected rather than decoded a second time: `/static/%%370rivate/secret.txt` never opens `private/secret.txt`;
- an empty, `.` or `..` segment, so `/static//private/secret.txt` is not found;
- for a root on the operating system's file system, a first segment that starts with a drive letter such as `C:`.

With `UnescapePath` enabled the router has already decoded every escape, so a malformed escape is an ordinary part of the name: `/static/100%zz.txt` names `100%zz.txt`.

A root mount, such as `app.Use(static.New(dir))` or `app.Get("/*", static.New(dir))`, refuses a path whose first segment is empty too, whether it serves a directory or a single file. The router keeps the empty first segment of `//private/secret.txt` apart from `/private/secret.txt`, so a root mount answers it with `404 Not Found` instead of serving anything for a path that middleware mounted on `/private` never saw. That includes any spelling the router turns into such a path, such as `/.//private/secret.txt` or, with `UnescapePath` enabled, `/%2Fprivate/secret.txt`.

The router reads `/static/private` and `/static/private/` as one path, and so does the file server: either spelling serves the directory's index, or a file of that name. With [`StrictRouting`](../api/fiber.md#config) enabled the router keeps the two apart and the file server follows the router, while middleware registered with `Use` on `/static/private/` still runs for `/static/private`. A directory, the mount point `/static` included, is then served for the spelling that ends in a slash only, and the other one is redirected to it with `302 Found`. The `Location` is the path that was asked with the slash added, and always a path on the host that was asked: one that starts with `//`, as a request served [outside a route](#config) or under a route whose prefix starts with `//` can, is written behind `/.` (`/.//name/`), since a client would take `//name/` for another host ([RFC 3986 §4.2](https://www.rfc-editor.org/rfc/rfc3986#section-4.2)). A file is served for the spelling without the slash only, so `/static/secret.txt/` is answered with `404 Not Found`.

A root that is a single file looks nothing up by the path, so it serves its file for every other path the route matches, whatever its spelling, and no spelling of a path can select another file. An empty segment further in is an ordinary part of a name there, as in `/web/https://example.com`.
:::

:::tip
A client that puts a doubled slash in front of a path, such as a base URL that ends in `/` joined to a path that starts with `/`, gets `404 Not Found` from a root mount. To keep serving it, collapse the slash with the [Rewrite](./rewrite.md) middleware before any middleware that matches a path prefix runs. The middleware registered after it, one guarding `/private` included, then sees `/private/secret.txt`:

```go
app.Use(rewrite.New(rewrite.Config{
    RuleList: []rewrite.Rule{{From: "//*", To: "/$1"}},
}))
```

:::

:::caution
The file server opens the name the router matched, so it is only as strict as the filesystem underneath. Windows and FAT volumes drop the trailing dots and spaces of a path component when they open it, so `/static/private./secret.txt` would reach `private/secret.txt` without passing middleware mounted on `/static/private`; the file server answers such a segment with `404 Not Found` on every OS and for every root, since neither the volume nor what backs an `fs.FS` is known. The router folds the case of ASCII letters only, while a case-folding filesystem also opens `secret` for `ſecret` (U+017F), and 8.3 short names such as `PRIVAT~1` open a long name; a path that holds a character such a filesystem can open as ASCII or drop, or a `~` followed by a digit, is therefore answered with `404 Not Found`, a real file named like `report~1.txt` or `straße.txt` included. Short names of another form are not recognized, such as those a Samba share makes up, which can have a letter after the `~`: turn them off on the share (`mangled names = no`), or keep files that not everyone may read out of the root. Those characters are `ſ`, `ı`, `İ` and the Kelvin sign (U+212A), whose upper or lower case is an ASCII letter, `ß`, `ẞ` and the ligatures U+FB00 to U+FB06, whose case folding is ASCII (`ss`, `fi`, `st`), U+037E and U+1FEF, which normalize to `;` and a backtick, and the default ignorable characters, which the case folding of Linux (`ext4` and `f2fs` directories with `casefold`) leaves out of the name, as HFS+ does with some of them. Those include the soft hyphen, the zero-width space, the zero-width non-joiner and joiner (U+200C, U+200D) that Persian and Indic words and most emoji sequences hold, and the variation selectors U+FE00 to U+FE0F, so a file named with one of them is not served from a directory root, an `embed.FS` included; rename it, or serve it on a route of its own as a file root or with `SendFile`. A filesystem that also applies compatibility normalization, such as ZFS with `normalization=formKC`, opens fullwidth and other styled letters (`ｓecret`) as ASCII as well; those are not refused, since they are common in names such as Japanese ones, so keep guarded directories off such a root. A non-ASCII name in another case (`CAFÉ` for `café`) or another Unicode normalization (NFD for NFC) can still open the same file on a filesystem that folds case or normalizes names, so guard directories by ASCII names. Case is a different matter: on a case-insensitive filesystem (Windows, and macOS by default) `/static/PRIVATE/secret.txt` opens `private/secret.txt`, and with [`CaseSensitive`](../api/fiber.md#config) enabled the router keeps the two apart, so middleware mounted on `/static/private` does not run. Leave `CaseSensitive` off (the default) for a static root with guarded directories, or serve it from a case-sensitive filesystem.
:::

## Config

| Property   | Type                    | Description                                                                                                                | Default                |
|:-----------|:------------------------|:---------------------------------------------------------------------------------------------------------------------------|:-----------------------|
| Next       | `func(fiber.Ctx) bool` | Next defines a function to skip this middleware when it returns true.                                                                              | `nil`                  |
| FS       | `fs.FS` | FS is the file system to serve the static files from.<br /><br />You can use interfaces compatible with fs.FS like embed.FS, os.DirFS etc. With `FS` set, the `root` argument of `New` names a directory inside it, and `""` serves its root.                                                 | `nil`                  |
| Compress       | `bool` | When set to true, the server tries minimizing CPU usage by caching compressed files in memory. The middleware will compress the response using `gzip`, `brotli`, or `zstd` compression depending on the [Accept-Encoding](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Accept-Encoding) header. <br /><br />This works differently than the github.com/gofiber/fiber/v3/middleware/compress middleware.                                                                              | `false`                  |
| ByteRange       | `bool` | When set to true, enables byte range requests. A request for several ranges, or whose `If-Range` does not match, gets the whole file. With `Compress`, a date in `If-Range` never matches. | `false`                  |
| Browse       | `bool` | When set to true, enables directory browsing.                                                                             | `false`                  |
| Download       | `bool` | When set to true, enables direct download.                                                                             | `false`                  |
| AllowSymlinksOutsideRoot       | `bool` | When set to true, symbolic links that leave the root, and absolute ones, are followed. Has no effect with `FS`.                                                                             | `false`                  |
| IndexNames       | `[]string` | The names of the index files for serving a directory.                                                                             | `[]string{"index.html"}`                  |
| CacheDuration       | `time.Duration` | Expiration duration for inactive file handlers.<br /><br />Use a negative time.Duration to disable it.                                                                             | `10 * time.Second`                  |
| MaxAge       | `int` | The max-age, in seconds, of the Cache-Control HTTP-header that is set on the file response unless the response already has one.                                                                             | `0`                  |
| ModifyResponse       | `fiber.Handler` | ModifyResponse defines a function that allows you to alter the response.                                                                             | `nil`                  |
| NotFoundHandler       | `fiber.Handler` | NotFoundHandler defines a function to handle when the path is not found.                                                                             | `nil`                  |

When `Download` is enabled, the response of a served file includes a `Content-Disposition` header with the requested filename, while the `Content-Type` the file server detected is kept. Non-ASCII names use the `filename*` parameter as defined by [RFC 6266](https://www.rfc-editor.org/rfc/rfc6266) and [RFC 8187](https://www.rfc-editor.org/rfc/rfc8187). A directory listing that `Browse` generates is not a file and goes out without the header, so a browser shows it. A request for a missing file falls through to the next handler without the header.

`MaxAge` only applies to successful responses; an error such as `416 Range Not Satisfiable` carries no `Cache-Control`. It sends `max-age=<MaxAge>` without `public`, which would let a shared cache, the [cache](./cache.md) middleware included, store a file sent with a cookie, and it keeps a `Cache-Control` that middleware in front of `static` set, such as `private, no-store` on a guarded directory. A `304 Not Modified` carries the header fields that middleware set as the `200` does, its `Cache-Control`, `Vary` and cookies included ([RFC 9110 §15.4.5](https://www.rfc-editor.org/rfc/rfc9110#section-15.4.5)), so a cache that revalidates a guarded file keeps the guard's policy for it. The file server answers `304` to an `If-Modified-Since` that is not older than the file, and sends no `ETag` of its own. A request that carries `If-None-Match` is not judged by its date ([RFC 9110 §13.1.3](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.3)): an `ETag` that middleware in front of `static` set before it is judged instead, with an `If-Modified-Since` beside it or without, and a match, or `*`, is answered `304`, also when the request carries a `Range` that the file cannot satisfy; otherwise the file is sent, and whoever set the tag the client holds, such as the [etag](./etag.md) middleware in front of `static`, compares it and answers `304` when it still names the file. A request whose `If-Match` or `If-Unmodified-Since` does not hold is answered `412 Precondition Failed` in place of the file, ahead of every other condition and of `Range` ([RFC 9110 §13.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2)), so a download resumed with a `Range` is not continued with bytes of another file; the `412` has no content and carries the header fields that middleware in front of `static` set. A `412` and a `416` answer the `If-Match`, `If-Unmodified-Since` or `Range` of one request, which no cache keys on, so they go out without the freshness of the file, whether middleware in front of `static` or around it set it or `ModifyResponse` wrote it: an `Expires` that lies in the future is removed, as is an `X-Accel-Expires` other than zero, and a `Cache-Control`, a `Cache-Control` for one class of caches such as `CDN-Cache-Control`, or a `Surrogate-Control` unless it holds `no-store`, `no-cache` or `private`, or gives shared caches no freshness (`s-maxage=0`, or `max-age=0` without `s-maxage`). Under a `public, max-age` a shared cache would store the refusal and hand it to every client that asks for the file. What keeps a cache from storing or reusing the refusal stays, as nginx stores a response of any status under `proxy_cache_valid any` unless a field says not to. A response that no longer refuses the request when it goes out, such as one a handler turns into a fallback page, keeps all of them. `If-Unmodified-Since` fails for a date earlier than the file's modification time and is ignored beside an `If-Match`. `If-Match` holds for `*` when the file is there and, compared strongly, for an `ETag` already on the response; without one, the tags of the [etag](./etag.md) middleware in front of `static` are judged by that middleware, which makes weak tags and so refuses every request that names one with `412`: it is sent the whole file to make its tag of, read for a `HEAD` as for a `GET`. That middleware judges the response that the handlers between them leave it, and refuses one it makes no tag of with `412`, as `static` does without it, such as a file without content or one that a compression middleware turns into a stream. A file whose modification time lies in the future is sent with the time of the response as its `Last-Modified`, which is not to be later than `Date` ([RFC 9110 §8.8.2.1](https://www.rfc-editor.org/rfc/rfc9110#section-8.8.2.1)); until the clock passes the file's own time, a request with `If-Modified-Since` is answered with the file, and one with `If-Unmodified-Since` is refused for every date before that time, the `Last-Modified` it was sent included. An `If-Modified-Since` later than the current time, which a client can hold from a response sent before, is taken for no condition, so the file is sent. Write `public` in `ModifyResponse` for files every client may share; `ModifyResponse` runs for a `412` and a `416` as well, which go out without it. A handler registered on several routes serves each under that route's own prefix. Outside a route, as under `adaptor.FiberHandler` or in an `ErrorHandler` for a request that no route matched, the whole path stands for the prefix, so a file root serves its file and a directory root its index, from one file server per app. No handler follows there, so a miss, or a request `static` does not serve, returns `fiber.ErrNotFound` instead of calling `Next`. Once a handler has run, global middleware registered with `app.Use` included, the `ErrorHandler` sees that handler's route: `static` serves the path below that route's prefix and calls `Next` on a miss, as on the route itself.

A directory without an index file is a miss like a missing file: the next handler runs with the response headers that earlier middleware set.

A root on disk must be named: `New` panics on an empty root, which would be the filesystem root, so an unset variable cannot expose every file the process can read; use `"."` for the working directory. With `FS`, an empty root is the root of that file system. A root on disk is confined: a relative symbolic link that stays inside it is followed, while one that leaves it, and an absolute link even when it points inside, is handled like a missing file. Set `AllowSymlinksOutsideRoot` when such links are intended, for example a shared asset directory or a build tool that writes absolute links. A file root, and a root given through `FS`, are not confined this way.

:::info
You can set `CacheDuration` config property to `-1` to disable caching. Do so for a directory that is deployed into while it is served: if a file is replaced while a client downloads it, others can get the new content cut to the length of the old one until the old file has left the cache. Replace a file by renaming the new one, not by writing over the old.
:::

## Default Config

```go
var ConfigDefault = Config{
    IndexNames:    []string{"index.html"},
    CacheDuration: 10 * time.Second,
}
```
