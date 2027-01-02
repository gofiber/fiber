---
id: limiter
---

# Limiter

The Limiter middleware for [Fiber](https://github.com/gofiber/fiber) throttles repeated requests to public APIs or endpoints such as password resets. It's also useful for API clients, web crawlers, or other tasks that need rate limiting.

Limiter redacts request keys in error paths by default so storage identifiers and rate-limit keys don't leak into logs. Set `DisableValueRedaction` to `true` when you need the key for troubleshooting. The key shown is the one the storage sees, so a key longer than 192 bytes appears as its SHA-256 digest.

:::note
This middleware uses our [Storage](https://github.com/gofiber/storage) package to support various databases through a single interface. The default configuration for this middleware saves data to memory, see the examples below for other databases.
:::

:::note
This module does not share state with other processes/servers by default.
:::

## Signatures

```go
func New(config ...Config) fiber.Handler

type Handler interface {
    New(config *Config) fiber.Handler
}
```

## Examples

Import the middleware package:

```go
import (
    "strings"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/limiter"
)
```

Once your Fiber app is initialized, use the middleware like this:

```go
// Initialize default config
app.Use(limiter.New())

// Or extend your config for customization
app.Use(limiter.New(limiter.Config{
    Next: func(c fiber.Ctx) bool {
        // Exempt one exact path. Don't exempt c.IP() == "127.0.0.1": behind a
        // reverse proxy on the same host, every request comes from there
        return c.Path() == "/healthz"
    },
    Max:          20,
    MaxFunc: func(c fiber.Ctx) int {
      return 20
    },
    Expiration:     30 * time.Second,
    ExpirationFunc: func(c fiber.Ctx) time.Duration {
      // Use longer expiration for sensitive endpoints. A window keeps the length of the
      // request that opened it, so give such a route its own key (see Dynamic expiration).
      // c.Path() keeps the letter case and trailing slashes the client sent, which the
      // router ignores by default, so /LOGIN and /login/ need to count as /login too
      if strings.EqualFold(strings.TrimRight(c.Path(), "/"), "/login") {
        return 60 * time.Second
      }
      return 30 * time.Second
    },
    KeyGenerator:          func(c fiber.Ctx) string {
        // Key by client, as the default does. Never key by a header the client
        // sends, such as X-Forwarded-For: a new value gets a new bucket
        return limiter.ConfigDefault.KeyGenerator(c)
    },
    LimitReached: func(c fiber.Ctx) error {
        return c.SendFile("./toofast.html")
    },
    Storage: myCustomStorage{},
}))
```

:::caution
The default `KeyGenerator` keys requests by `c.IP()`, and an IPv6 address by the `/64` network it is in, such as `2001:db8:1:2::/64`. An IPv6 customer is given a `/64` at least and can send from any address of it, so a key per address would let them pass the limit at will. Clients in one `/64` share a bucket for that reason, as IPv4 clients behind one NAT do. An IPv4-mapped address (`::ffff:203.0.113.7`), or one behind the NAT64 prefix `64:ff9b::/96`, is keyed by the IPv4 address it holds. A translator with a prefix of its own (`2001:db8:46::203.0.113.7`) puts all its IPv4 clients in one `/64`, and so in one bucket: behind such a one, return `c.IP()` as below. To limit every IPv6 address by itself, as on a private network whose clients you trust to keep theirs, return `c.IP()` from a `KeyGenerator` of your own; one that adds to the key of the client, such as a path, should build on `limiter.ConfigDefault.KeyGenerator(c)`.

Behind a reverse proxy, `c.IP()` only identifies a client if you configure `TrustProxy`, `TrustProxyConfig` and `ProxyHeader`, plus `EnableIPValidation` when the header is a chain your proxy appends to, such as `X-Forwarded-For`. Without them it is either the proxy's address, so every client shares one bucket, or the raw forwarded header, which a client can vary on every request to get a fresh bucket unless your proxy overwrites it with a single address. See the [reverse proxy guide](../guide/reverse-proxy.md#getting-the-real-client-ip-address).

The first time the default key is not one IP address, the limiter logs a warning that says so, once per limiter and without the key. An empty key, from a trusted proxy that sent no `ProxyHeader`, has a warning of its own, so a proxy's health check does not hide a chain. Set `RequireClientIP` to refuse such requests: each one gets `limiter.ErrNoClientIP`, which the app's `ErrorHandler` answers with `403 Forbidden` by default, and is not counted. That also refuses a request whose `c.IP()` names no address: one from a trusted proxy that sent no `ProxyHeader` while `EnableIPValidation` is off, or one whose peer has no address or a malformed one. A peer on a Unix socket has no IP address either: `c.IP()` is `0.0.0.0` for it unless a trusted proxy names the client, so those requests share one bucket, and `RequireClientIP` refuses them as [ipfilter](./ipfilter.md) does. So does a trusted proxy whose `ProxyHeader` names the client in a way that is not an IP address, such as `203.0.113.7:51234` or `unknown`: with `EnableIPValidation`, `c.IP()` falls back to the proxy, every such request shares its bucket, and the limiter logs a third warning for it. A header your proxy overwrites with a single address passes. What a custom context's `IP()` returns is checked the same way. A key from your own `KeyGenerator` is never checked.

Limiter bounds its keys itself (see `KeyGenerator` below). For keys you build from client values for another store, see [Storage keys derived from client values](../guide/reverse-proxy.md#storage-keys-derived-from-client-values).
:::

## Sliding window

Instead of using the standard fixed window algorithm, you can enable the [sliding window](https://en.wikipedia.org/wiki/Sliding_window_protocol) algorithm.

An example configuration is:

```go
app.Use(limiter.New(limiter.Config{
    Max:            20,
    Expiration:     30 * time.Second,
    LimiterMiddleware: limiter.SlidingWindow{},
}))
```

Each new window also considers the previous one (if any). The rate is calculated as:

```text
weightOfPreviousWindow = previousWindowRequests * (timeLeftInCurrentWindow / Expiration)
rate = ceil(weightOfPreviousWindow) + currentWindowRequests
```

The previous window therefore counts in full at the start of a window and fades out as the window runs.

A request over the limit gets status `429`, which a custom `LimitReached` may replace. Unless `DisableHeaders` is set, it also gets `Retry-After`: the number of seconds after which the client's next request passes, if every request on its key has the same limit and expiration and nothing else is counted against the key in between, a request of another client with the same key included ([RFC 9110 §10.2.3](https://www.rfc-editor.org/rfc/rfc9110#section-10.2.3)). The fixed window sends the time left in the window. For the sliding window that is too short, because the window still counts once it has ended, refused requests included: a refused request is a hit like any other, unless `SkipFailedRequests` or `SkipSuccessfulRequests` leaves it out. The wait runs until the hits have faded far enough to leave room for one more request, which is the end of the window after the open one at the latest. With `Max: 1` it always runs that long: a client refused 4 seconds into a 10-second window is told `Retry-After: 16`. A negative limit from `MaxFunc` lets no request through, however long the client waits; it is told that latest end. Where the previous window is what put the client over the limit, the wait can also end before the open window does.

## Several instances: atomic fixed window

`FixedWindow` and `SlidingWindow` serialize the requests for a key within one limiter only. Limiters on several instances that share a storage, such as Redis behind a load balancer, read and write the same entry without a shared lock, so their writes overwrite each other: under a burst for one key, N instances admit up to about N times `Max`.

`AtomicFixedWindow` counts each hit with one atomic increment of a storage that implements the optional `fiber.IncrementStorage` interface, so all instances share one counter per window and key, and a request is refused when its increment takes the counter past `Max`. A hit that `SkipSuccessfulRequests` or `SkipFailedRequests` gives back no longer counts, so more requests than `Max` can pass in that window:

```go
app.Use(limiter.New(limiter.Config{
    Max:               20,
    Expiration:        30 * time.Second,
    Storage:           storage, // implements fiber.IncrementStorage
    LimiterMiddleware: limiter.AtomicFixedWindow{},
}))
```

The window opens with the first hit of its key and lasts `Expiration`, as in the fixed window. The storage keeps that time, so the clocks of the instances need not agree. The counters live under `limiter-count:<key>`, apart from the entries of the other strategies, so a window starts over when you switch, unless the namespace you switch to still holds a live entry for the key, as after switching back within one window.

A request that passes costs one increment, and one more when `SkipSuccessfulRequests` or `SkipFailedRequests` gives its hit back. The credit tells the storage how much time the window's counter can have left at most, so a credit that reaches the storage after the next window opened leaves the new counter as it is, and no credit takes a counter below 0. An instance abandons a credit it has not sent in time, with a margin, so that neither a credit held up for about a window nor a late reply to the increment it gives back reaches the next window's counter; a credit already sent that the storage runs about a window later still can. The guarantee assumes one `Expiration` per key. A refused request costs one increment, and with either `SkipSuccessfulRequests` or `SkipFailedRequests` one more to give the hit back: sent before the built-in `LimitReached` runs, so the refusal does not count while it does, and after a custom `LimitReached` only when a Skip option skips the status it answered with, so its slot is not given up while it runs.

With a storage that lacks `IncrementWithContext`, the built-in store included, `AtomicFixedWindow` is `FixedWindow`. There is no atomic sliding window: its rotation moves the counts of two windows and the expiry together, which one increment cannot express.

## Dynamic limit

You can also calculate the limit dynamically using the `MaxFunc` parameter. It receives the request context and allows you to compute a different limit for each request. Returning `0` skips the limiter for that request, and a negative value rejects every request. `Next` runs before `MaxFunc`, so a request that `Next` skips never reaches it.

Example:

```go
app.Use(limiter.New(limiter.Config{
    MaxFunc:  func(c fiber.Ctx) int {
      // Look the limit up for the authenticated caller, not for a value the client
      // picks, such as a route parameter. Give an unknown caller a positive
      // default: 0 skips the limiter
      return getUserLimit(fiber.Locals[string](c, "userID"))
    },
    Expiration:     30 * time.Second,
}))
```

## Dynamic expiration

You can also calculate the expiration dynamically using the `ExpirationFunc` parameter. It receives the request context and allows you to set a different expiration window for each request.

Window accounting is whole-second, so a positive duration below one second is treated as a one-second window. A zero or negative duration falls back to the configured `Expiration`, which is one minute unless you set another.

Requests that share a key share one window, and a window keeps the length given by the request that opened it. With the default `KeyGenerator`, which keys by client, a request that arrives while a window opened by another route is running joins that window: its `X-RateLimit-Reset` is what remains of it, whatever `ExpirationFunc` returns for the request. A route that needs a window of its own needs a key of its own.

The sliding window weighs the previous window's hits by the time left in the open window divided by the length the current request asks for, capped at 1. That is exact only while every request for a key asks for the same length: a longer one counts fewer of the previous hits.

Example:

```go
app.Use(limiter.New(limiter.Config{
    Max:     20,
    ExpirationFunc: func(c fiber.Ctx) time.Duration {
      return getExpirationForRoute(routePath(c))
    },
    // One window per client and path
    KeyGenerator: func(c fiber.Ctx) string {
      return limiter.ConfigDefault.KeyGenerator(c) + routePath(c)
    },
}))

// routePath folds the spellings that the router sends to the same route by
// default. c.Path() keeps the letter case and trailing slashes the client sent,
// so a key built on it would give /login, /LOGIN and /login// a window and a
// Max each.
func routePath(c fiber.Ctx) string {
    return strings.TrimRight(strings.ToLower(c.Path()), "/")
}
```

A key built from the path still gives every value of a route parameter its own window, such as each `:id` of `/users/:id`. For one window per route whatever the path holds, register a limiter on the route itself, as in `app.Post("/login", limiter.New(limiter.Config{Max: 5, Expiration: time.Minute}), login)`: the router runs it for every spelling of the path that reaches the handler, and each limiter keeps its own counters unless they share a `Storage`.

## Concurrency and storage access

The limiter reads an entry, updates it and writes it back while holding a lock on its key, so concurrent requests for one key through the same limiter never read the same count. Requests for different keys run in parallel. Those for one key wait for each other's storage round trips: with a slow external storage, a client that sends 100 requests at once, as it can over one HTTP/2 connection, waits long for the last answer. That is the price of exact counts within one limiter, because `fiber.Storage` offers no atomic increment to rely on. The locks are not shared between limiters, so limiters, in one process or several, that use the same storage and key overwrite each other's counts: under a burst for one key, a stale write undoes hits that others counted, so together they admit far more than `Max`, and a single limiter can pass more than `Max` too. To count exactly across limiters, use [`AtomicFixedWindow`](#several-instances-atomic-fixed-window) with a storage that implements `fiber.IncrementStorage`.

Limiters that share a `Storage` share one counter per key, whatever each key means to its limiter. Give each limiter its own key prefix, such as `"login:" + c.FormValue("username")`, when one keys on a value the client chooses: otherwise a client can send another client's IP address as that value and spend the address-keyed limit of that client.

The key a `KeyGenerator` returns can point into the memory of the request, as the result of `c.Get` does, which fasthttp reuses for the next request on the connection. The built-in store copies the keys it keeps. A custom `Storage` may keep the key it is given, so the limiter hands it a copy: one allocation per request, taken before the storage is read.

With `FixedWindow` and `SlidingWindow`, a request that passes costs one storage read and one write. A second read and write follows the handler when:

- `SkipSuccessfulRequests` applies to the response (status below 400) or `SkipFailedRequests` does (status 400 or above), to give the hit back.
- The algorithm is the sliding window and headers are enabled, so that `X-RateLimit-Remaining` and `X-RateLimit-Reset` describe the state at the end of the request. Set `DisableHeaders` to avoid it.

A refused request costs one read and one write. With either Skip option, a custom `LimitReached` whose response is skipped (a `429`, or a status the option skips) adds a second read and write under the lock to give the hit back, because the hit stays counted while the handler runs so a concurrent request cannot take its slot. A storage error on that give-back turns the `429` the handler wrote into a `500`, in the sliding window as well as the fixed one. A custom sliding refusal also sends the counted `Retry-After`, read off the entry with its hit still counted, which can run up to a window over the real wait.

A request the [timeout middleware](./timeout.md) gave up on is answered with the timeout response, while its handler may still be writing the response in the context. The limiter leaves that response alone: the timeout response carries no `X-RateLimit-*` headers, and `SkipFailedRequests` and `SkipSuccessfulRequests` judge the status of the timeout response.

A request that is sent no final response, because the handler ends it with `c.Drop()` or hijacks the connection with `HijackSetNoResponse(true)`, behind the [adaptor](./adaptor.md), which aborts a hijacked net/http request, after a `1xx` such as a WebSocket upgrade, or after a `2xx` to `CONNECT`, which opens a tunnel, is neither a success nor a failure: it keeps its hit under both `SkipSuccessfulRequests` and `SkipFailedRequests`. A hijack after any other final response counts by its status, which is the error's status when the handler returns an error.

A request counts once, also if a handler sends it through the limiter again with [`c.RestartRouting()`](../api/ctx.md#restartrouting). It counts again if it has another key or a lower limit then, such as one that goes by the path, or if an `ErrorHandler` restarts it, which runs after the limiter.

A request counts while it runs, and a Skip option gives its hit back once it has ended. So within a window, `Max` also limits how many requests a client can run at once, even if `SkipSuccessfulRequests` is set and all of them succeed. One that outlasts its window no longer counts with the fixed window. With `SlidingWindow`, it still counts in part during the next one, as every hit does. A browser that loads a page over HTTP/2 sends up to 100 at once: choose a `Max` with room for that, or put the limiter on the routes that need it, such as the login. A client that was refused for this reason passes again as soon as one of its requests has ended, which can be sooner than `Retry-After` says.

## Requests that fail after the handler ran

`SkipFailedRequests` goes by the status at the end of the request, not by whether the handler ran. Middleware between the limiter and the handler, such as [ETag](./etag.md) for a request with `If-Match`, can turn a successful response into a `412`, which is then not counted although the handler did its work. Register the limiter behind such middleware. Use the option to forgive failures, as in a limit on form submissions, and where the limit has to bound the work of a handler, leave it off or add a second limiter without it.

## Config

| Property               | Type                      | Description                                                                                 | Default                                  |
|:-----------------------|:--------------------------|:--------------------------------------------------------------------------------------------|:-----------------------------------------|
| Next                   | `func(fiber.Ctx) bool`   | Next defines a function to skip this middleware when it returns true. It runs before `MaxFunc`. | `nil`                                    |
| Max                    | `int`                     | Maximum number of recent requests within `Expiration` seconds before sending a 429 response. A value of `0` or less selects the default. | 5                                        |
| MaxFunc                | `func(fiber.Ctx) int`     | Function that calculates the maximum number of recent requests within `Expiration` seconds before sending a 429 response. Returning `0` skips the limiter for that request; a negative value rejects every request. | A function that returns `cfg.Max`    |
| KeyGenerator           | `func(fiber.Ctx) string` | Function to generate custom keys; uses `c.IP()` by default, and the `/64` network of an IPv6 address. A key longer than 192 bytes, or starting with `sha256:`, is replaced by its SHA-256 digest (`sha256:<hex>`) before it reaches the storage, so oversized keys are still limited per client. | A function using the network of `c.IP()`   |
| RequireClientIP        | `bool`                    | Refuses a request whose default key, `c.IP()`, is not one IP address, such as a raw `X-Forwarded-For` chain, with `limiter.ErrNoClientIP` (`403 Forbidden` by default) and without counting it. A key from a custom `KeyGenerator` is not checked. | false                                    |
| Expiration             | `time.Duration`           | Duration to keep request records in memory, which is also the length of the window. It is counted in whole seconds: a positive value below one second is floored to one second, and zero or a negative value selects the default. | 1 * time.Minute                          |
| ExpirationFunc         | `func(fiber.Ctx) time.Duration` | Function that calculates the expiration duration dynamically. Positive values below one second are floored to one second; non-positive values fall back to `Expiration`. Requests that share a key share a window, which keeps the length given by the request that opened it. | A function that returns `cfg.Expiration` |
| LimitReached           | `fiber.Handler`           | Called when a request exceeds the limit, with the response status already set to `429`. A handler that only writes a body, such as `c.SendFile`, keeps it; one that sets a status or returns a `*fiber.Error` replaces it. | A function sending a 429 response          |
| SkipFailedRequests     | `bool`                    | When set to `true`, requests with status code ≥ 400 aren't counted once they have ended, see [Concurrency and storage access](#concurrency-and-storage-access). A refused request counts by the status `LimitReached` answers with, except that a `429` never counts when either Skip option is set, so retries past the limit do not extend the lockout, while a custom `LimitReached` that answers below `400` still counts. A handler that returns an error other than a `*fiber.Error` counts as a 500 unless it already set an error status, and one that panics always does. | false                                    |
| SkipSuccessfulRequests | `bool`                    | When set to `true`, requests with status code < 400 aren't counted once they have ended, see [Concurrency and storage access](#concurrency-and-storage-access). A refused request counts by the status `LimitReached` answers with, except that a `429` never counts when either Skip option is set, so a client refused while its successful requests were still running is not locked for the window, while a custom `LimitReached` that answers another status at or above `400` still counts. A handler that returns an error other than a `*fiber.Error` counts as a 500 unless it already set an error status, and one that panics always does. | false                                    |
| DisableHeaders         | `bool`                    | When set to `true`, the middleware omits rate limit headers (`X-RateLimit-*` and `Retry-After`). Otherwise a request that passes carries `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (seconds until the window ends), and a rejected one carries `Retry-After` (seconds until the client's next request passes). | false                                    |
| DisableValueRedaction  | `bool`                    | Disables redaction of limiter keys in error messages and logs. A key longer than 192 bytes is shown as its SHA-256 digest. | false                                    |
| Storage                | `fiber.Storage`           | Persists middleware state. A custom storage keeps an entry under `limiter:<key>`, at most 200 bytes, so it can be shared with other middleware; the in-memory default keeps the bounded key alone, at most 192 bytes. Counters stored by an earlier version are not read after the upgrade, so every window starts over once, and the old entries expire on their own. `AtomicFixedWindow` keeps a counter under `limiter-count:<key>` instead. | An in-memory store for this process only |
| LimiterMiddleware      | `limiter.Handler`         | Selects the algorithm implementation. Implementations now receive a pointer to the active config when their `New` method is invoked. `AtomicFixedWindow` counts across instances that share a storage implementing `fiber.IncrementStorage`. `FixedWindow`, `SlidingWindow` and `AtomicFixedWindow` give a field that config leaves unset its default, so calling their `New` directly with a partial config works. `New` works on a copy, which leaves the config you pass as it is. | A new Fixed Window Rate Limiter          |

:::note
A custom store can be used if it implements the `fiber.Storage` interface, which is declared in [`storage_interface.go`](https://github.com/gofiber/fiber/blob/main/storage_interface.go). `AtomicFixedWindow` also needs the optional `fiber.IncrementStorage` interface declared beside it.
:::

## Default Config

```go
var ConfigDefault = Config{
    Max:        5,
    // MaxFunc defaults to nil and is set dynamically to return cfg.Max
    Expiration: 1 * time.Minute,
    // ExpirationFunc defaults to nil and is set dynamically to return cfg.Expiration
    // Keys by c.IP(), and an IPv6 address by its /64 network
    KeyGenerator: defaultKeyGenerator,
    LimitReached: func(c fiber.Ctx) error {
        return c.SendStatus(fiber.StatusTooManyRequests)
    },
    SkipFailedRequests: false,
    SkipSuccessfulRequests: false,
    DisableHeaders:        false,
    DisableValueRedaction: false,
    RequireClientIP:       false,
    LimiterMiddleware: FixedWindow{},
}
```

### Custom Storage/Database

You can use any storage from our [storage](https://github.com/gofiber/storage/) package.

```go
storage := sqlite3.New() // From github.com/gofiber/storage/sqlite3/v2

app.Use(limiter.New(limiter.Config{
    Storage: storage,
}))
```
