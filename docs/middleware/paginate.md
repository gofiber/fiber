---
id: paginate
---

# Paginate

Pagination middleware for [Fiber](https://github.com/gofiber/fiber) that extracts pagination parameters from query strings and stores them in the request context. It supports page-based, offset-based, and cursor-based pagination with multi-field sorting.

## Signatures

```go
func New(config ...Config) fiber.Handler
func FromContext(ctx any) (*PageInfo, bool)
func NewPageInfo(page, limit, offset int, sort []SortField) *PageInfo
func SortOrderFromString(s string) SortOrder
```

`FromContext` accepts `fiber.CustomCtx`, `fiber.Ctx`, `*fasthttp.RequestCtx`, or `context.Context`. It returns `nil, false` when the middleware did not run for the request, for example because `Next` skipped it.

`NewPageInfo` builds a `PageInfo` from the given values without running the middleware, which helps when you create fixtures for tests or paginate outside a request. It keeps its arguments as given and does not clamp them, so `NewPageInfo(-1, 10000, -5, nil)` holds all three invalid values. `SortOrderFromString` converts `"asc"` or `"desc"` (case-insensitive) into a `SortOrder`; any other value gives `ASC`.

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/paginate"
)
```

Once your Fiber app is initialized, choose one of the following approaches:

### Basic Usage

```go
app.Use(paginate.New())

app.Get("/users", func(c fiber.Ctx) error {
    pageInfo, ok := paginate.FromContext(c)
    if !ok {
        return fiber.ErrBadRequest
    }

    // Use pageInfo.Page, pageInfo.Limit, pageInfo.Start()
    // GET /users?page=2&limit=20 → Page: 2, Limit: 20, Start(): 20
    return c.JSON(pageInfo)
})
```

### Sorting

```go
app.Use(paginate.New(paginate.Config{
    SortKey:      "sort",
    DefaultSort:  "id",
    AllowedSorts: []string{"id", "name", "created_at"},
}))

// GET /users?sort=name,-created_at
// → Sort: [{Field: "name", Order: "asc"}, {Field: "created_at", Order: "desc"}]
```

### Cursor Pagination

```go
app.Use(paginate.New())

app.Get("/feed", func(c fiber.Ctx) error {
    pageInfo, ok := paginate.FromContext(c)
    if !ok {
        return fiber.ErrBadRequest
    }

    if pageInfo.Cursor != "" {
        // Decode the cursor to get keyset values
        values := pageInfo.CursorValues()
        // Use values["id"], values["created_at"], etc. for WHERE clause. Check
        // each value's type, pass it as a bound query parameter, and take the
        // user or tenant scope from the request's authentication, never from
        // the cursor: a client can forge an unsigned cursor, and a signed one
        // (CursorSecret) is valid for any user and on any route
    }

    // results is a slice of items from your database query
    // After fetching results, set the next cursor for the client
    if len(results) > 0 {
        lastItem := results[len(results)-1]
        if err := pageInfo.SetNextCursor(map[string]any{
            "id":         lastItem.ID,
            "created_at": lastItem.CreatedAt,
        }); err != nil {
            return err
        }
    }

    return c.JSON(fiber.Map{
        "data":        results,
        "has_more":    pageInfo.HasMore,
        "next_cursor": pageInfo.NextCursor,
    })
})

// First request:  GET /feed?limit=20
// Next request:   GET /feed?cursor=<token>&limit=20
```

A request with a non-empty cursor is handled as cursor pagination: the page and offset parameters are ignored, so `Page` and `Offset` are `0` and `Start()` returns `0`. An empty cursor falls back to page-based pagination.

### Signed Cursors

A cursor token is the base64url of its values' JSON, so a client can read it and write any cursor it likes. With `CursorSecret`, `SetNextCursor` and `SetPreviousCursor` sign the token with HMAC-SHA256, and the middleware answers `400 Bad Request` with `invalid cursor` to one whose signature does not match: a forged cursor, an edited one, an unsigned one, or one signed with another secret. A previous page's cursor is signed for its direction, so it is also refused when sent as a next page's, and the other way around:

```go
app.Use(paginate.New(paginate.Config{
    CursorSecret: cursorSecret, // at least 32 bytes from crypto/rand, kept out of the code
}))
```

A signature shows that the middleware made the cursor, not for whom or where: a signed cursor is valid for any user, with any sort or limit, and on any route whose middleware shares the secret. Keep checking each value, and take the user or tenant scope from the request's authentication, never from a cursor.

A signed token is the unsigned one, a `.`, and the base64url of the signature, 44 characters longer, and the 2048-character limit counts all of it. The values are still readable, so leave out what a client must not see. Changing the secret ends the cursors clients hold: their next request with one is answered `400`. `New` panics for a secret shorter than 32 bytes, the size of a SHA-256 output.

### Backward Cursors

`PreviousCursorKey` names a second cursor parameter that pages backward, as Stripe's `ending_before` does. A request with it sets `Backward`: the page holds the items just before the cursor's position, so the handler queries in the reverse order and reverses the rows it gets. `SetPreviousCursor` makes the cursor of the previous page:

```go
app.Use(paginate.New(paginate.Config{
    PreviousCursorKey: "before",
    LinkHeader:        true,
}))

app.Get("/feed", func(c fiber.Ctx) error {
    pageInfo, ok := paginate.FromContext(c)
    if !ok {
        return fiber.ErrBadRequest
    }

    // Backward: WHERE id < cursor ORDER BY id DESC, then reverse the rows.
    // Otherwise: WHERE id > cursor ORDER BY id ASC.
    items, hasNext, hasPrevious := query(pageInfo.CursorValues(), pageInfo.Backward, pageInfo.Limit)

    if hasPrevious {
        if err := pageInfo.SetPreviousCursor(map[string]any{"id": items[0].ID}); err != nil {
            return err
        }
    }
    if hasNext {
        if err := pageInfo.SetNextCursor(map[string]any{"id": items[len(items)-1].ID}); err != nil {
            return err
        }
    }
    return c.JSON(fiber.Map{"data": items, "page": pageInfo})
})

// GET /feed?cursor=<token>  pages forward
// GET /feed?before=<token>  pages backward
```

A request that carries both a forward and a backward cursor is answered `400 Bad Request` with `conflicting cursors`. `PreviousCursorKey` is empty by default, so the middleware reads no `before` parameter an application may use for something else, and it must differ from the other query keys (`CursorKey`, `CursorParam`, `PageKey`, `LimitKey`, `OffsetKey` and `SortKey`), or `New` panics. Without it, `PreviousCursorURL` returns an empty string and the `Link` header has no `prev` link in cursor mode, since the middleware would not read the cursor of such a link.

### Link Header

A handler that knows the number of items sets it with `SetTotal`, and the middleware adds a `Link` header ([RFC 8288](https://www.rfc-editor.org/rfc/rfc8288)) with the first, previous, next and last pages to a successful response:

```go
app.Use(paginate.New(paginate.Config{
    LinkHeader: true,
}))

app.Get("/users", func(c fiber.Ctx) error {
    pageInfo, ok := paginate.FromContext(c)
    if !ok {
        return fiber.ErrBadRequest
    }

    total, users := countAndList(pageInfo.Start(), pageInfo.Limit)
    pageInfo.SetTotal(total)

    return c.JSON(fiber.Map{
        "data":  users,
        "total": total,
        "links": pageInfo.RequestLinks(c),
    })
})

// GET /users?page=3&limit=10 with 95 users:
// Link: </users?limit=10&page=1>; rel="first",</users?limit=10&page=2>; rel="prev",
//       </users?limit=10&page=4>; rel="next",</users?limit=10&page=10>; rel="last"
```

Without `LinkHeader`, a handler calls `pageInfo.SetLinkHeader(c)` itself, which also works for a response it sends with `c.End()`. The middleware writes the header only after the handler returned without an error and with a 2xx status, and writes the links of a page once, so a handler that calls `SetLinkHeader` as well does not repeat them. Links already in the header, such as the ones the deprecation middleware writes, are kept.

Register the [cache](./cache.md) middleware before this one and set its `StoreResponseHeaders`. Otherwise a page from the cache has no `next` link, which a client takes for the last page.

A page links to:

- `first` and `prev` unless it is the first page.
- `next` when the total says a later page exists or, without a total, when the handler set `HasMore`. A page with neither has no `next` link, so a client or crawler that follows `next` links stops.
- `last` when the total is known and the page is not the last one. With a positive offset, `last` is the offset that following `next` links from the page ends on: `/items?offset=25&limit=10` with 95 items links to offset `85`.
- With a cursor, `first` is the URL without one, with `page=1` when `DefaultPage` is above 1, and every page but the first has it, also one at a page or offset the request named before the handler set a cursor. `next` needs `SetNextCursor`, `prev` needs `SetPreviousCursor` and a `PreviousCursorKey`, and there is no `last`.

The link targets are built from the path and query of the request's target, as the client sent it, and name no scheme or host: they are references relative to the request's URL, which RFC 8288 Section 3.1 has recipients resolve against it, so they lead to the same origin whatever the request line held. An absolute-form target such as `http://evil.example/items` gives `/items`, and a path that starts with two slashes, which a client would read as a host, is written with a leading `/.`: `//evil.example/items` gives `/.//evil.example/items`, which resolves to that path on this origin. A character a URI path may not hold, such as `|` or `[`, is percent-encoded: `/items/a|b` gives `/items/a%7Cb`. By default Fiber routes on the path as sent, so on the linked page a route parameter reads `a%7Cb` instead of `a|b`; set `UnescapePath` in the app's config to read `a|b` on both. `RequestLinks(c)` returns the same links for a response body.

For clients that follow a link as given, such as Python's `requests`, `LinkPrefix` puts an absolute URL before each target. Return a URL from your configuration, not one built from the request's `Host` header. Behind a proxy or an `http.StripPrefix` that takes a path prefix off, include it, or return the prefix alone, such as `/api`:

```go
app.Use(paginate.New(paginate.Config{
    LinkHeader: true,
    LinkPrefix: func(c fiber.Ctx) string {
        return "https://example.com/api" // /users?page=2 links to https://example.com/api/users?limit=10&page=3
    },
}))
```

### Custom Configuration

```go
app.Use(paginate.New(paginate.Config{
    PageKey:      "p",
    LimitKey:     "size",
    DefaultPage:  1,
    DefaultLimit: 25,
    SortKey:      "order_by",
    DefaultSort:  "created_at",
    AllowedSorts: []string{"created_at", "name", "email"},
    CursorKey:    "after",
    CursorParam:  "starting_after",
}))
```

## Config

| Property     | Type                     | Description                                                        | Default    |
|:-------------|:-------------------------|:-------------------------------------------------------------------|:-----------|
| Next         | `func(fiber.Ctx) bool`   | Next defines a function to skip this middleware when returned true. | `nil`      |
| PageKey      | `string`                 | Query string key for page number.                                  | `"page"`   |
| DefaultPage  | `int`                    | Default page number.                                               | `1`        |
| LimitKey     | `string`                 | Query string key for limit.                                        | `"limit"`  |
| DefaultLimit | `int`                    | Default items per page. It is capped at `MaxLimit`, and a limit below 1 in the request also falls back to it. | `10`       |
| SortKey      | `string`                 | Query string key for sort. While it is empty, the query string cannot change the sort order. | `""`       |
| DefaultSort  | `string`                 | Default sort field, applied in ascending order when the request names no allowed sort field. | `"id"`     |
| AllowedSorts | `[]string`               | Whitelist of allowed sort fields. If nil or empty, request sort fields are ignored and the default sort is used.  | `nil`      |
| OffsetKey    | `string`                 | Query string key for offset.                                       | `"offset"` |
| CursorKey    | `string`                 | Query string key for cursor-based pagination.                      | `"cursor"` |
| CursorParam  | `string`                 | Optional alias for the cursor query key.                           | `""`       |
| CursorSecret | `[]byte`                 | Signs cursor tokens with HMAC-SHA256; a cursor whose signature does not match is answered `400`. At least 32 bytes, or `New` panics. See [Signed Cursors](#signed-cursors). | `nil`      |
| PreviousCursorKey | `string`            | Query string key for a cursor that pages backward. Empty disables backward cursors. See [Backward Cursors](#backward-cursors). | `""`       |
| MaxLimit     | `int`                    | Maximum items per page. A value below 1 selects the default.       | `100` (`paginate.DefaultMaxLimit`) |
| Strict       | `bool`                   | Answers `400 Bad Request` for a page, limit or offset that is not an integer or is out of range, and for a sort field outside `AllowedSorts`, instead of using the defaults. See [Strict Mode](#strict-mode). | `false`    |
| LinkHeader   | `bool`                   | Adds the page's links to the `Link` header of a response the handler returned without an error and with a 2xx status. | `false`    |
| LinkPrefix   | `func(fiber.Ctx) string` | Returns an absolute URL put before the request's path and query in each link target, such as `"https://api.example.com"`. `nil` leaves the targets relative to the request's URL. | `nil`      |

## Default Config

```go
var ConfigDefault = Config{
    Next:         nil,
    PageKey:      "page",
    DefaultPage:  1,
    LimitKey:     "limit",
    DefaultLimit: 10,
    MaxLimit:     100,
    DefaultSort:  "id",
    OffsetKey:    "offset",
    CursorKey:    "cursor",
}
```

## PageInfo

The `PageInfo` struct is stored in the request context. Its fields, with the JSON keys they serialize to, are listed below. The bounds in the descriptions hold for the value the middleware stores, not for one built with `NewPageInfo`:

| Field        | JSON key      | Description                                                                                      |
|:-------------|:--------------|:-------------------------------------------------------------------------------------------------|
| `Page`       | `page`        | Current page, never below 1. It is `0` on a cursor request.                                      |
| `Limit`      | `limit`       | Items per page, never above `MaxLimit`.                                                          |
| `Offset`     | `offset`      | Offset taken from `OffsetKey`, never negative. When above 0, `Start()` returns it.               |
| `Sort`       | `sort`        | Parsed sort fields as `[]SortField`. It holds the default sort, ascending, when the request names no allowed field. |
| `Cursor`     | `cursor`      | Cursor token of the request. Omitted from the JSON when empty.                                   |
| `NextCursor` | `next_cursor` | Token for the next page, set by `SetNextCursor`. Omitted from the JSON when empty.               |
| `PreviousCursor` | `previous_cursor` | Token for the previous page, set by `SetPreviousCursor`. Omitted from the JSON when empty. |
| `Backward`   | `backward`    | `true` when `Cursor` came through `PreviousCursorKey`: the page holds the items before the cursor's position. Omitted from the JSON when `false`. |
| `HasMore`    | `has_more`    | Set to `true` by `SetNextCursor`. Omitted from the JSON when `false`. In page or offset mode, a handler without a total sets it for a `next` link. |
| `Total`      | `total`       | Number of items in all pages as a `*int`, set by `SetTotal`. `nil` while unknown and then omitted from the JSON; a known `0` is written. |

Each `SortField` has a `Field` name and an `Order`, serialized as `field` and `order`. `Order` is a `SortOrder` string, either `paginate.ASC` (`"asc"`) or `paginate.DESC` (`"desc"`).

`PageInfo` provides these methods:

| Method                                          | Description                                                    |
|:------------------------------------------------|:---------------------------------------------------------------|
| `Start() int`                                   | Returns calculated start index (from page/limit or offset)     |
| `SortBy(field, order)`                          | Adds a sort field (chainable)                                  |
| `NextPageURL(baseURL)`                          | Generates next page URL with configured keys                      |
| `NextPageURLWithKeys(baseURL, pageKey, limitKey)` | Generates next page URL with custom query keys               |
| `PreviousPageURL(baseURL)`                      | Generates previous page URL with configured keys                  |
| `PreviousPageURLWithKeys(baseURL, pageKey, limitKey)` | Generates previous page URL with custom query keys       |
| `NextCursorURL(baseURL)`                        | Generates next cursor URL with configured keys (empty if no more) |
| `NextCursorURLWithKeys(baseURL, cursorKey, limitKey)` | Generates next cursor URL with custom query keys (empty if no more) |
| `CursorValues()`                                | Decodes cursor token into key-value map (`nil` for an empty or invalid token); numbers decode as `float64` with the default JSON decoder |
| `SetNextCursor(values)`                         | Encodes values into cursor token, sets `NextCursor` and `HasMore`; returns an error wrapping `paginate.ErrCursorEncode` |
| `SetPreviousCursor(values)`                     | Encodes values into the previous page's cursor token and sets `PreviousCursor`; returns an error wrapping `paginate.ErrCursorEncode` |
| `PreviousCursorURL(baseURL)`                    | Generates previous cursor URL with the configured `PreviousCursorKey` (empty without a previous cursor or the key) |
| `PreviousCursorURLWithKeys(baseURL, cursorKey, limitKey)` | Generates previous cursor URL with custom query keys (empty without a previous cursor) |
| `SetTotal(total)`                               | Sets `Total`; a negative total counts as `0`                   |
| `TotalPages() int`                              | Number of pages the total fills at `Limit`, at least `1`; `0` while the total is unknown |
| `Links(baseURL) Links`                          | Returns the `First`, `Prev`, `Next` and `Last` URLs (JSON `first`, `prev`, `next`, `last`, each omitted when empty), built from `baseURL` with the configured keys |
| `RequestLinks(c) Links`                         | Returns the links for the request `c`, built from the path and query of its target as `SetLinkHeader` builds them |
| `SetLinkHeader(c)`                              | Adds the links `RequestLinks` returns to the response's `Link` header, once per `PageInfo`; call it after `SetTotal` and the cursor setters |

With a positive `Offset`, next and previous links move the offset by `Limit` using the configured `OffsetKey`. For example, `/items?offset=25&limit=10` links to offsets `35` and `15`. A previous link that reaches zero starts at the beginning. In page mode, the first page has no previous link.

`NextPageURL` and `PreviousPageURL` use the configured `PageKey` and `LimitKey`, and `NextCursorURL` the configured `CursorKey` and `LimitKey`. A manually created `PageInfo` uses `page`, `limit`, `offset`, and `cursor` by default.

A cursor link drops the page and offset parameters, which a cursor request ignores, and the cursor under any other key the middleware reads, such as the `CursorParam` alias: an old cursor left there would bring the client back to the same page. For example, with `CursorKey: "after"` and `CursorParam: "starting_after"`, the next link of `/feed?starting_after=<token>&page=2` is `/feed?after=<next token>&limit=10`.

## Strict Mode

By default the middleware is lenient: a value it cannot use falls back to the default, so `?page=abc` reads page 1, `?limit=500` reads `MaxLimit`, and `?sort=email` reads the default sort when `email` is not allowed. With `Strict: true` it answers [`400 Bad Request`](https://www.rfc-editor.org/rfc/rfc9110#section-15.5.1) instead, through Fiber's error handler, so a client learns that it asked for something the API does not serve:

| Request | Response body |
|:--------|:--------------|
| a page that is not an integer, or below 1 | `invalid page` |
| a limit that is not an integer, below 1, or above `MaxLimit` | `invalid limit` |
| an offset that is not an integer, or negative | `invalid offset` |
| a sort element naming no field of `AllowedSorts`, or a bare `-` (any sort element when `AllowedSorts` is empty) | `invalid sort` |

An empty value, such as `?page=`, counts as absent, as an empty cursor does. A sort field named twice is still merged, and a request with a cursor ignores the page and offset in strict mode too.

## Safety

- Limit is capped at `MaxLimit` (default: 100, configurable) to prevent excessive memory usage
- Page values below 1 reset to 1
- Negative offsets reset to 0
- Sort fields are validated against `AllowedSorts`, and a field named more than once counts once, in the place and direction it was first given: `sort=name,-name,date` sorts by `name` ascending, then `date`
- Cursor tokens exceeding 2048 characters are rejected with `400 Bad Request`
- `SetNextCursor` returns an error if the encoded token would exceed 2048 characters, preventing the server from issuing cursors it would later reject
- Invalid cursor tokens return `400 Bad Request` via Fiber's error handler. Check each cursor value's type and take the user or tenant scope from the request's authentication, never from a cursor: a client can write any unsigned cursor, and a signed one is valid for every user and on every route that shares the secret
- If `DefaultSort` is not included in `AllowedSorts`, it falls back to the first allowed sort field
- The `Link` header has no `next` link unless the handler set the total or `HasMore`, and its targets are references to the requested path on the same origin unless `LinkPrefix` names another, so neither the request's `Host` header nor the authority of its request line reaches them
- URL helpers preserve filters and other query parameters unrelated to pagination. They read the base URL's query the way Fiber reads the request's, so a value holding `;` or a `%` that starts no escape is kept, encoded as `%3B` or `%25`; the parameters come out sorted by key
