---
id: fiberlint
title: 🔎 Fiberlint
description: >-
  Find request data that is kept after the handler has returned,
  with a static analyzer that runs under go vet.
sidebar_position: 13
---

Fiber reuses the context and the request buffers as soon as a handler returns. A string from `c.Query`, a byte slice from `c.Body` or the `fiber.Ctx` itself is only valid within the handler; see [Zero Allocation](../intro.md#zero-allocation). A value that is kept changes later, far away from the code that kept it, and neither the tests nor the race detector tend to notice.

`fiberlint` finds these mistakes before the code runs. It is a `go vet` tool with one analyzer, `requestlife`, which follows request data through your code and reports where it leaves the handler without a copy.

## Install and run

```bash
go install github.com/gofiber/fiber/v3/cmd/fiberlint@latest
go vet -vettool=$(which fiberlint) ./...
```

Running under `go vet` uses the build cache, so only the packages that changed are checked again. The command also runs on its own, and `-json` prints the reports with their related notes for other tools:

```bash
fiberlint ./...
fiberlint -json ./...
```

Each report names the place where the value leaves the handler, and a related note names the call that produced the value:

```text
handler.go:21:11: request data from Ctx.Query escapes the handler: stored in package-level variable "last"
handler.go:20:14:     request data from Ctx.Query is only valid within the handler; copy it to keep it
```

## What it reports

| Category | The value reaches | Example |
| --- | --- | --- |
| `global` | a package-level variable, by assignment, map update or channel send | `last = c.Query("q")` |
| `captured` | a variable declared outside the handler, or the receiver of a method value that is passed to Fiber as a handler | `app.Get("/", func(c fiber.Ctx) error { seen = c.Path(); return nil })` |
| `goroutine` | a goroutine that the handler does not wait for | `go audit(c.IP())` |
| `deferred` | a callback that runs after the handler, such as the one of `SendStreamWriter`, or a timer that nothing can stop | `time.AfterFunc(time.Minute, func() { log(id) })` |
| `retained` | a function of yours that does one of the above with its argument | `cache.Put(c.Params("id"))` |

The analyzer knows which methods of `fiber.Ctx`, `fiber.Req`, `fiber.Res` and `c.Bind()` return or fill values that point into the request, follows the fasthttp objects behind `c.Request()`, `c.Response()` and `c.RequestCtx()`, and treats a custom context that embeds a Fiber context the same way. It follows a value through your own functions and the functions of the modules you import, and through helpers that return a part of their input, such as `strings.TrimSpace` or `utils.Trim`.

It also knows the order of your code. A variable is reported for what it holds at the place where it is used, and the fields of a struct are told apart:

```go
func handler(c fiber.Ctx) error {
    user := User{ID: utils.CopyString(c.Params("id")), Name: c.Query("name")}

    lastID = user.ID      // fine: this field is a copy
    lastName = user.Name  // reported: this field is the query string

    user.Name = strings.Clone(user.Name)
    go audit(user)        // fine: no field holds request data now
    return nil
}
```

```go
var tenants []string

func handler(c fiber.Ctx) error {
    tenant := strings.ToLower(c.Get("X-Tenant"))

    tenants = append(tenants, tenant)                    // reported: tenant may still be the header
    tenants = append(tenants, utils.CopyString(tenant))  // fine: a copy

    go func() { audit(tenant) }()                        // reported: nothing waits for the goroutine
    return nil
}

func waiting(c fiber.Ctx) error {
    body := c.Body()

    var wg sync.WaitGroup
    wg.Add(1)
    go func() { defer wg.Done(); index(body) }()         // fine: the handler waits
    wg.Wait()
    return nil
}
```

## What it does not report

Every report is meant to be a real mistake, so the analyzer only reports what it can prove and stays silent otherwise:

- A value that was copied, with `utils.CopyString`, `utils.CopyBytes`, `strings.Clone`, `bytes.Clone`, a `string(b)` or `[]byte(s)` conversion, or by building a new string from it.
- A value passed to code the analyzer cannot follow: a function value, a method of an interface, or a function of the standard library that it does not know. It does not guess what that code keeps.
- A goroutine or a timer that the handler waits for, with a `Wait` call, a channel receive or a `select` that blocks, after the `go` statement or in a deferred function. Any such wait counts: the analyzer does not check that it is the wait for that goroutine.
- A context in a function that calls `c.Abandon()` or `c.ScheduleReclaim()`. The context stays valid then; strings and byte slices from the request are still reported. A helper that gets the context from such a function does not know about the call, so start the goroutine in the function that abandons the context.
- Values that live as long as the application or the connection, such as `c.App()`, `c.Route()`, `c.Locals()` and `c.Context()`.

Two things are less exact than the rest. The elements of a slice, an array or a map are not told apart, so one element with request data marks them all. And a struct that is copied as a whole has one source: the report is right, but its note may name the call that filled another field.

A clean run is therefore not a proof that nothing is kept. It means that none of the common, provable mistakes are in the code.

## Immutable applications

With [`Immutable`](../api/fiber.md#immutable) set, the getters of the context return copies. Tell the analyzer so:

```bash
go vet -vettool=$(which fiberlint) -requestlife.immutable ./...
```

The values that [`c.Bind()`](../api/bind.md) writes into a struct, the fasthttp objects and the context itself are still reported, because `Immutable` does not cover them.

## Silencing a report

A comment at the end of the reported line, or on a line of its own above the statement, silences a report. The reason is required, and a comment that silences nothing is reported itself, so it does not outlive the code it was written for:

```go
//fiberlint:ignore requestlife: the worker is joined in Shutdown
go worker.handle(c.Body())
```

With `-requestlife.immutable` a comment that silences nothing is accepted, because the same code may be checked with and without the flag.

## In CI

```yaml
- name: Fiberlint
  run: |
    go install github.com/gofiber/fiber/v3/cmd/fiberlint@latest
    go vet -vettool="$(go env GOPATH)/bin/fiberlint" ./...
```

The analyzer is also exported as `requestlife.Analyzer` from `github.com/gofiber/fiber/v3/analyzer/requestlife`, for a driver of your own that is built on `golang.org/x/tools/go/analysis`.
