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

Runs when a shutdown begins, before the server stops accepting connections. It runs once per shutdown, whether `Shutdown`, `ShutdownWithTimeout`, `ShutdownWithContext` or a `GracefulContext` started it.

```go title="Signature"
func (h *Hooks) OnPreShutdown(handler ...OnPreShutdownHandler)
```

## OnPostShutdown

Runs once the shutdown has finished, even when it failed, and exactly once per shutdown. The callback receives the error the shutdown returned: `nil` after a clean shutdown, or for example `context.DeadlineExceeded` when the timeout expired while connections were still active.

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
| `AfterNext` | `bool` | Set for a bind after [`c.Next()`](./ctx.md#next) returned, for one of the [`ErrorHandler`](../guide/error-handling.md) or of a handler of another hook, and for one after a [timeout](../middleware/timeout.md) answered the request. `c.Route()` is then the route matched last, and not the one of the handler that binds. |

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

Runs each time [`JSON`](./ctx.md#json), [`XML`](./ctx.md#xml), [`CBOR`](./ctx.md#cbor) or [`MsgPack`](./ctx.md#msgpack) writes a value to the response of a request the app serves, also from an error handler. It runs once per call, after the value is encoded and the body and `Content-Type` are written, so an encode that fails is not reported. `JSONP`, whose body is a script, and the methods that send text, bytes, files or streams do not run it. What a handler encodes with the context it receives is not reported, so a handler may answer without running itself again. The callback receives the request's context and an `EncodeData`.

```go title="Signature"
func (h *Hooks) OnEncode(handler ...OnEncodeHandler)
```

| Field | Type | Description |
| --- | --- | --- |
| `Value` | `any` | The value that was encoded, as passed to the method. |
| `MediaType` | `string` | The `Content-Type` written with it, parameters included. |
| `Status` | `int` | The status of the response at that moment. A handler that sets the status after it encodes, or an error handler that answers later, can still change it. |

:::caution
The handlers run for every encoded response, on the request's goroutine and so concurrently with other requests: keep them cheap and safe for concurrent use, and do not change `Value`, or keep it, `MediaType` or the context after they return. Register them during setup. With none registered, an encode pays one atomic load. A handler registered while the app is serving runs for the encodes that end after it.
:::

Register the hook on the app that serves the requests, as for [`OnBind`](#onbind): the handlers of a mounted sub-app run with the context of the app it is mounted on.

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

Runs once for each request that reached the router, however it was answered: by a handler, a `Use` handler, or the [`ErrorHandler`](../guide/error-handling.md) for an error, an unmatched path or another method. It runs when the response is complete and before it is written, so a handler sees the final status, headers and body, which no middleware does, as the `ErrorHandler` runs after them. The callback receives the request's context.

```go title="Signature"
func (h *Hooks) OnResponse(handler ...OnResponseHandler)
```

A body that is a stream, such as that of [`SendStream`](./ctx.md#sendstream) or the [`sse`](../middleware/sse.md) middleware, has not been produced yet. Look at `c.Response().IsBodyStream()` before you read the body: `c.Response().Body()` reads the stream to its end, which one of server-sent events may never reach.

The hook does not run for a request the server refuses before it is routed, such as a malformed one or one over [`BodyLimit`](./fiber.md#bodylimit), nor for one a timeout answered, as the [`timeout`](../middleware/timeout.md) middleware does, since its handler may still be writing the response. For a request that [`c.End()`](./ctx.md#end) or [`c.Drop()`](./ctx.md#drop) ended, it runs after the response was written or the connection closed.

:::caution
The handlers run for every request, on the request's goroutine and so concurrently with other requests: keep them cheap and safe for concurrent use, and do not keep the context after they return. They run after the [`recover`](../middleware/recover.md) middleware, so a panic in one ends the program. Register them during setup. With none registered, a request pays one atomic load.
:::

Register the hook on the app that serves the requests, as for [`OnBind`](#onbind). [`c.Route()`](./ctx.md#route) is the route matched last: the `Use` route for a request a `Use` handler answered, whose endpoint [`c.Endpoint()`](./ctx.md#endpoint) still names.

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

Runs each time a value is read from a request by its name: with [`Params`](./ctx.md#params), [`Query`](./ctx.md#query), [`Get`](./ctx.md#get), [`Cookies`](./ctx.md#cookies), [`FormValue`](./ctx.md#formvalue) and [`FormFile`](./ctx.md#formfile), and with the generic functions `fiber.Params`, `fiber.Query` and `fiber.GetReqHeader`. It runs once per call, before the value is read, so a value the request does not have is reported too. The callback receives the request's context and a `ReadData`.

```go title="Signature"
func (h *Hooks) OnRead(handler ...OnReadHandler)
```

| Field | Type | Description |
| --- | --- | --- |
| `Type` | `reflect.Type` | The type the value is parsed into: `V` for the generic functions, `string` for the methods and `*multipart.FileHeader` for `FormFile`. |
| `Key` | `string` | The name, as the reader gave it. Copy it to keep it: it can point into the buffer of the request. |
| `Source` | `string` | `fiber.BindSourceURI`, `BindSourceQuery`, `BindSourceHeader` or `BindSourceCookie`, `ReadSourceForm` for `FormValue`, which looks in the query string first and then in the form, or `ReadSourceFile` for `FormFile`. |
| `Handler` | `int` | The index of the reader among the `Handlers` of [`c.Route()`](./ctx.md#route). |
| `AfterNext` | `bool` | Set for a read after [`c.Next()`](./ctx.md#next) returned, as in a logger, and for one of the [`ErrorHandler`](../guide/error-handling.md) or of a handler of another hook. `c.Route()` and `Handler` then tell which handler was started last, and not the one that reads. |

Not reported are:

- the methods that return every value, such as `Queries` and `GetHeaders`, those for one header, such as `UserAgent`, and [`c.Bind()`](./bind.md), which has [`OnBind`](#onbind);
- the header extractors of the [`extractors`](../guide/extractors.md) package, which read the header themselves;
- what Fiber reads itself, such as the `Referer` for a redirect; what its middleware read is reported;
- what a handler of the hook reads with the context it receives, so it may read without running itself again;
- what is read after a [timeout](../middleware/timeout.md) answered the request.

:::caution
The handlers run for every read, on the goroutine of the reader and so concurrently with other requests: keep them cheap and safe for concurrent use, and do not keep the context after they return. Register them during setup. With none registered, a read pays for one check.

With a handler registered, no goroutine may read from the context while the handler that started it calls `c.Next()`: the hook would tell the wrong route, in a data race with the router. Read the values first and pass them to the goroutine. A goroutine that writes a stream may read, but of two reads at the same time one may not be reported.
:::

Register the hook on the app that serves the requests, as for [`OnBind`](#onbind).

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

Every hook handler but those of `OnBind`, `OnEncode`, `OnResponse` and `OnRead` returns an `error`. What Fiber does with it depends on the hook:

| Hooks | When a handler returns an error |
| --- | --- |
| `OnRoute`, `OnName`, `OnGroup`, `OnGroupName`, `OnMount`, `OnListen` | Fiber panics with the error, so the route registration, the mount or the start fails loudly. |
| `OnPreStartupMessage`, `OnPostStartupMessage` | Fiber logs the error and skips the remaining hooks of that kind. The app keeps starting. |
| `OnPreShutdown`, `OnPostShutdown`, `OnFork` | Fiber logs the error and still runs the remaining hooks. |
| `OnBind`, `OnEncode`, `OnResponse`, `OnRead` | Does not apply: their handlers return nothing, and the bind, the read or the response goes on after them. |
