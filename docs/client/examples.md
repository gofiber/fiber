---
id: examples
title: 🍳 Examples
description: >-
  Client usage examples.
sidebar_position: 5
---

import Tabs from '@theme/Tabs';
import TabItem from '@theme/TabItem';

## Basic Auth

Clients send credentials via the `Authorization` header, while the server
stores hashed passwords as shown in the middleware example.

<Tabs>
<TabItem value="client" label="Client">

```go
package main

import (
    "encoding/base64"
    "fmt"

    "github.com/gofiber/fiber/v3/client"
)

func main() {
    cc := client.New()

    out := base64.StdEncoding.EncodeToString([]byte("john:doe"))
    resp, err := cc.Get("http://localhost:3000", client.Config{
        Header: map[string]string{
            "Authorization": "Basic " + out,
        },
    })
    if err != nil {
        panic(err)
    }

    fmt.Print(string(resp.Body()))
}
```

</TabItem>
<TabItem value="server" label="Server">

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/basicauth"
)

func main() {
    app := fiber.New()
    app.Use(
        basicauth.New(basicauth.Config{
            Users: map[string]string{
                // "doe" hashed using SHA-256
                "john": "{SHA256}eZ75KhGvkY4/t0HfQpNPO1aO0tk6wd908bjUGieTKm8=",
            },
        }),
    )

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    app.Listen(":3000")
}
```

</TabItem>
</Tabs>

## TLS

<Tabs>
<TabItem value="client" label="Client">

```go
package main

import (
    "crypto/tls"
    "crypto/x509"
    "fmt"
    "os"

    "github.com/gofiber/fiber/v3/client"
)

func main() {
    cc := client.New()

    certPool, err := x509.SystemCertPool()
    if err != nil {
        panic(err)
    }

    cert, err := os.ReadFile("ssl.cert")
    if err != nil {
        panic(err)
    }

    certPool.AppendCertsFromPEM(cert)
    cc.SetTLSConfig(&tls.Config{
        RootCAs: certPool,
    })

    resp, err := cc.Get("https://localhost:3000")
    if err != nil {
        panic(err)
    }

    fmt.Print(string(resp.Body()))
}
```

</TabItem>
<TabItem value="server" label="Server">

```go
package main

import (
    "github.com/gofiber/fiber/v3"
)

func main() {
    app := fiber.New()

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    err := app.Listen(":3000", fiber.ListenConfig{
        CertFile:    "ssl.cert",
        CertKeyFile: "ssl.key",
    })
    if err != nil {
        panic(err)
    }
}
```

</TabItem>
</Tabs>

## Reusing fasthttp transports

The Fiber client can wrap existing `fasthttp` clients so that you can reuse
connection pools, custom dialers, or load-balancing logic that is already tuned
for your infrastructure.

### HostClient

```go
package main

import (
    "log"
    "time"

    "github.com/gofiber/fiber/v3/client"
    "github.com/valyala/fasthttp"
)

func main() {
    hc := &fasthttp.HostClient{
        Addr:                "api.internal:443",
        IsTLS:               true,
        MaxConnDuration:     30 * time.Second,
        MaxIdleConnDuration: 10 * time.Second,
        // fasthttp sets no timeouts and no body size limit by default
        ReadTimeout:         5 * time.Second,
        WriteTimeout:        5 * time.Second,
        MaxResponseBodySize: 10 << 20, // 10 MiB
    }

    cc := client.NewWithHostClient(hc)

    resp, err := cc.Get("https://api.internal:443/status")
    if err != nil {
        log.Fatal(err)
    }

    log.Printf("status=%d body=%q", resp.StatusCode(), resp.Body())
}
```

### LBClient

```go
package main

import (
    "log"
    "time"

    "github.com/gofiber/fiber/v3/client"
    "github.com/valyala/fasthttp"
)

func main() {
    lb := &fasthttp.LBClient{
        Timeout: 2 * time.Second,
        Clients: []fasthttp.BalancingClient{
            &fasthttp.HostClient{Addr: "edge-1.internal:8080"},
            &fasthttp.HostClient{Addr: "edge-2.internal:8080"},
        },
    }

    cc := client.NewWithLBClient(lb)
    // fasthttp leaves the body size unlimited; this sets it on every host client
    cc.SetMaxResponseBodySize(10 << 20) // 10 MiB

    // Per-request overrides such as redirects, retries, TLS, and proxy dialers
    // are shared across every host client managed by the load balancer.
    resp, err := cc.Get("http://service.internal/api")
    if err != nil {
        log.Fatal(err)
    }

    log.Printf("status=%d body=%q", resp.StatusCode(), resp.Body())
}
```

## Cookie jar

The client can store and reuse cookies between requests by attaching a cookie jar.

The jar follows RFC 6265 for storage and retrieval:

- A `Set-Cookie` without a `Path` attribute is scoped to the **directory** of
  the request that set it, not to the whole host. A cookie set by a response to
  `/api/login` defaults to `Path=/api` and is not sent to `/`. Send an explicit
  `Path=/` to scope it host-wide.
- A cookie path is compared with the path of a request as `fasthttp` reads
  that path, percent-decoded, and a `Path` attribute that holds an escape is
  read the same way: a cookie set with `Path=/%C3%BCber` is sent to
  `/%C3%BCber/team`
  ([RFC 6265, Section 5.1.4](https://www.rfc-editor.org/rfc/rfc6265#section-5.1.4)
  matches the two as they were sent). An escaped slash reads as a slash there,
  in the attribute as in the path of a request. `CookieJar.Get` returns the
  path decoded. An attribute whose escapes decode to `;`, a CR or an LF, which
  the path of a cookie cannot hold, is kept as written instead, so its cookie
  is not sent to the path it names.
- Cookies are identified by the triple (name, domain, path), so the same name
  can be stored at several paths at once. When more than one applies to a
  request, the one with the longest path wins.
- A `Domain=` attribute is honored only inside the registrable domain of the
  host that answered (its public suffix plus one label), and a `Domain=` cookie
  is sent only to hosts of that registrable domain. `execute-api.us-east-1.amazonaws.com`
  is a public suffix and `amazonaws.com` above it is not, so a host below the
  suffix cannot set a cookie for `amazonaws.com`, and a cookie that
  `amazonaws.com` sets for itself is not sent to such a host.
- A response that did not come over `https` can be forged by anyone on the
  network path, so the jar holds it to the rules RFC 6265bis adds for one. It
  cannot set a `Secure` cookie, and it cannot set a cookie that would overlay a
  `Secure` cookie the jar holds: one of the same name whose domain matches in
  either direction and whose path covers the new cookie's path. Such a response
  can therefore not replace a `Secure` cookie, shadow it from a longer path or
  from a parent domain, or delete it. The scheme is the one of the request that
  was answered, after any redirect. A cookie without `Secure` that overlays
  nothing is stored as before.
- A cookie whose name starts with `__Secure-` is stored only when it is
  `Secure`, and one whose name starts with `__Host-` only when it is `Secure`
  and sent with `Path=/` and no `Domain`. With the rule above, a plain-HTTP
  response can set neither, and a `__Host-` cookie comes only from the host it
  is sent back to, never from a sibling subdomain. The prefixes are matched
  without regard to case. A cookie without a prefix has no such protection:
  `other.example.com` can set one for `example.com`, and so can a plain-HTTP
  response while the jar holds no `Secure` cookie of that name. Have the server
  use a `__Host-` name, and give each service a jar of its own where that
  matters.
- These two rules apply to the cookies a response sets. `Set`, `SetByHost`,
  `SetKeyValue` and `SetKeyValueBytes` store what the application hands them.
- Storage is bounded: at most 1024 storage keys, and at most 64 cookies per
  key. A host-only cookie and a `Domain=` cookie are stored under different
  keys, so a single host can occupy more than one. When a key is full the jar
  drops expired entries first, then the least recently written, so a session
  cookie the server re-sends on each response is not evicted by a flood of
  one-off cookies. When the jar is out of keys it drops expired entries first,
  then the key least recently written, with all of its cookies. A plain-HTTP
  response drops no `Secure` cookie either way: in a full key it drops the
  least recently written cookie without `Secure`, which is its own when the key
  holds no other, and in a full jar the least recently written key without a
  `Secure` cookie, so that its cookie for a new key is not stored when every
  key holds one. A single request carries at most 64 cookies, the most specific
  first, so a host cannot inflate the `Cookie` header by spreading cookies
  across the `Domain=` keys of its parent labels. The part of a cookie that
  comes from the URL has a bound as well, whether a response or one of the
  setters stores it: a cookie without a usable `Path` is not stored when the
  directory it would be scoped to is longer than 1024 bytes, and no cookie is
  stored when the host is. Comparing a plain-HTTP response with the `Secure`
  cookies is bounded too: once it took more comparisons than four full jars
  hold cookies, its remaining `Set-Cookie` lines are ignored.
- Cookies are attached once per request, before any redirect is followed, so a
  redirect chain carries the cookies selected for the original URL. A hop to an
  unrelated host drops them, but a hop to a subdomain keeps them. This matches
  `net/http`, which permits `Cookie` from `foo.com` to `sub.foo.com`. That is
  wider than the jar's own rule: a cookie set without a `Domain=` attribute is
  host-only and the jar would not send it to `sub.foo.com`, yet a redirect
  there carries it. This only arises once redirects are being followed, which
  is not the default: leave `MaxRedirects` unset (or set it to `0`, via
  `Request.SetMaxRedirects` or `Config{MaxRedirects: 0}`) and issue each hop
  yourself, so the jar decides for each one. A header of your own that must not
  follow a redirect to another host, such as `X-Api-Key`, can be named with
  [SetRedirectSensitiveHeaders](./rest.md#setredirectsensitiveheaders). A
  cookie that a redirect of the chain sets or expires goes by the jar instead,
  as the next item describes.
- The `Set-Cookie` of a redirect is stored as that of any other response
  ([RFC 6265, Section 3](https://www.rfc-editor.org/rfc/rfc6265#section-3)),
  for the host, path and scheme of the hop that sent it, also when the chain
  fails on that redirect. The hops after it go by the jar for the cookies it
  names, so a login that answers `302` with the session cookie reaches the page
  it redirects to with that cookie: a cookie a redirect sets is added to the
  `Cookie` header, in place of one of the same name, on every later hop the jar
  sends it to, and a cookie a redirect expires is removed. Such a cookie goes
  where the jar sends it and nowhere else, unlike the cookies attached before
  the first hop: a host-only cookie that a subdomain sets on the way is not
  carried back to its parent, and a host other than the original one is sent
  the cookies it set itself. A cookie set with `SetCookie` or a `Cookie` header,
  on the request or the client, stays on every hop that still carries it, as on
  the first one, and no redirect replaces or expires it there; once a hop to
  another host has dropped it, the jar decides under its name as well. A cookie
  the server is to rotate or clear within the chain belongs in the jar, set with
  `CookieJar.Set`. Under every other name the chain carries what the
  request started with, as described above. A chain follows at most 256 cookie
  names this way. A redirect that sets or expires a cookie under a name past
  those changes the jar alone: the hops that remain carry what the request
  carried under that name, so a new cookie is not sent on them, and a cookie
  the request carried keeps its value, even once expired, unless the limit
  below drops it. A hop carries at most 64 cookies of the jar, as the first
  request does: past that, it keeps those the jar sends to it, the most
  specific first. The cookies set with `SetCookie` or a `Cookie` header, on the
  request or the client, are kept and not counted, and a client with a final
  request hook, which can set cookies that cannot be told from the jar's, drops
  none.

### Request

```go
func main() {
    jar := client.AcquireCookieJar()
    defer client.ReleaseCookieJar(jar)

    cc := client.New()
    cc.SetCookieJar(jar)

    jar.SetKeyValueBytes("httpbin.org", []byte("john"), []byte("doe"))

    resp, err := cc.Get("https://httpbin.org/cookies")
    if err != nil {
        panic(err)
    }

    fmt.Println(string(resp.Body()))
}
```

<details>
<summary>Click here to see the result</summary>

```json
{
  "cookies": {
    "john": "doe"
  }
}
```

</details>

### Response

Read cookies set by the server directly from the jar.

```go
func main() {
    jar := client.AcquireCookieJar()
    defer client.ReleaseCookieJar(jar)

    cc := client.New()
    cc.SetCookieJar(jar)

    _, err := cc.Get("https://httpbin.org/cookies/set/john/doe")
    if err != nil {
        panic(err)
    }

    uri := fasthttp.AcquireURI()
    defer fasthttp.ReleaseURI(uri)

    uri.SetHost("httpbin.org")
    uri.SetPath("/cookies")
    fmt.Println(jar.Get(uri))
}
```

<details>
<summary>Click here to see the result</summary>

```plaintext
[john=doe; path=/]
```

</details>

### Response (follow-up request)

```go
func main() {
    jar := client.AcquireCookieJar()
    defer client.ReleaseCookieJar(jar)

    cc := client.New()
    cc.SetCookieJar(jar)

    _, err := cc.Get("https://httpbin.org/cookies/set/john/doe")
    if err != nil {
        panic(err)
    }

    resp, err := cc.Get("https://httpbin.org/cookies")
    if err != nil {
        panic(err)
    }

    fmt.Println(resp.String())
}
```

<details>
<summary>Click here to see the result</summary>

```json
{
  "cookies": {
    "john": "doe"
  }
}
```

</details>
