---
id: hooks
title: 🎣 Hooks
sidebar_position: 7
---

import Tabs from '@theme/Tabs';
import TabItem from '@theme/TabItem';

Fiber lets you run custom callbacks at specific points in the routing lifecycle. Available hooks include:

- [OnRoute](#onroute)
- [OnName](#onname)
- [OnGroup](#ongroup)
- [OnGroupName](#ongroupname)
- [OnListen](#onlisten)
- [OnPreStartupMessage/OnPostStartupMessage](#onprestartupmessageonpoststartupmessage)
  - [ListenData](#listendata)
- [OnFork](#onfork)
- [OnPreShutdown](#onpreshutdown)
- [OnPostShutdown](#onpostshutdown)
- [OnMount](#onmount)
- [OnBind](#onbind)
- [OnEncode](#onencode)
- [OnResponse](#onresponse)
- [OnRead](#onread)

Hooks of one kind run in the order you registered them. At startup, `OnListen` runs first, then `OnPreStartupMessage`, the banner and `OnPostStartupMessage`. At shutdown, `OnPreShutdown` runs before the server drains its connections and `OnPostShutdown` after. A `GracefulContext` that is done while the app is still starting up starts the shutdown as soon as the app has its listener, and a `Shutdown` call made then starts it at once, so the two sequences can overlap: the shutdown hooks can run while the startup hooks are still running, also for a context that was already done, or a `Shutdown` call made, before `Listen` was called (see [Server Shutdown](./fiber.md#server-shutdown)). What a returned error does depends on the hook; see [Errors returned by hooks](#errors-returned-by-hooks).

## Constants

```go
// Handlers define functions to create hooks for Fiber.
type OnRouteHandler = func(Route) error
type OnNameHandler = OnRouteHandler
type OnGroupHandler = func(Group) error
type OnGroupNameHandler = OnGroupHandler
type OnListenHandler = func(ListenData) error
type OnForkHandler = func(int) error
type OnPreStartupMessageHandler  = func(*PreStartupMessageData) error
type OnPostStartupMessageHandler = func(*PostStartupMessageData) error
type OnPreShutdownHandler  = func() error
type OnPostShutdownHandler = func(error) error
type OnMountHandler = func(*App) error
type OnBindHandler = func(c Ctx, data BindData)
type OnEncodeHandler = func(c Ctx, data EncodeData)
type OnResponseHandler = func(c Ctx)
type OnReadHandler = func(c Ctx, data ReadData)
```

## OnRoute

Runs after each route is registered. The callback receives the route so you can inspect its properties.

A registration that covers several methods runs the hook once per method: `Add` runs it once for each method it lists, and `Use` and `All` once for each entry of `RequestMethods`. Fiber also runs it for every `HEAD` route it generates for a `GET` route, which happens when the app starts or when [`RebuildTree`](./app.md#rebuildtree) runs. If the hook returns an error for one of those, Fiber panics with it, and the generated routes not yet notified, that one included, are notified the next time the app starts or `RebuildTree` runs.

:::note
The callback runs after the router lock is released and receives a snapshot of the route, so it may call other `App` methods such as `GetRoute` or `GetRoutes`. `Name` does not deadlock there either, but it names the app's latest registration, not the route passed to the hook: to name a generated `HEAD` route, name its `GET` route before the app starts. Assigning a field of the snapshot does not change the route, but its slices, such as `Handlers` and `Params`, and its annotation values are shared with the route, so treat them as read-only.
:::

```go title="Signature"
func (h *Hooks) OnRoute(handler ...OnRouteHandler)
```

## OnName

Runs when a route is named. The callback receives the route.

:::note
Like `OnRoute`, it runs after the router lock is released and receives a snapshot of the route.
:::

:::caution
`OnName` only works with named routes, not groups.
:::

```go title="Signature"
func (h *Hooks) OnName(handler ...OnNameHandler)
```

<Tabs>
<TabItem value="onname-example" label="OnName Example">

```go
package main

import (
    "fmt"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString(c.Route().Name)
    }).Name("index")

    app.Hooks().OnName(func(r fiber.Route) error {
        fmt.Print("Name: " + r.Name + ", ")
        return nil
    })

    app.Hooks().OnName(func(r fiber.Route) error {
        fmt.Print("Method: " + r.Method + "\n")
        return nil
    })

    app.Get("/add/user", func(c fiber.Ctx) error {
        return c.SendString(c.Route().Name)
    }).Name("addUser")

    app.Delete("/destroy/user", func(c fiber.Ctx) error {
        return c.SendString(c.Route().Name)
    }).Name("destroyUser")

    app.Listen(":5000")
}

// Results:
// Name: addUser, Method: GET
// Name: destroyUser, Method: DELETE
```

</TabItem>
</Tabs>

## OnGroup

Runs after each group is registered. The callback receives the group.

```go title="Signature"
func (h *Hooks) OnGroup(handler ...OnGroupHandler)
```

## OnGroupName

Runs when a group is named. The callback receives the group.

:::caution
`OnGroupName` only works with named groups, not routes.
:::

```go title="Signature"
func (h *Hooks) OnGroupName(handler ...OnGroupNameHandler)
```

## OnListen

Runs when the app starts listening via `Listen` or `Listener`, before the startup message is printed. With prefork enabled it runs once, in the master process after the child processes have started; the children do not run it.

```go title="Signature"
func (h *Hooks) OnListen(handler ...OnListenHandler)
```

<Tabs>
<TabItem value="onlisten-example" label="OnListen Example">

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/log"
)

func main() {
    app := fiber.New()

    app.Hooks().OnListen(func(listenData fiber.ListenData) error {
        scheme := "http"
        if listenData.TLS {
            scheme = "https"
        }
        log.Info(scheme + "://" + listenData.Host + ":" + listenData.Port)
        return nil
    })

    app.Listen(":5000", fiber.ListenConfig{DisableStartupMessage: true})
}
```

</TabItem>
</Tabs>

## OnPreStartupMessage/OnPostStartupMessage

Use `OnPreStartupMessage` to tweak the banner before Fiber prints it, and `OnPostStartupMessage` to run logic after the banner is printed (or skipped). You can use some helper functions to customize the banner inside the `OnPreStartupMessage` hook. Both hooks run even when `ListenConfig.DisableStartupMessage` is set, and with prefork they run in the master process only.

```go title="Signatures"
// AddInfo adds an informational entry to the startup message with "INFO" label.
func (sm *PreStartupMessageData) AddInfo(key, title, value string, priority ...int)

// AddWarning adds a warning entry to the startup message with "WARN" label.
func (sm *PreStartupMessageData) AddWarning(key, title, value string, priority ...int)

// AddError adds an error entry to the startup message with "ERROR" label.
func (sm *PreStartupMessageData) AddError(key, title, value string, priority ...int)

// EntryKeys returns all entry keys currently present in the startup message.
func (sm *PreStartupMessageData) EntryKeys() []string

// ResetEntries removes all existing entries from the startup message.
func (sm *PreStartupMessageData) ResetEntries()

// DeleteEntry removes a specific entry from the startup message by its key.
func (sm *PreStartupMessageData) DeleteEntry(key string)
```

- Assign `sm.BannerHeader` to override the ASCII art banner. Leave it empty to use the default banner provided by Fiber.
- Set `sm.PreventDefault = true` to suppress the built-in banner without affecting other hooks.
- `PostStartupMessageData` reports whether the banner was skipped via the `Disabled`, `IsChild`, and `Prevented` flags.
- Entries print from the highest `priority` to the lowest. An entry added without a priority gets `-1`, so it prints after the built-in ones.
- Adding an entry with a `key` that already exists replaces that entry, so you can change a built-in one.

The built-in entries use these keys and priorities:

| Key | Entry | Priority |
| --- | --- | --- |
| `server_address` | Server started on | `10` |
| `app_name` | Application name, only when `AppName` is set | `9` |
| `total_handlers` | Total handlers | `8` |
| `prefork` | Prefork | `7` when enabled, `6` when disabled |
| `pid` | PID | `5` |
| `process_count` | Total process count | `4` |

### Startup Message Customization

```go title="Customize the startup message"
package main

import (
    "fmt"
    "os"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Hooks().OnPreStartupMessage(func(sm *fiber.PreStartupMessageData) error {
        sm.BannerHeader = "FOOBER " + sm.Version + "\n-------"

        // Optional: you can also remove old entries
        // sm.ResetEntries()

        sm.AddInfo("git-hash", "Git hash", os.Getenv("GIT_HASH"))
        sm.AddInfo("prefork", "Prefork", fmt.Sprintf("%v", sm.Prefork), 15)
        return nil
    })

    app.Hooks().OnPostStartupMessage(func(sm *fiber.PostStartupMessageData) error {
        if !sm.Disabled && !sm.IsChild && !sm.Prevented {
            fmt.Println("startup completed")
        }
        return nil
    })

    app.Listen(":5000")
}
```

### ListenData

`ListenData` exposes runtime metadata about the listener:

| Field | Type | Description |
| --- | --- | --- |
| `Host` | `string` | Resolved hostname or IP address. |
| `Port` | `string` | The bound port. |
| `TLS` | `bool` | Indicates whether TLS is enabled. |
| `Version` | `string` | Fiber version reported in the startup banner. |
| `AppName` | `string` | Application name from the configuration. |
| `HandlerCount` | `int` | Total registered handler count. |
| `ProcessCount` | `int` | Number of processes Fiber will use. |
| `PID` | `int` | Current process identifier. |
| `Prefork` | `bool` | Whether prefork is enabled. |
| `ChildPIDs` | `[]int` | Child process identifiers when preforking. |
| `ColorScheme` | [`Colors`](https://github.com/gofiber/fiber/blob/main/color.go) | Active color scheme for the startup message. |

## OnFork

Runs in the prefork master process each time it starts a child process, including a child it starts again after a crash. The callback receives the PID of that child. The children themselves do not run it.

```go title="Signature"
func (h *Hooks) OnFork(handler ...OnForkHandler)
```

## OnPreShutdown

Runs when a shutdown begins, before the server stops accepting connections. It runs once per shutdown, whether `Shutdown`, `ShutdownWithTimeout`, `ShutdownWithContext` or a `GracefulContext` started it. With prefork enabled, the master runs it before it stops its children, and each child runs it once; see [Prefork](./fiber.md#prefork).

To give a load balancer time to stop sending requests, set [`ShutdownDelay`](./fiber.md#shutdown-behind-a-load-balancer) instead of sleeping in one of these hooks. The delay begins once they are done.

```go title="Signature"
func (h *Hooks) OnPreShutdown(handler ...OnPreShutdownHandler)
```

## OnPostShutdown

Runs once the shutdown has finished, even when it failed, and exactly once per shutdown. The callback receives the error the shutdown returned: `nil` after a clean shutdown, or for example `context.DeadlineExceeded` when the timeout expired while connections were still active. With prefork enabled, the master runs it when its children are gone or the shutdown has reached its time limit.

```go title="Signature"
func (h *Hooks) OnPostShutdown(handler ...OnPostShutdownHandler)
```

:::note
Fiber registers its own `OnPostShutdown` hook before yours. It terminates the configured [services](./services.md) and then closes the `SharedStorage`, so both are already gone when your hooks run.
:::

## OnMount

Fires after a sub-app is mounted on a parent. Register it on the sub-app: the parent app is passed to the callback, and it works for app, group and `Domain` mounts.

```go title="Signature"
func (h *Hooks) OnMount(handler ...OnMountHandler)
```

<Tabs>
<TabItem value="onmount-example" label="OnMount Example">

```go
package main

import (
    "fmt"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()
    app.Get("/", testSimpleHandler).Name("x")

    subApp := fiber.New()
    subApp.Get("/test", testSimpleHandler)

    subApp.Hooks().OnMount(func(parent *fiber.App) error {
        fmt.Print("Mount path of sub-app: " + subApp.MountPath())
        // Additional custom logic...
        return nil
    })

    app.Use("/sub", subApp)
}

func testSimpleHandler(c fiber.Ctx) error {
    return c.SendString("Hello, Fiber!")
}

// Result:
// Mount path of sub-app: /sub
```

</TabItem>
</Tabs>

:::caution
OnName, OnRoute, OnGroup, and OnGroupName are mount-sensitive. When you mount a sub-app that registers these hooks, the route and group paths it reports include the mount prefix, as do the `Params` and the `URL` of a route, but only for routes and groups registered after the mount. This covers every mount above the sub-app, up to the top-level app, whose routing settings the `URL` follows. The parent app's hooks do not run for the routes of its sub-apps.
:::

## OnBind

Runs for each call of a [`Bind`](./bind.md) method in a request the app serves: `Header`, `Cookie`, `Query`, `URI`, `Body`, `JSON`, `XML`, `Form`, `CBOR`, `MsgPack` and `All`. `Custom` and `RespHeader` do not run it. It runs once per call, before the method decodes anything, so a bind that fails is reported too. `Body` and `All` report only their own call, not the format or the sources they go on to decode, and `Body` not the binds that a [custom binder](./bind.md#mimetypes-and-body) it runs makes with the context. `Custom` reports nothing itself, so the binds of a custom binder it runs are reported. The binds a handler makes with the context it receives are not reported, so a handler may bind without running itself again. The callback receives the request's context and a `BindData`.

```go title="Signature"
func (h *Hooks) OnBind(handler ...OnBindHandler)
```

| Field | Type | Description |
| --- | --- | --- |
| `Out` | `any` | The value passed to the method. |
| `Source` | `string` | `fiber.BindSourceURI`, `BindSourceQuery`, `BindSourceHeader`, `BindSourceCookie` or `BindSourceBody`, and `BindSourceAll` for `All`. |
| `MediaType` | `string` | The media type that `JSON`, `XML`, `Form`, `CBOR` and `MsgPack` decode: `fiber.MIMEApplicationJSON`, `MIMEApplicationXML`, `MIMEApplicationForm`, `MIMEApplicationCBOR` and `MIMEApplicationMsgPack`. Empty for `Body`, which picks a decoder by the request's `Content-Type`, and for the other methods. |
| `AutoHandling` | `bool` | The bind answers its own `400`: [`WithAutoHandling`](./bind.md#withautohandling) is in effect when the method is called. |
| `AfterNext` | `bool` | `true` for a bind that runs after [`c.Next()`](./ctx.md#next) has returned, in the [`ErrorHandler`](../guide/error-handling.md), in a callback of another hook, or after a [timeout](../middleware/timeout.md) has answered the request. `c.Route()` then returns the last route the router matched, which may not be the route of the handler that binds. |

:::caution
The handlers run for every bind of every request, on the request's goroutine and so concurrently with other requests: keep them cheap and safe for concurrent use, and do not keep `Out` or the context after they return. Register them during setup. With none registered, a bind pays one atomic load. A handler registered while the app is serving runs for the binds that start after it.
:::

Register the hook on the app that serves the requests: the handlers of a mounted sub-app run with the context of the app it is mounted on, so their binds reach that app's `OnBind` handlers, not the sub-app's.

Fiber's own binds reach the handlers too: `Redirect().WithInput()` binds the form or the query into a map, the logger's `${reqHeaders}` tag binds the headers into a map, and [`openapi.Typed`](../middleware/openapi.md#typed-routes) binds its request through views, structs it builds for each source it reads, so `Out` is not always a type your code declares.

A handler's own binds run with the settings of the request's binder, the [`Bind`](./bind.md) that `c.Bind()` returns: with auto handling on, one that fails sets the response status to `400`, and the struct validator runs unless validation is skipped. Once switched, a setting stays for the rest of the request, so a handler should not switch one: the bind it was called for, and every later bind of the request, would run with its choice.

<Tabs>
<TabItem value="onbind-example" label="OnBind Example">

```go
package main

import (
    "fmt"

    "github.com/gofiber/fiber/v3"
)

type Order struct {
    ID int `json:"id"`
}

func main() {
    app := fiber.New()

    app.Hooks().OnBind(func(c fiber.Ctx, data fiber.BindData) {
        fmt.Printf("%s binds %T from %s\n", c.Route().Path, data.Out, data.Source)
    })

    app.Post("/orders", func(c fiber.Ctx) error {
        order := new(Order)
        if err := c.Bind().Body(order); err != nil {
            return err
        }
        return c.JSON(order)
    })

    app.Listen(":3000")
}

// Result for POST /orders:
// /orders binds *main.Order from body
```

</TabItem>
</Tabs>

## OnEncode

Runs each time [`JSON`](./ctx.md#json), [`XML`](./ctx.md#xml), [`CBOR`](./ctx.md#cbor) or [`MsgPack`](./ctx.md#msgpack) writes a value to the response of a request the app serves, including calls in middleware and in the error handler. The callback receives the request's context and an `EncodeData`.

It runs once per call, after the body and the `Content-Type` are written, so an encode that fails is not reported. `JSONP` does not run it, because its body is a script, and neither do the methods that send text, bytes, files or streams. A callback can answer the request itself: encoding with the context it receives does not trigger the hook again.

```go title="Signature"
func (h *Hooks) OnEncode(handler ...OnEncodeHandler)
```

| Field | Type | Description |
| --- | --- | --- |
| `Value` | `any` | The encoded value, as passed to the method. |
| `MediaType` | `string` | The `Content-Type` that was written with it, including parameters. |
| `Status` | `int` | The status of the response at that moment. It can still change if the handler sets a status after encoding, or if an error handler answers later. |

:::caution
Callbacks run for every encoded response, on the request's goroutine, so several can run at once. Keep them cheap and safe for concurrent use. Do not modify `Value`, and do not hold on to `Value`, `MediaType` or the context after the callback returns.

Register them during setup. A callback registered while the app is serving runs for encodes that finish after that. Without any, an encode costs one extra atomic load.
:::

Register the hook on the app that serves the requests, as with [`OnBind`](#onbind). The handlers of a mounted sub-app run with the context of the app it is mounted on.

<Tabs>
<TabItem value="onencode-example" label="OnEncode Example">

```go
package main

import (
    "fmt"

    "github.com/gofiber/fiber/v3"
)

type Order struct {
    ID int `json:"id"`
}

func main() {
    app := fiber.New()

    app.Hooks().OnEncode(func(c fiber.Ctx, data fiber.EncodeData) {
        fmt.Printf("%s answers %d with %T\n", c.Route().Path, data.Status, data.Value)
    })

    app.Post("/orders", func(c fiber.Ctx) error {
        return c.Status(fiber.StatusCreated).JSON(Order{ID: 1})
    })

    app.Listen(":3000")
}

// Result for POST /orders:
// /orders answers 201 with main.Order
```

</TabItem>
</Tabs>

## OnResponse

Runs once for each request that reaches the router, whether a route handler, a `Use` handler or the [`ErrorHandler`](../guide/error-handling.md) answers it. That includes requests for an unmatched path or method. The callback receives the request's context.

At that point the response is complete but not yet written, so the callback sees the final status, headers and body. A middleware cannot, because the `ErrorHandler` runs after every middleware has returned.

```go title="Signature"
func (h *Hooks) OnResponse(handler ...OnResponseHandler)
```

If the body is a stream, as with [`SendStream`](./ctx.md#sendstream) or the [`sse`](../middleware/sse.md) middleware, it has not been produced yet. Check `c.Response().IsBodyStream()` before you read the body. `c.Response().Body()` reads a stream to its end, and a stream of server-sent events may never end.

The hook does not run when the server refuses a request before routing it, for example because it is malformed or exceeds [`BodyLimit`](./fiber.md#bodylimit). It also does not run when a timeout has answered, as the [`timeout`](../middleware/timeout.md) middleware does, because the handler may still be writing the response. If [`c.End()`](./ctx.md#end) or [`c.Drop()`](./ctx.md#drop) ended the request, the hook runs after the response was written or the connection was closed.

:::caution
Callbacks run for every request, on the request's goroutine, so several can run at once. Keep them cheap and safe for concurrent use, and do not hold on to the context after they return. The [`recover`](../middleware/recover.md) middleware has already returned at that point, so a panic in a callback ends the program.

Register them during setup. Without any, a request costs one extra atomic load.
:::

Register the hook on the app that serves the requests, as with [`OnBind`](#onbind). [`c.Route()`](./ctx.md#route) returns the last route that matched. If a `Use` handler answered the request, that is the `Use` route, and [`c.Endpoint()`](./ctx.md#endpoint) still returns the endpoint the request was for.

<Tabs>
<TabItem value="onresponse-example" label="OnResponse Example">

```go
package main

import (
    "fmt"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Hooks().OnResponse(func(c fiber.Ctx) {
        fmt.Printf("%s %s: %d\n", c.Method(), c.Path(), c.Response().StatusCode())
    })

    app.Get("/orders/:id", func(c fiber.Ctx) error {
        return fiber.NewError(fiber.StatusNotFound, "no such order")
    })

    app.Listen(":3000")
}

// Result for GET /orders/7:
// GET /orders/7: 404
```

</TabItem>
</Tabs>

## OnRead

Runs each time a handler reads a value from the request by name, with [`Params`](./ctx.md#params), [`Query`](./ctx.md#query), [`Get`](./ctx.md#get), [`Cookies`](./ctx.md#cookies), [`FormValue`](./ctx.md#formvalue) or [`FormFile`](./ctx.md#formfile), or with the generic functions `fiber.Params`, `fiber.Query` and `fiber.GetReqHeader`. The callback receives the request's context and a `ReadData`. It runs once per call, before the value is read, so a value that the request does not have is reported too.

```go title="Signature"
func (h *Hooks) OnRead(handler ...OnReadHandler)
```

| Field | Type | Description |
| --- | --- | --- |
| `Type` | `reflect.Type` | The type the value is parsed into: `V` for the generic functions, `string` for the methods and `*multipart.FileHeader` for `FormFile`. |
| `Key` | `string` | The name that was asked for. It can point into the request's buffer, so copy it if you keep it. |
| `Source` | `string` | `fiber.BindSourceURI`, `BindSourceQuery`, `BindSourceHeader` or `BindSourceCookie`. It is `ReadSourceForm` for `FormValue`, which looks in the query string before the form, and `ReadSourceFile` for `FormFile`. |
| `Handler` | `int` | The handler that reads, as an index into the `Handlers` of [`c.Route()`](./ctx.md#route). |
| `AfterNext` | `bool` | `true` for a read after [`c.Next()`](./ctx.md#next) has returned, as in a logger, in the [`ErrorHandler`](../guide/error-handling.md), or in a callback of another hook. `c.Route()` and `Handler` then point to the handler that started last, which may not be the one that reads. |

The hook does not report:

- methods that return every value, such as `Queries` and `GetHeaders`, or that read one fixed header, such as `UserAgent`;
- [`c.Bind()`](./bind.md), which has its own hook, [`OnBind`](#onbind);
- the header extractors of the [`extractors`](../guide/extractors.md) package, which read the header directly;
- reads by Fiber itself, such as the `Referer` for a redirect (reads by its middleware are reported);
- reads by an `OnRead` callback with the context it receives, so a callback can read without triggering itself;
- reads after a [timeout](../middleware/timeout.md) has answered the request.

:::caution
Callbacks run for every read, on the goroutine that reads, so several can run at once. Keep them cheap and safe for concurrent use, and do not hold on to the context after they return. Register them during setup. Without any, a read costs one extra check.

With a callback registered, do not read from the context in a goroutine while the handler that started it calls `c.Next()`. That is a data race with the router, and the hook could report the wrong route. Read the values first and pass them to the goroutine. A goroutine that writes a stream may read from the context, but if two goroutines read at the same moment, one of the reads may go unreported.
:::

Register the hook on the app that serves the requests, as with [`OnBind`](#onbind).

<Tabs>
<TabItem value="onread-example" label="OnRead Example">

```go
package main

import (
    "fmt"

    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Hooks().OnRead(func(c fiber.Ctx, data fiber.ReadData) {
        if !data.AfterNext {
            fmt.Printf("%s reads %s %q as %s\n", c.Route().Path, data.Source, data.Key, data.Type)
        }
    })

    app.Get("/orders/:id", func(c fiber.Ctx) error {
        id := fiber.Params[int](c, "id")
        return c.SendString(fmt.Sprintf("order %d, %s", id, c.Query("view", "short")))
    })

    app.Listen(":3000")
}

// Result for GET /orders/7:
// /orders/:id reads uri "id" as int
// /orders/:id reads query "view" as string
```

</TabItem>
</Tabs>

## Errors returned by hooks

Hook handlers return an `error`, except those of `OnBind`, `OnEncode`, `OnResponse` and `OnRead`. What Fiber does with it depends on the hook:

| Hooks | When a handler returns an error |
| --- | --- |
| `OnRoute`, `OnName`, `OnGroup`, `OnGroupName`, `OnMount`, `OnListen` | Fiber panics with the error, so the route registration, the mount or the start fails loudly. |
| `OnPreStartupMessage`, `OnPostStartupMessage` | Fiber logs the error and skips the remaining hooks of that kind. The app keeps starting. |
| `OnPreShutdown`, `OnPostShutdown`, `OnFork` | Fiber logs the error and still runs the remaining hooks. |
| `OnBind`, `OnEncode`, `OnResponse`, `OnRead` | Does not apply. Their handlers return nothing, and the request carries on after them. |
