---
id: idempotency
---

# Idempotency

The Idempotency middleware helps build fault-tolerant APIs. Duplicate requests, such as retries after network issues, won't trigger the same action twice on the server.

It follows the [Idempotency-Key HTTP header field draft](https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-idempotency-key-header-09) (draft-ietf-httpapi-idempotency-key-header-09); [Differences from the Draft](#differences-from-the-draft) lists where it departs from it. Refer to [RFC 9110 §9.2.1](https://www.rfc-editor.org/rfc/rfc9110#section-9.2.1) and [§9.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-9.2.2) for definitions of safe and idempotent HTTP methods.

## HTTP Method Categories

* Safe methods (do not modify server state): `GET`, `HEAD`, `OPTIONS`, `TRACE`, `QUERY`
* Idempotent methods (identical requests have the same effect as a single one): all safe methods plus `PUT` and `DELETE`

> According to the RFC, safe methods never change server state, while idempotent methods may change state but remain safe to repeat.

## Signatures

```go
func New(config ...Config) fiber.Handler
func IsFromCache(c fiber.Ctx) bool
func WasPutToCache(c fiber.Ctx) bool
func NewConflictLock() *ConflictLock
func NewMemoryLock() *MemoryLock

type Locker interface {
    Lock(key string) error
    Unlock(key string) error
}
```

`IsFromCache` reports whether the middleware replayed a stored response for the current request, and `WasPutToCache` whether it stored the response of the current request. Both are set as the middleware returns, so read them from a middleware registered before it, after `c.Next()`.

`NewConflictLock` returns the in-memory `Locker` the middleware uses by default: a request whose key another request holds is refused with `ErrRequestInProgress`, which answers `409 Conflict` at once, as the draft asks. `NewMemoryLock` returns one that makes it wait for the first request instead and then answers it with the stored response; it lets at most 100 requests wait for one key and refuses the next with `ErrTooManyWaiters`, which answers `409 Conflict` too. With [`StreamRequestBody`](../api/fiber.md#streamrequestbody) and no `Fingerprint`, the uploads of the requests that wait stay unread. Over [HTTP/2](../api/fiber.md#http2), four of them on one connection keep the first one from arriving, so use `NewConflictLock` for uploads. Both only lock within the current process; implement `Locker` yourself to coordinate several instances. The middleware calls `Lock` before it runs the handler and `Unlock` once the request is done, so `Lock` either takes the key, blocking until the caller holds it if it waits, or returns an error. A `*fiber.Error` it returns, such as `ErrRequestInProgress`, is passed to the error handler as it is, so a `Locker` of your own answers `409` by returning `ErrRequestInProgress`; any other error answers `500`.

## Behavior

* A request passes through untouched when `Next` returns `true` or when it carries no key. The header is optional unless `RequireKey` is set: then a request that omits it is refused with `ErrMissingIdempotencyKey` (`400 Bad Request`), as the draft asks of an operation documented to require it, except one the server refused while reading it, which keeps that refusal.
* The key is read from `KeyHeader`, `Idempotency-Key` by default. While `KeyHeader` is `Idempotency-Key`, a request that does not carry it is read from `X-Idempotency-Key`, the header earlier versions read by default, so their clients keep working; a request that carries both with different keys is refused. A value in double quotes, as the draft writes it (`Idempotency-Key: "8e03978e-40d5-43e8-bc93-6894a57f9324"`), is read as a Structured Field String ([RFC 9651](https://www.rfc-editor.org/rfc/rfc9651)): the key is what the quotes hold, unescaped, and any parameters after it are checked and ignored. Any other value is the key as it is, so the quoted and the bare spelling of a key name the same key and share its stored response. `KeyHeaderValidate` is given the key without the quotes. Earlier versions kept the quotes in the key, so a response they stored for a quoted key, which only a validator of your own let through, is not found after the upgrade, and a retry of that request runs the handler again.
* A header that cannot be read as one key is refused with `ErrInvalidIdempotencyKey` (`400 Bad Request`) rather than passed on without idempotency: one repeated on several lines, empty ones included, one quoted but malformed, or one quoted and empty (`""`), whose key could not tell one request from another, whatever `KeyHeaderValidate` accepts. A single empty header counts as no key. A key sent in the trailer section is not read, since the router drops a request's trailer section before any handler runs.
* The first request with a key runs the handler. If the handler returns without an error, its status, body and headers are stored under the key for `Lifetime`, whatever the status code but `421` and `425`, which say that the request was not processed. A handler that returns an error is not stored, so the next request with that key runs the handler again. A response that it has sent with [`c.End()`](../api/ctx.md#end) before is stored as it was sent, whatever the handler does or returns after that.
* Header lines already present before the handler runs are left out of the stored response when their name and value are unchanged. Earlier middleware runs on every request, so its CORS decisions and request IDs are not replayed from the first request. New or changed lines from the handler and downstream middleware are still stored, subject to `KeepResponseHeaders`; repeated identical lines are counted individually. A replay adds the stored lines to the ones earlier middleware set for it, without merging list-valued fields such as `Vary`.
* A header whose earlier value the handler or downstream middleware replaced or deleted is replayed as they left it: the replay drops the lines earlier middleware set for that header, so a route-level CORS policy, for example, is not sent together with the app-wide one it replaced. `Vary` and the cookies are the exception, with their stored lines always added. An entry stored before this was recorded is replayed with both values until it expires.
* Register middleware whose decisions must be made for every request, such as CORS and request ID, before idempotency. Middleware registered after it runs only on a cache miss, and its response headers are replayed with the stored response. Entries written before upstream header filtering was introduced retain their original headers until they expire; the storage keys are unchanged, so upgrading does not cause an already-recorded operation to run again.
* A streamed response that declares no length (`SendStreamWriter`, or `SendStream` without a size) is sent as it is produced and not stored, since storing it would mean reading it to its end first. The next request with that key runs the handler again. A stream of known length, such as `SendFile` serves, is read and stored like any other response when it is no longer than 1 MiB and delivers that length without an error; otherwise it is sent as read and not stored. Nor is a stream that the handler sends with [`c.End()`](../api/ctx.md#end).
* Cookies are not stored: `Set-Cookie` and the obsolete `Set-Cookie2` are left out of the stored response unless `KeepResponseHeaders` names them. The client that caused the miss still receives them, and a replay does not, so a retry after a lost response does not set the cookie. A stored entry is replayed through the same filter, so one that holds a cookie, written by an earlier version or under a configuration that named it, is replayed without it.
* With a list in `KeepResponseHeaders`, the headers [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110) requires with the stored body or status are replayed too, whether the list names them or not: `Content-Encoding`, `Content-Range`, `WWW-Authenticate`, `Proxy-Authenticate`, `Allow`, `Upgrade` and `Connection`. Without them, a client could not decode a compressed body, for example. An entry an earlier version stored without them is replayed without them until it expires.
* Later requests with the same key receive the stored response and the handler does not run. A request that arrives while the first is still running is refused with `ErrRequestInProgress` (`409 Conflict`) by the default `Lock`, and its retry, once the first is done, receives the stored response; with `NewMemoryLock` it waits for `Lock` and then receives the stored response. A request that reaches the middleware again with a key it holds the lock of, by `RestartRouting` or by a second registration, does not wait for itself: it runs on, and the pass that took the lock stores the response. This holds for every idempotency middleware on the route, whatever its `Lock`, so a second registration with its own `Storage` stores nothing for a key the first one holds.
* With `ReplayHeader` set, such as to `Idempotent-Replayed`, a replayed response carries that header with the value `true`, over any value the stored response holds for it, so a client can tell it from a first answer; the middleware adds nothing to the first response. `IsFromCache` tells the app the same.
* A key belongs to the method, host and path of the request that stored it. A request the middleware applies to that sends it with another method, to another host or on another path is refused with `ErrReusedIdempotencyKey` (`422 Unprocessable Content`): its handler does not run, and nothing of the stored response is sent. A request that `Next` skips, such as a `GET` by default, is not looked at and runs as it would without the key. The path is `c.Path()` as the middleware is reached, the path the request is routed by: an escaped letter or a dot segment is resolved first, so `/pay%6dents` and `/x/../payments` are `/payments`, and a path that earlier middleware rewrote counts as rewritten. A trailing slash and the letter case are kept, so `/payments/` and `/Payments` are other paths than `/payments`, even where the router serves them alike. The host is `c.Hostname()`, the one [`app.Domain`](../api/app.md#domain) routes by, so two hosts with handlers of their own for one path do not share a key. It is compared as a `Domain` route compares it: the letter case, the trailing dot of a fully-qualified name and the port make no other host, and behind a trusted proxy it is `X-Forwarded-Host`. A client that retries on another hostname of the same service, such as a failover name, is refused, so have it retry on the host it first used. Replicas that share a `Storage` have to see the same host for a retry as well: where a proxy rewrites `Host` for each backend, set [`TrustProxy`](../api/fiber.md#trustproxy) so that the `X-Forwarded-Host` it sends is read. A SHA-256 digest of the method, host and path is stored with the response. A response an earlier version stored holds none and is replayed on any route until it expires.
* The query and the body are not compared unless `Fingerprint` is set, so a retry with the same key on the same method, host and path but with a different payload gets the original response, and so does anyone else who sends the key there, unless `KeyScope` is set.
* With `Fingerprint`, a key is replayed only to the request it was stored for. `Fingerprint` returns the bytes that identify a request's payload, such as its body; a SHA-256 digest of them, of the method, of the path as routed and of the query as the client spelled it, or as earlier middleware changed its arguments, is stored with the response, and a later request with the key whose digest differs is refused with `ErrReusedIdempotencyKey` (`422 Unprocessable Content`), as the draft asks, without running the handler or sending the stored response. Only the digest is stored, never the payload. It is taken before the handler runs, so a handler that rewrites the request does not change it. A response stored under the `idempotency:` prefix without a digest, by an earlier version or by an instance without `Fingerprint`, is replayed. With the default `Lock`, a duplicate that arrives while the first request still runs gets `409 Conflict` whatever its payload, since the digest of a request in progress is stored only once it is done, and its retry then gets `422` if the payload differs; with `NewMemoryLock` it waits for the first request and is checked once it holds the lock, so it gets `422` then.
* With `KeyScope`, a response is stored under the scope and the key together. A request replays only what was stored in its own scope, and a request in another scope that sends the same key runs the handler and stores a response of its own.
* A key that fails `KeyHeaderValidate` ends the request with the error the validator returns. The default validator wraps `ErrInvalidIdempotencyKey`, a `*fiber.Error` that answers `400 Bad Request`. A validator of your own gets that status by wrapping `ErrInvalidIdempotencyKey` too, or another by returning a `*fiber.Error`; a plain error it returns is answered with `500`.
* A request the server refused while reading it, such as one declaring a body over `BodyLimit`, goes no further than this middleware when it carries a key or `RequireKey` is set, also where a handler registered with `Use` would run for it. Register middleware whose work the refusal needs as well, such as [cors](./cors.md), [requestid](./requestid.md) and [logger](./logger.md), ahead of this one. Nothing is stored under its key, and the retry with that key runs the handler. Nor is the response stored to an upload that broke off while `c.Body()` or a binder read it with [`StreamRequestBody`](../api/fiber.md#streamrequestbody). A handler that reads `c.Req().BodyStream()` itself has to return the error of a failed read.
* A request whose handler closed the connection with `c.Drop()` was sent no response, so nothing is stored under its key and the retry with that key runs the handler. The same holds for a hijacked request: fasthttp sends the response before a hijack handler unless `HijackSetNoResponse(true)` was set, but what the hijack handler writes after it is not part of that response, so a hijack after a response is not stored either: a handler that hijacks runs again on a retry.

:::caution Treat a key as a secret
Whoever sends a stored key with the method, host and path it was stored for receives the response stored for it, whatever the user of their request and, unless `Fingerprint` is set, whatever its query or body: its status, its body and every header the config keeps. The default validator checks only the length, so `00000000-0000-0000-0000-000000000000` passes. Have clients draw keys from a cryptographically secure random source, such as a version 4 UUID, and never derive one from a counter, a timestamp or an identifier like a user ID that another client can guess. When responses differ per user, set `KeyScope` to something that identifies the caller, so that a key someone else sent or guessed returns nothing stored for you. If you name a cookie in `KeepResponseHeaders`, scope the keys too: an unscoped replay would hand that cookie to whoever sends the key. Only the cookies are left out by default. A session or token carried in another response header, such as the session ID the session middleware writes to the header it reads it from, is stored and replayed like any header: list the headers to replay in `KeepResponseHeaders` so that it is left out, or scope the keys.
:::

:::caution Put timeout in front
Register the [timeout](./timeout.md) middleware before this one. A timed-out handler can keep running after the client got its `503`. With `timeout` in front, this middleware waits for that handler: it holds the lock until the handler ends and then stores its response for the retry, if it is one that is stored (see [Behavior](#behavior)). In the other order it sees the timeout error when the deadline passes, stores nothing and releases the lock, so a retry runs the handler again, even while the first run is still going.

```go
app.Post("/payments", timeout.New(idempotency.New(), timeout.Config{
    Timeout: 5 * time.Second,
}), createPayment)
```

In this order, a handler that gives up and returns an error has no response stored, so a retry runs it again. In the other order, when the handler returns a timeout error before the deadline passes and `OnTimeout` writes a response and returns `nil`, that response can be stored like any other, and a retry then gets it instead of running the handler.
:::

## Differences from the Draft

* A value that is not in double quotes is read as the key as it is, as earlier versions read it, although the draft defines the field as a Structured Field String only. Clients that send a bare UUID keep working.
* Without `Fingerprint`, which is off by default, a key reused on the same method, host and path with another payload gets the stored response. Draft -09 §2.4 allows this for a resource that does not fingerprint requests; set `Fingerprint` to have such a request refused with `422`.
* The errors carry the status the draft gives them, `400`, `409` or `422`, with the plain-text body of the default error handler. The draft asks for a body or a `Link` header that points to documentation; an `ErrorHandler` that answers with problem details adds it, as [Answer with Problem Details](#answer-with-problem-details) shows.
* With `NewMemoryLock`, a request that arrives while the first one with its key still runs waits for it, where the draft asks for `409 Conflict`. The default `ConflictLock` answers `409`.
* A header that does not parse, is repeated or holds two different keys across `Idempotency-Key` and `X-Idempotency-Key` is answered with `400 Bad Request`. The draft names no status for it; [RFC 9651 §4.2](https://www.rfc-editor.org/rfc/rfc9651#section-4.2) lets a recipient treat such a message as malformed, and ignoring the field would run a retry its client meant to be idempotent. A quoted empty value (`""`) parses, but its empty key cannot tell one request from another, so it is answered with `400` too.

:::caution Bound the storage
The default storage keeps every response until its `Lifetime` ends and has no size limit unless `MaxEntries` is set, so each new key a client sends adds an entry as large as the response. With `MaxEntries`, it keeps at most that many responses and drops the one stored longest ago to make room for another: memory stays bounded, but a client that sends many new keys can push out another client's response, whose retry then runs the handler again. In production, pass a `Storage` that limits its size or evicts entries, such as Redis with `maxmemory` set, or set `MaxEntries`, and put the [limiter](./limiter.md) before this middleware either way.
:::

## Examples

Import the middleware package:

```go
import (
    "errors"
    "slices"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/basicauth"
    "github.com/gofiber/fiber/v3/middleware/idempotency"
    "github.com/gofiber/fiber/v3/middleware/timeout"
)
```

Once your Fiber app is initialized, configure the middleware:

### Default Config (Skip **Safe** Methods)

By default, the `Next` function skips middleware for safe methods only:

```go
app.Use(idempotency.New())
```

### Skip **Idempotent** Methods Instead

Skip all idempotent methods (including `PUT` and `DELETE`) by overriding `Next`:

```go
app.Use(idempotency.New(idempotency.Config{
    Next: func(c fiber.Ctx) bool {
        // Skip middleware for idempotent methods (safe + PUT, DELETE)
        return fiber.IsMethodIdempotent(c.Method())
    },
}))
```

### Scope Keys by User

`KeyScope` returns the scope a key belongs to. Register the middleware that authenticates the request before this one, so that the user is known by the time the scope is asked for. A response is then stored, replayed and locked per user, and a key another user sent returns nothing stored for you:

```go
app.Use(basicauth.New(basicauth.Config{
    Users: users,
}))

app.Use(idempotency.New(idempotency.Config{
    KeyScope: func(c fiber.Ctx) string {
        return basicauth.UsernameFromContext(c)
    },
}))
```

The scope and the key are hashed together into the key the storage sees, so a user ID never appears in it and a long scope fits a storage that limits the length of its keys. Requests for which the function returns the same string share a scope, the empty string included, so return something for every request that has a key. Scoped and unscoped entries share one keyspace, so give an instance with `KeyScope` a storage of its own, or the same `KeyScope` to every instance that shares the storage.

### Refuse a Reused Key

With `Fingerprint`, a request that sends a stored key with another body, method, path or query is refused with `422 Unprocessable Content` instead of getting the response stored for the first request:

```go
app.Use(idempotency.New(idempotency.Config{
    Fingerprint: func(c fiber.Ctx) []byte {
        return c.Request().Body()
    },
}))
```

`c.Request().Body()` is the body as received, which a retry sends again byte for byte. The exception is a `multipart/form-data` body: the server parses it first and writes it back in a random field order, so set [`DisablePreParseMultipartForm`](../api/fiber.md#disablepreparsemultipartform) for such a route, without `StreamRequestBody`, or return the fields that identify the operation. `c.Body()` decodes a `Content-Encoding` first, and for one it does not support it answers `415` and returns the same error text for every body. Return only what identifies the operation: a field the client changes on every retry, such as a timestamp in the body, makes each retry a different request.

With [`StreamRequestBody`](../api/fiber.md#streamrequestbody), the middleware reads a streamed body into memory before it calls `Fingerprint`, within the app's `BodyLimit`, since `c.Request().Body()` reads a stream to its end whatever its size. It answers a larger body with `413 Request Entity Too Large`, one that stalls until the `ReadTimeout` with `408 Request Timeout`, and one that fails to read, such as a malformed chunk, with `400 Bad Request`, without running the handler. The handler finds the body in `c.Body()`, and `c.Request().BodyStream()` is `nil`. A route that takes uploads larger than `BodyLimit` as a stream needs an instance without `Fingerprint`.

### Answer with Problem Details

The middleware returns its errors as `*fiber.Error` values with the status the draft gives them, and the app's `ErrorHandler` writes the response. To answer with [problem details](https://www.rfc-editor.org/rfc/rfc9457) and a link to your documentation, as the draft's examples do, match the errors there:

```go
idempotencyErrors := []error{
    idempotency.ErrInvalidIdempotencyKey, // 400: malformed, empty, repeated or rejected by KeyHeaderValidate
    idempotency.ErrMissingIdempotencyKey, // 400: no key, with RequireKey
    idempotency.ErrRequestInProgress,     // 409: the first request with the key still runs
    idempotency.ErrReusedIdempotencyKey,  // 422: the key was stored for another request, with Fingerprint
}

app := fiber.New(fiber.Config{
    ErrorHandler: func(c fiber.Ctx, err error) error {
        fe, ok := errors.AsType[*fiber.Error](err)
        if !ok || !slices.ContainsFunc(idempotencyErrors, func(target error) bool { return errors.Is(err, target) }) {
            return fiber.DefaultErrorHandler(c, err)
        }
        c.Set(fiber.HeaderLink, `<https://example.com/docs/idempotency>; rel="describedby"; type="text/html"`)
        return c.Status(fe.Code).JSON(fiber.Map{
            "type":   "https://example.com/docs/idempotency",
            "title":  fe.Message,
            "status": fe.Code,
            "detail": err.Error(),
        }, "application/problem+json")
    },
})
```

### Keep a Cookie

A cookie is stored and replayed only when `KeepResponseHeaders` names it. Name the headers you want to replay, and scope the keys:

```go
app.Use(idempotency.New(idempotency.Config{
    KeepResponseHeaders: []string{fiber.HeaderContentType, fiber.HeaderSetCookie},
    KeyScope: func(c fiber.Ctx) string {
        return basicauth.UsernameFromContext(c)
    },
}))
```

A route that issues the cookie, such as a login, has no authenticated user yet, so a scope taken from the session or the credentials is the same empty string for every caller there, and the kept cookie would replay to whoever sends the key. Scope such a route by an identity the request itself carries, such as the account name in the login form, or skip the middleware on it with `Next`.

### Custom Config

```go
app.Use(idempotency.New(idempotency.Config{
    Lifetime: 42 * time.Minute,
    // ...
}))
```

## Config

Idempotency keys are hidden in logs and error messages by default. Set `DisableValueRedaction` to `true` only when you need to expose them for debugging.

| Property            | Type                   | Description                                                                                                                             | Default                                                            |
|:--------------------|:-----------------------|:----------------------------------------------------------------------------------------------------------------------------------------|:-------------------------------------------------------------------|
| Next                | `func(fiber.Ctx) bool` | Function to skip this middleware when it returns `true`; use `IsMethodSafe` or `IsMethodIdempotent`. | `func(c fiber.Ctx) bool { return fiber.IsMethodSafe(c.Method()) }` |
| Lifetime            | `time.Duration`        | Maximum lifetime of an idempotency key.                                                                                                 | `30 * time.Minute`                                                 |
| KeyHeader           | `string`               | Header that carries the idempotency key. `Idempotency-Key` also reads `X-Idempotency-Key` when it is absent. A quoted value is read as an RFC 9651 String. | `"Idempotency-Key"`                                                |
| KeyHeaderValidate   | `func(string) error`   | Function to validate the syntax of the idempotency key (e.g., UUID), given without the quotes of a quoted value. A quoted empty value (`""`) is refused with `400` before it is called. The error it returns is passed to the error handler as is; the default one wraps `ErrInvalidIdempotencyKey`, which answers `400`. | UUID length check (`36` characters)                                |
| KeyScope            | `func(fiber.Ctx) string` | Returns the scope a key belongs to, such as the ID of the authenticated user. A response is stored and replayed per scope and key, so a key another user sent or guessed returns nothing stored for you. Requests for which it returns the same string share a scope, the empty one included. | `nil` (the key identifies a request, whoever sends it)             |
| Fingerprint         | `func(fiber.Ctx) []byte` | Returns the bytes that identify a request's payload, such as `c.Request().Body()`. A SHA-256 digest of them, the method and the path and query as the handler sees them is stored with the response, and a request with the same key whose digest differs is refused with `422`. With `StreamRequestBody`, a streamed body is read within `BodyLimit` first, and a larger one answered `413`. | `nil` (a key reused with another query or body gets the stored response) |
| ReplayHeader        | `string`               | Header set to `true` on a replayed response, such as `Idempotent-Replayed`, so a client can tell it from a first answer. | `""` (none)                                                        |
| KeepResponseHeaders | `[]string`             | List of headers to preserve from original response, matched case-insensitively. `Content-Encoding` and the other headers RFC 9110 requires with the stored body or status are kept with any list, see [Behavior](#behavior). An empty list keeps all headers, like `nil`, but for `Set-Cookie` and `Set-Cookie2`, which are kept only when named. `Trailer` is never kept, since the trailer fields are not stored. | `nil` (keep all headers but the cookies)                           |
| MaxEntries          | `int`                  | Most responses the default in-memory storage keeps; storing another drops the one stored longest ago. Panics when negative or set with `Storage`. | `0` (no limit)                                                     |
| RequireKey          | `bool`                 | Refuses a request the middleware applies to that carries no key with `ErrMissingIdempotencyKey` (`400`). | `false`                                                            |
| DisableValueRedaction | `bool`                | Disables idempotency key redaction in logs and error messages. | `false`                                              |
| Lock                | `Locker`               | Locks an idempotency key while its first request runs. The default refuses a duplicate with `409 Conflict`; `NewMemoryLock()` makes it wait instead. Both only lock within this process. | `NewConflictLock()` (in-memory locker)                             |
| Storage             | `fiber.Storage`        | Stores response data by idempotency key. An entry is stored under `idempotency:` followed by the key, or by its digest with `KeyScope`, so the storage can be shared with other middleware. Responses an earlier version stored without that prefix are not replayed after the upgrade, so a retry with such a key runs the handler again, and the old entries expire on their own. The default store is private to this process and has no size limit unless `MaxEntries` is set. | In-memory storage                                                  |

## Default Config Values

```go
var ConfigDefault = Config{
    Next: func(c fiber.Ctx) bool {
        // Skip middleware for safe methods per RFC 9110 §9.2.1
        return fiber.IsMethodSafe(c.Method())
    },

    Lifetime: 30 * time.Minute,

    KeyHeader: fiber.HeaderIdempotencyKey,
    KeyHeaderValidate: func(k string) error {
        if l, wl := len(k), 36; l != wl { // UUID length is 36 chars
            return fmt.Errorf("%w: invalid length: %d != %d", ErrInvalidIdempotencyKey, l, wl)
        }

        return nil
    },

    KeyScope: nil,

    Fingerprint: nil,

    ReplayHeader: "",

    KeepResponseHeaders: nil,

    Lock: nil, // Set in configDefault so we don't allocate data here.

    Storage: nil, // Set in configDefault so we don't allocate data here.
    MaxEntries: 0,
    RequireKey: false,
    DisableValueRedaction: false,
}
```

## Request Context and Storage

The lookup before the handler passes the cancellation and deadline of `c.Context()` with the Fiber values to the storage. When the request context ends, a context-aware storage can return the context error instead of waiting; a request whose context was already canceled can fail the lookup this way. The write of the response after the handler is not canceled with the request.
