---
id: sse
---

# SSE

The SSE handler provides the transport pieces for Server-Sent Events: response headers, event formatting, flushing, heartbeat comments, and disconnect detection through `Flush` errors.

It intentionally does not include a hub, topics, authentication, replay storage, metrics, or external pub/sub bridges. Those are application concerns that can be composed around the stream handler.

## Signatures

```go
func New(config ...Config) fiber.Handler

type Handler func(c fiber.Ctx, stream *Stream) error

var ErrWriteTimeout = errors.New("sse: write timed out")

var ErrShutdown = errors.New("sse: server is shutting down")
```

## Examples

Import the SSE package:

```go
import (
    "context"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/sse"
)
```

Once your Fiber app is initialized, mount an SSE endpoint like this:

```go
app.Get("/events", sse.New(sse.Config{
    Retry: 5 * time.Second,
    Handler: func(c fiber.Ctx, stream *sse.Stream) error {
        return stream.Event(sse.Event{
            Name: "message",
            Data: fiber.Map{"message": "hello"},
        })
    },
}))
```

Before `Handler` runs, the middleware sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`, and `X-Accel-Buffering: no`, which stops nginx from buffering the stream. Directives an earlier middleware has set in `Cache-Control`, such as `private`, stay in front of `no-cache`. It sets no `Connection` field: an HTTP/1.1 connection persists without one, and the server sends `keep-alive` to an HTTP/1.0 client that asked for it and `close` when the connection ends with the response. The server sends the response header with the first bytes of the body, so a stream writes some as soon as it starts: the `retry` field when `Config.Retry` is set, and otherwise an empty comment (`:` and a blank line), which a client ignores. The client then knows at once that the stream is open: `EventSource` fires `open` while `Handler` still has nothing to send.

An HTTP/1.0 request is a known deviation: the server frames a stream, whose length it cannot know, with `Transfer-Encoding: chunked` whatever the version of the request, though a server must not send that coding to an HTTP/1.0 client ([RFC 9112, Section 6.1](https://www.rfc-editor.org/rfc/rfc9112#section-6.1)), which cannot decode it. `EventSource` clients speak HTTP/1.1 or later. If a proxy in front of the app speaks HTTP/1.0 to it, switch it to HTTP/1.1 (`proxy_http_version 1.1;` in nginx).

`Handler` runs in its own goroutine, which starts when the server begins to send the response body. By then every middleware registered before the route has returned from `c.Next()`, the response headers are on their way, and a session middleware has already saved its session, so read what `Handler` needs from such middleware in a handler that runs before `sse.New`. A response whose body is never sent runs neither `Handler` nor `OnClose`, but `OnDiscard`: the answer to a `HEAD` request, a response that another middleware or the error handler replaced, and one that the timeout middleware answered for. Stop work started for the stream there, such as a job a handler before `sse.New` started for `Handler` to report on. So every request runs either `OnDiscard`, or `Handler` followed by `OnClose`: `Handler` runs even when the first write of its stream has already failed, and then finds `Done` closed and `Err` set.

For long-running streams, subscribe each client to its own event channel and stop when the client disconnects.
A single shared channel load-balances messages across clients; use a fan-out source when every client must receive every event:

```go
type Broker interface {
    Subscribe(ctx context.Context) (<-chan string, error)
}

app.Get("/events", sse.New(sse.Config{
    Handler: func(c fiber.Ctx, stream *sse.Stream) error {
        events, err := broker.Subscribe(stream.Context())
        if err != nil {
            return err
        }

        for {
            select {
            case msg, ok := <-events:
                if !ok {
                    return nil
                }
                if err := stream.Event(sse.Event{Name: "message", Data: msg}); err != nil {
                    return err
                }
            case <-stream.Done():
                return stream.Err()
            }
        }
    },
}))
```

`stream.Context()` is canceled when the stream ends or a write fails, and when `c.Context()` is. A plain cancellation of `c.Context()` after the handlers have returned and before the stream starts is ignored, as a middleware in front may cancel its own context when it returns. Pass it into database, broker, or gRPC calls:

```go
app.Get("/events", sse.New(sse.Config{
    Handler: func(c fiber.Ctx, stream *sse.Stream) error {
        rows, err := db.QueryContext(stream.Context(), "SELECT id FROM jobs")
        if err != nil {
            return err
        }
        defer rows.Close()

        return stream.Comment("connected")
    },
}))
```

A client reconnects whenever a stream ends, after the `retry` delay. To make it stop, answer its next request with `204 No Content` from a handler before `sse.New`: `EventSource` treats any response that is not `200 OK` with `text/event-stream` as final and does not reconnect, which also means the stream itself must go out as `200 OK`.

```go
app.Get("/events", func(c fiber.Ctx) error {
    if jobs.Done(c.Query("job")) {
        return c.SendStatus(fiber.StatusNoContent) // the client stops reconnecting
    }
    return c.Next()
}, sse.New(sse.Config{
    Handler: func(c fiber.Ctx, stream *sse.Stream) error {
        // ...
    },
}))
```

## Config

| Property          | Type                     | Description                                                                                          | Default               |
|:------------------|:-------------------------|:-----------------------------------------------------------------------------------------------------|:----------------------|
| Handler           | `sse.Handler`            | Required. Writes events to the stream. `New` panics if this field is omitted or `nil`.              | required (`nil` panics) |
| OnClose           | `func(fiber.Ctx, error)` | Called when the stream ends, with `nil` when the handler returned successfully while the stream was still open, and otherwise with the handler's error or the one `Stream.Err` reports, such as `sse.ErrShutdown`. A panic in `Handler` is recovered and passed here as an error (`sse: handler panic: ...`). Not called when `Handler` never ran: `OnDiscard` is called then. A panic in either callback is logged, since the [recover](./recover.md) middleware has returned by then. | `nil`              |
| OnDiscard         | `func(fiber.Ctx)`        | Called instead of `Handler` and `OnClose` when the response body is closed before the server reads it, so the stream never starts. `c` is the stream's request. | `nil`              |
| Retry             | `time.Duration`          | Initial EventSource reconnect delay, sent as the stream starts. With a value less than or equal to zero the stream starts with an empty comment instead. | `0`                |
| HeartbeatInterval | `time.Duration`          | Interval for SSE comment heartbeats. A value less than or equal to zero uses the default.            | `15 * time.Second` |
| WriteTimeout      | `time.Duration`          | Bounds each write to the client: once the server has been writing for this long, the connection is closed and the stream ends with `ErrWriteTimeout`. A value less than or equal to zero disables it. | `0`                |
| DisableHeartbeat  | `bool`                   | Disable automatic heartbeat comments. When disabled, a client that left may not be noticed over HTTP/1.1 until the next write. | `false`            |
| KeepOpenOnShutdown | `bool`                  | Leave the stream to `Handler` when the app or its server shuts down instead of ending it with `sse.ErrShutdown`. The shutdown then waits for `Handler` to return, up to its timeout. | `false`            |

## Default Config

```go
var ConfigDefault = Config{
    Handler:            nil,
    OnClose:            nil,
    OnDiscard:          nil,
    Retry:              0,
    HeartbeatInterval:  15 * time.Second,
    WriteTimeout:       0,
    DisableHeartbeat:   false,
    KeepOpenOnShutdown: false,
}
```

`ConfigDefault.Handler` is `nil`, but `Handler` is still required. Set it before calling `New`, or `New` will panic.

## Event

```go
type Event struct {
    Data  any
    ID    string
    Name  string
    Retry time.Duration
}
```

| Field | Type            | Description                                                                                                                                                                                                                       |
|:------|:----------------|:----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Data  | `any`           | Written as `data` fields. Strings, `[]byte`, and `json.RawMessage` are written as-is, `nil` writes no `data` field, and any other value is JSON encoded with the app's `JSONEncoder`. A value with line breaks becomes one `data` field per line. |
| ID    | `string`        | Sets the `id` field. Surrounding spaces and tabs are trimmed and a blank value is omitted.                                                                                                                                        |
| Name  | `string`        | Sets the `event` field. Surrounding spaces are trimmed and a blank value is omitted.                                                                                                                                              |
| Retry | `time.Duration` | Sets the `retry` field for this event. Values less than or equal to zero are omitted.                                                                                                                                             |

`ID` and `Name` must not contain a carriage return or line feed, which would start a new field. `ID` must also be valid UTF-8 without ASCII control characters other than a tab, or it would not come back in `Last-Event-ID` as it was written: a client ignores an `id` field that holds NUL and decodes the stream as UTF-8, and the server answers a request whose header holds any of the others with `400 Bad Request` ([RFC 9110, Section 5.5](https://www.rfc-editor.org/rfc/rfc9110#section-5.5)), after which `EventSource` does not reconnect. `Stream.Event` returns an error instead of writing such a value. Write `Name`, string or byte `Data` and comments as UTF-8 too: an event stream has no other encoding, and the client replaces invalid bytes with U+FFFD.
Keep an `ID` short as well: a client sends it back in a request header, and the server answers headers larger than its `ReadBufferSize`, 8 KB by default, with `431 Request Header Fields Too Large`, after which `EventSource` does not reconnect either.
Keep `[]byte` and `json.RawMessage` payloads unchanged until `Stream.Event` returns.

An event without `Data` dispatches nothing: `EventSource` fires no event for it, but its `ID` still becomes the client's last event ID and its `Retry` the reconnect delay, so it moves the point a reconnecting client resumes from without sending a message.

## Stream

```go
func (s *Stream) Event(event Event) error
func (s *Stream) Comment(comment string) error
func (s *Stream) Retry(retry time.Duration) error
func (s *Stream) Context() context.Context
func (s *Stream) Done() <-chan struct{}
func (s *Stream) Err() error
func (s *Stream) LastEventID() string
func (s *Stream) ResetLastEventID() error
```

Every write is flushed. A failed write closes `Done`, stores the error returned by `Err`, and lets the handler stop without relying on `fasthttp.RequestCtx.Done`, which is not a per-client disconnect signal. A connection error during writing or flushing can leave the last frame incomplete. `Event` validates `ID` and `Name` and encodes `Data` before it writes any part of the event. In every error case the stream ends and later writes return the same error. After a normal handler return, `Done` is closed and `Context()` is canceled while `Err()` remains `nil`; writes after that return `sse: stream closed`.

The stream also ends, with `Err()` returning `sse: stream closed`, when the client leaves over HTTP/2 or behind `adaptor.FiberApp`, or the server closes the response body, for example after a write to a client that has gone failed, and with `sse.ErrWriteTimeout` when it closed it because a write took longer than `WriteTimeout`. The server waits for `Handler` and `OnClose` to return before it reuses the request, so `c` stays the stream's own request in both, and a handler that ignores `Done` and `Context()` holds its request until it returns, and its connection too unless `WriteTimeout` closed it. Write to the client only through `stream`: replacing the response body through `c` (`Send`, `SendString`, `JSON` and the like) inside either callback waits for that callback and never returns.

When the app shuts down (`app.Shutdown`, `ShutdownWithTimeout`, `ShutdownWithContext` or a `GracefulContext` that is canceled), every open stream ends with `sse.ErrShutdown`: `Done` is closed, `Context()` is canceled, and writes return the error, which `OnClose` receives too unless the handler returned an error of its own. The shutdown waits for every connection to close, so it finishes once each handler and its `OnClose` have returned: at once for a handler that watches `Done` or `Context()`, and for one that does not when its next write fails. A stream whose client stopped reading ends only once the write it is in returns, so without `WriteTimeout` such a client can keep the shutdown waiting. A stream that starts while the app shuts down, once its `OnPreShutdown` hooks and any [`ShutdownDelay`](../api/fiber.md#shutdown-behind-a-load-balancer) are done, still sends the bytes that open it, the `retry` field among them, and has ended when `Handler` runs; one that starts earlier ends when they are done. A client reconnects after the `retry` delay, as it does after any end of the stream. With `KeepOpenOnShutdown`, a shutdown leaves the stream to its handler, which suits a stream that ends on its own, such as a model's answer: the shutdown then waits for the handler to return, up to its timeout. Behind `adaptor.FiberApp`, the shutdown of the `net/http` server waits for the streams but does not end them, so have it call `app.Shutdown()` too: `server.RegisterOnShutdown(func() { app.Shutdown() })`.

The middleware learns of the shutdown from `app.ShutdownSignal()`, which closes once the app's `OnPreShutdown` hooks and any `ShutdownDelay` are done and opens again when the server has shut down or the shutdown gave up, before the `OnPostShutdown` hooks, and from the server, which closes the `Done` channel of its requests when its own shutdown begins. The streams end after the `OnPreShutdown` hooks, so a hook can still write to the streams an app keeps track of, for example to send a last event, but must not wait for them to end. A shutdown of the server alone, such as `app.Server().Shutdown()`, ends a stream only through that channel, and only one whose request reached `sse.New` before that shutdown began: fasthttp leaves the channel closed after a shutdown that gave up waiting for its connections, so the middleware ignores one that is already closed when a request arrives.

Automatic heartbeat comments keep idle streams active and make silent client disconnects observable through the next flush error. If heartbeats are disabled, a handler waiting on an external source might not notice a disconnected client until it writes again. Over [HTTP/2](../api/fiber.md#http2) and behind [`adaptor.FiberApp`](./adaptor.md), the stream ends as soon as the client leaves. Stopping a stream waits for an in-flight heartbeat write to finish, so a very slow client can delay shutdown until the underlying write unblocks.

A client that keeps its connection open without reading does not make a write fail: once the socket buffers are full, the write blocks, and with it the handler, its heartbeat and the connection, until TCP gives up, which may be never. Set `WriteTimeout` to cut such a client:

```go
app.Get("/events", sse.New(sse.Config{
    WriteTimeout: 30 * time.Second,
    Handler: func(c fiber.Ctx, stream *sse.Stream) error {
        // ...
    },
}))
```

Each write of the stream then gets `WriteTimeout` from the time the server starts it, from the first, which takes the response header along, to the end of the response. A response header larger than the server's write buffer (`WriteBufferSize`, 8 KB by default) begins to go out before the stream starts, so only the server's own `WriteTimeout` bounds that part of it. When one takes longer, the connection is closed at once, also while the handler is still busy, the write the handler is in or makes next returns `sse.ErrWriteTimeout`, `Done` is closed, and `OnClose` receives `sse.ErrWriteTimeout`. A write the server makes after `Handler` has returned, of the last events it buffered or of the end of the response, still closes the connection when it takes longer, but `OnClose` has run by then with what `Handler` returned. Waiting for the next event does not count, so a stream can stay idle for longer, and a client that reads slowly is not cut as long as each write completes in time. While the stream is sent, `WriteTimeout` takes the place of the server's `WriteTimeout` (`fiber.Config.WriteTimeout`), which otherwise bounds the whole response and so ends a stream once it has run that long. The connection must honor write deadlines, as `net.Conn` implementations do. Over HTTP/2, only the stream is cut, and the connection stays open for the client's other requests unless it takes nothing at all. The server's `WriteTimeout` still ends a connection that takes nothing for that long, with every stream on it, so set it no shorter than that of the streams. Servers that do not run on Linux cannot tell that from a client on a slow line.

`LastEventID` returns the `Last-Event-ID` header sent by a reconnecting client, or an empty string.

`ResetLastEventID` writes an empty `id` field, which clears the client's last event ID: until an event sets an `ID` again, the client reconnects without `Last-Event-ID`, for example once the events it would resume from are gone. An `Event` with an empty `ID` writes no `id` field and leaves the client's last event ID as it was.

`Config.Retry` sends the initial reconnect delay when the stream opens. `Event.Retry` changes the reconnect delay for a specific event, following the SSE wire format. The delay is sent in whole milliseconds, rounded up, so a value below one millisecond becomes `retry: 1` rather than `retry: 0`.
