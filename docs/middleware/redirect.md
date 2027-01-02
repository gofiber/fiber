---
id: redirect
---

# Redirect

Redirect middleware maps old URLs to new ones using simple rules. A `RuleList`
is tried in the order you write it and the first match wins; the deprecated
`Rules` map has no order of its own and is ranked by a heuristic.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/redirect"
)

func main() {
    app := fiber.New()

    app.Use(redirect.New(redirect.Config{
      RuleList: []redirect.Rule{
        {From: "/old", To: "/new"},
        {From: "/old/*", To: "/new/$1"},
      },
      StatusCode: fiber.StatusMovedPermanently,
    }))

    app.Get("/new", func(c fiber.Ctx) error {
      return c.SendString("Hello, World!")
    })
    app.Get("/new/*", func(c fiber.Ctx) error {
      return c.SendString("Wildcard: " + c.Params("*"))
    })

    app.Listen(":3000")
}
```

## Test

```bash
curl http://localhost:3000/old
curl http://localhost:3000/old/hello
```

## Config

| Property   | Type                | Description                               | Default                |
|:-----------|:--------------------|:------------------------------------------|:-----------------------|
| Next       | `func(fiber.Ctx) bool` | Skip when function returns true.          | nil                    |
| RuleList   | `[]Rule`              | Rules tried in order, first match wins; `$1`, `$2` insert wildcard captures. | nil |
| Rules      | `map[string]string`   | **Deprecated.** Use `RuleList`. A map has no order, so precedence is decided by a heuristic. | nil |
| StatusCode | `int`                 | HTTP code for redirects.                  | 302 Temporary Redirect |

A `Rule` is a pattern and a target:

```go
type Rule struct {
    From string // the path pattern, where "*" matches a run of any bytes but a newline
    To   string // the target, where "$1", "$2" stand for what the asterisks captured
}
```

`From` reaches the compiled pattern as a regular expression, so the other regexp
metacharacters keep their meaning: `/a.b` also matches `/aXb`, and `/faq?` also
matches `/fa`. Only `*` is a documented placeholder; write a rule out of path
text and `*` and it behaves as it reads. A `From` that is not a valid regular
expression, such as `/old(`, makes `New` panic. A rule matches the whole path,
letter case included: `/old` answers `/old`, but not `/OLD`, `/old/x` or `/very/old`.

In `To`, `$10` is the tenth capture in a rule with ten or more captures, which counts every group of the regular expression and not only the asterisks; in a rule with fewer it reads as `$1` followed by `0`.

Setting both `RuleList` and `Rules` panics: the two disagree about what decides
precedence, so there is no sensible way to honor them together.

## Rule order

Rules are tried in the order you write them and the first one whose `From`
matches answers, exactly as [routes](../guide/routing.md) are matched. Nothing
reorders a `RuleList`. Put the specific rules before the catch-alls:

```go
RuleList: []redirect.Rule{
    {From: "/api/users", To: "/v2/users"},  // checked first
    {From: "/api/*", To: "/v2/$1"},         // takes everything else
}
```

Written the other way round, `/api/*` answers `/api/users` too and the second
rule never fires. For lists of 100 rules or fewer, Fiber logs a warning at startup naming any rule
an earlier one shadows outright, so a dead rule tells you rather than going
quiet.

The deprecated `Rules` map has no order of its own, so Fiber sorts it: most path
text pinned before the first `*` or other regular-expression character wins,
then most path text overall, then fewest asterisks, then the key itself. That
covers rules written with path text and `*`. Rules relying on
regular-expression syntax beyond `*` may order differently. Use `RuleList`,
where the order is yours.

## How captures are placed

The values a rule captures come from the request path, so a `$N` may stand in
the path, the query or the fragment of a target, but never in its authority. A
value keeps the percent-escapes of the request path:
`{From: "/old/*", To: "/new/$1"}` redirects `/old/a%3Fb` to `/new/a%3Fb`.
A byte the client should have escaped is percent-encoded, so that the `Location`
stays a URI reference ([RFC 9110 §10.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-10.2.2)):
`/old/100%` is redirected to `/new/100%25` and `/old/a|b` to `/new/a%7Cb`.
In the query of a target a capture's `&`, `=`, `+` and `;` are escaped, so it stays
one value there: `{From: "/old/*", To: "/find?q=$1"}` redirects `/old/c++` to
`/find?q=c%2B%2B` and `/old/a&b=c` to `/find?q=a%26b%3Dc`.

**A target with no scheme and no authority**, `{From: "/api/*", To: "/$1"}`,
always redirects within this application. The composed location is read the way
a browser reads it, then held to this origin: a leading run of slashes collapses
to one, and a capture that turned the location into an absolute URL is rooted as
a path. Without that, `/api//evil.com` would send `Location: //evil.com`, which
the browser follows to evil.com. A relative location whose first segment holds a
colon gets a `./` in front, as [RFC 3986 §4.2](https://www.rfc-editor.org/rfc/rfc3986#section-4.2)
requires: `{From: "/r/*", To: "$1"}` redirects `/r/10:30` to `./10:30`.

**A target naming its own authority**, `{From: "/ext/*", To: "https://cdn.example.com/$1"}`,
redirects wherever it says. A `$N` after the authority may hold anything,
including slashes; it can only add to the path.

**A capture never climbs out of the target's path.** The router resolves the `.`
and `..` segments of the request before a rule sees it, but a composed location
can spell new ones: `{From: "/@*", To: "/users/$1"}` against `/@../admin`. A
location holding more dot segments than the target itself is not used, and the
next rule is tried. `%2e` counts as a dot there, and a backslash, `%2f` and `%5c`
as a slash, and parameters after a `;`, which servlet containers drop, do not hide
a segment: `..;x` counts as `..`.

**With [`UnescapePath`](../api/fiber.md#config) a capture is percent-encoded
again.** The router has decoded the path a rule reads, so what a `$N` stands for
is data, and data is escaped when a URL is built from it
([RFC 3986 §2.4](https://www.rfc-editor.org/rfc/rfc3986#section-2.4)).
`/old/a%3Fb` is redirected to `/new/a%3Fb` and `/old/100%25` to `/new/100%25`, as
they are without `UnescapePath`: a decoded `?` would start a query, and a bare
`%` leaves no URL at all. Each segment is escaped as `url.PathEscape` escapes
one, and a decoded `/` stays the separator it is for the router. In the query of
a target `&`, `=` and `+` are escaped as well, so a capture is one value and
cannot add a parameter: `{From: "/old/*", To: "/find?q=$1"}` redirects
`/old/a%26b` to `/find?q=a%26b`. The decoded path no longer tells how the client
spelled a reserved character, so `!'()*,;` are escaped even where the client
sent them as they are.

**A target naming a scheme but no authority**, `{From: "/m/*", To: "myapp:$1"}`,
also leaves this application, so the rooting above does not apply to it. A
capture there may not open an authority of its own: a value that writes the
`//` starting one is refused for that request.

:::caution

**A `$N` inside the authority is refused.** Fiber logs a warning and the rule never
fires, so `"https://$1.cdn.example.com/"`, `"https://cdn.example.com:$1"` and
`"https://$1"` all do nothing. That covers the host, the port and any userinfo.
Whether a value is safe in there depends on percent-decoding, IDNA mapping,
numeric labels read as IPv4 addresses, IPv6 brackets and userinfo, and each of
those was a way to move the host somewhere the author did not write. Write the
authority in full and capture only what follows it.

If you need per-tenant destinations, pick the host in a handler and use
`c.Redirect()`, where the value is yours to validate.

:::

## What the location carries

The request's query string is appended to every `Location` as it was received,
so `/old?a=1;b=2` redirects to `/new?a=1;b=2`, and a query the target already
carries is merged rather than replaced. Only the bytes a URI does not allow in
a query are percent-encoded, so that the `Location` stays a URI reference
([RFC 9110 §10.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-10.2.2)): a
`%` that starts no escape, as in `/old?x=100%`, which redirects to
`/new?x=100%25`, and bytes such as `|`, `\`, `{`, `[` or `]`. Only when a handler
ahead of the middleware changed the arguments through
`c.RequestCtx().QueryArgs()` is it the changed arguments, as fasthttp serializes
them, which is how the [proxy](./proxy.md) forwards a query; reading them, as
`c.Query()` does, changes nothing. A trailing slash on the request path is
trimmed before matching, so `/old/` is answered by the rule for `/old`.

## Default Config

```go
var ConfigDefault = Config{
    StatusCode: fiber.StatusFound,
}
```
