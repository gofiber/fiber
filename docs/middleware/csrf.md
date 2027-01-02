---
id: csrf
---

# CSRF

The CSRF middleware protects against [Cross-Site Request Forgery](https://en.wikipedia.org/wiki/Cross-site_request_forgery) attacks by validating tokens on unsafe HTTP methods such as POST, PUT, and DELETE. It responds with 403 Forbidden when validation fails. Safe methods (`GET`, `HEAD`, `OPTIONS`, `TRACE`, `QUERY`) are not validated; note that `QUERY` is classified as safe per RFC 10008, so do not perform state changes in `QUERY` handlers. For protection without tokens, see [Cross-Origin Protection Without Tokens](#cross-origin-protection-without-tokens).

## Table of Contents

- [Quick Start](#quick-start)
- [Best Practices & Production Requirements](#best-practices--production-requirements)
- [Configuration by Application Type](#configuration-by-application-type)
- [Recipes for Common Use Cases](#recipes-for-common-use-cases)
- [Using CSRF Tokens](#using-csrf-tokens)
- [Security Model](#security-model)
- [Token Extractors](#token-extractors)
- [Advanced Configuration](#advanced-configuration)
- [API Reference](#api-reference)
- [Config Properties](#config-properties)
- [Error Types](#error-types)
- [Constants](#constants)

## Quick Start

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"
    "github.com/gofiber/fiber/v3/middleware/csrf"
)

// Default config (development only)
app.Use(csrf.New())

// Production config
app.Use(csrf.New(csrf.Config{
    CookieName:        "__Host-csrf_",
    CookieSecure:      true,
    CookieHTTPOnly:    true,  // false for SPAs
    CookieSameSite:    "Lax",
    CookieSessionOnly: true,
    Extractor:         extractors.FromHeader("X-Csrf-Token"),
    Session:           sessionStore,
    // Redaction is enabled by default. Set DisableValueRedaction when you must expose tokens or storage keys in diagnostics.
    // DisableValueRedaction: true,
}))
```

## Best Practices & Production Requirements

:::danger Production Requirements

- `CookieSecure: true` (HTTPS only)
- `CookieSameSite: "Lax"` or `"Strict"`
- Use `Session` store for better security

:::

1. Always use HTTPS in production
2. Use sessions for authenticated applications
3. Set `CookieSecure: true` and appropriate SameSite values
4. Implement XSS protection alongside CSRF
5. Regenerate tokens after auth changes. With `Session`, the token is session data and `Regenerate()` keeps it, so delete it at login too: `csrf.HandlerFromContext(c).DeleteToken(c)`
6. Use the `__Host-` cookie prefix when possible

:::warning BREACH Protection
To mitigate BREACH attacks, serve your pages over HTTPS, disable HTTP compression, and implement rate limiting for requests. The CSRF token is sent as a header on every request, so if you include the token in a page that is vulnerable to BREACH, an attacker may be able to extract the token.
:::

## Configuration by Application Type

### Server-Side Rendered Apps

```go
app.Use(csrf.New(csrf.Config{
    CookieName:        "__Host-csrf_",
    CookieSecure:      true,
    CookieHTTPOnly:    true,        // Secure - blocks JavaScript
    CookieSameSite:    "Lax",
    CookieSessionOnly: true,
    Extractor:         extractors.FromForm("_csrf"),
    Session:           sessionStore,
}))
```

### Single Page Applications (SPAs)

```go
app.Use(csrf.New(csrf.Config{
    CookieName:        "__Host-csrf_",
    CookieSecure:      true,
    CookieHTTPOnly:    false,       // Required for JavaScript access to tokens
    CookieSameSite:    "Lax",
    CookieSessionOnly: true,
    Extractor:         extractors.FromHeader("X-Csrf-Token"),
    Session:           sessionStore,
}))
```

:::warning SPA Security Trade-off
SPAs require `CookieHTTPOnly: false` to access tokens via JavaScript. This slightly increases XSS risk but is necessary for SPA functionality.
:::

### Cross-Origin Protection Without Tokens

`csrf.NewCrossOriginProtection` is a separate, tokenless middleware. It rejects unsafe cross-origin browser requests by their [`Sec-Fetch-Site`](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Sec-Fetch-Site) and `Origin` headers, following Go's [`net/http.CrossOriginProtection`](https://pkg.go.dev/net/http#CrossOriginProtection). It sets no cookie, creates no token, and needs no storage or session, so the client has nothing to send back. `csrf.TokenFromContext` returns an empty string and `csrf.HandlerFromContext` returns `nil`, since this middleware creates neither.

```go
app.Use(csrf.NewCrossOriginProtection(csrf.CrossOriginConfig{
    TrustedOrigins: []string{"https://admin.example.com"},
    // Exempt a route that must accept cross-origin posts, such as an SSO callback
    Next: func(c fiber.Ctx) bool {
        return c.Path() == "/sso/callback"
    },
}))
```

A request is allowed when one of these holds:

1. The method is `GET`, `HEAD`, or `OPTIONS`.
2. `Sec-Fetch-Site` is `same-origin` or `none`.
3. `Sec-Fetch-Site` and `Origin` are both absent. Such a request is same-origin or does not come from a browser.
4. `Sec-Fetch-Site` is absent and the host of `Origin` equals the `Host` header.
5. `Origin` is listed in `TrustedOrigins`.

Every other request is passed to `ErrorHandler` with `ErrCrossOriginRequest`, which answers `403 Forbidden` by default. That includes `Sec-Fetch-Site: same-site`: a page on a sibling subdomain, such as `app.example.com` calling `api.example.com`, is cross-origin here, so list its origin in `TrustedOrigins`.

:::caution
Requests that carry neither header are allowed, so this middleware does not replace authentication or authorization. Do not perform state changes in `GET`, `HEAD`, or `OPTIONS` handlers.
:::

:::warning Trusted origins are trusted completely
With `csrf.New`, a request from a trusted origin still needs a valid token, though in the default double-submit mode a sibling subdomain can plant one in the cookie unless the cookie name carries the `__Host-` prefix. Here a match is the entire check. A wildcard such as `https://*.example.com` extends it to every subdomain, including one that serves user content or one an attacker takes over through a dangling DNS record. Prefer exact origins.
:::

Differences from `net/http.CrossOriginProtection`:

- `TrustedOrigins` takes the same values as in `csrf.Config`: entries are normalized (case, trailing slash, IPv6 spelling, Punycode for a host outside ASCII) but a default port is kept as written and matched exactly, subdomain wildcards are supported, and only `http` and `https` origins are accepted. An entry such as `capacitor://localhost` panics at startup.
- There is no `AddInsecureBypassPattern`. Use `Next` to exempt routes.
- A request that repeats the `Sec-Fetch-Site` header, or the `Origin` header where the decision depends on it, is denied.
- Rule 4 never applies to a request without a `Host`, or to an `Origin` without a host, such as `https://:443`.

Shared with `net/http`, but different from `csrf.New`:

- `TRACE` and `QUERY` are checked like any other unsafe method.
- `Sec-Fetch-Site` and `Origin` are compared as sent. Browsers send both in lower case, so `Same-Origin` or `https://EXAMPLE.com` is denied.
- Rule 4 compares hosts only. It ignores the scheme and does not fold default ports, so `Origin: http://example.com` passes on an HTTPS request to `example.com`. Current browsers send `Sec-Fetch-Site` on HTTPS requests and never get to rule 4 there; for older ones, enable HSTS, for example with the [Helmet](./helmet.md) middleware.
- Rule 4 reads the `Host` header as sent. `X-Forwarded-Host` is not consulted, even behind a trusted proxy. If your proxy rewrites `Host`, add your public origin to `TrustedOrigins`.
- The `Referer` header is not consulted.

## Recipes for Common Use Cases

- With sessions: [CSRF with Session Recipe](https://github.com/gofiber/recipes/tree/master/csrf-with-session), which uses the more secure Synchronizer Token pattern

## Using CSRF Tokens

### Server-Side Forms

```go
func formHandler(c fiber.Ctx) error {
    token := csrf.TokenFromContext(c)

    return c.SendString(fmt.Sprintf(`
        <form method="POST" action="/submit">
            <input type="hidden" name="_csrf" value="%s">
            <input type="text" name="message" required>
            <button type="submit">Submit</button>
        </form>
    `, token))
}
```

### Single Page Applications

```go
func apiHandler(c fiber.Ctx) error {
    token := csrf.TokenFromContext(c)

    return c.JSON(fiber.Map{
        "csrf_token": token,
        "data":       "your data",
    })
}
```

```javascript
// Get CSRF token from cookie
function getCsrfToken() {
    const value = `; ${document.cookie}`;
    const parts = value.split(`; __Host-csrf_=`);
    if (parts.length === 2) return parts.pop().split(';').shift();
}

// Use with fetch API
async function makeRequest(url, data) {
    const csrfToken = getCsrfToken();

    const response = await fetch(url, {
        method: 'POST',
        headers: {
            'Content-Type': 'application/json',
            'X-Csrf-Token': csrfToken
        },
        body: JSON.stringify(data)
    });

    if (!response.ok) {
        throw new Error(`HTTP ${response.status}: ${response.statusText}`);
    }

    return response.json();
}
```

## Security Model

The middleware uses defense in depth against CSRF attacks. The primary defense is token-based validation, which operates in one of two modes depending on your configuration, and a mandatory secondary check on the request's origin supplements it. This section describes `csrf.New`; `csrf.NewCrossOriginProtection` validates neither tokens nor the `Referer` header, see [Cross-Origin Protection Without Tokens](#cross-origin-protection-without-tokens).

### Fetch Metadata Guardrails

- For unsafe methods, the middleware inspects the [`Sec-Fetch-Site`](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Sec-Fetch-Site) header when present. If the header value (compared case-insensitively, ignoring surrounding spaces) is not one of "same-origin", "none", "same-site", or "cross-site", the request is rejected with `ErrFetchSiteInvalid`. If the header is valid or absent, the request proceeds to the standard origin and token validation checks.

### 1. Token Validation Patterns

#### Double Submit Cookie (Default Mode)

This is the default pattern, used when a `Session` store is **not** configured. It is a "semi-stateless" approach; while it doesn't tie tokens to a specific user session, the server still maintains a record of all validly issued tokens.

- How it works:
  1. On a user's first visit (or a safe request like `GET`), the middleware generates a unique token.
  2. This token is sent to the client in a `Set-Cookie` header.
  3. The server also stores this token (in memory by default or in the configured `Storage`). It confirms the token is server-generated and still valid, but it is not tied to a specific user.
  4. For subsequent unsafe requests (e.g., `POST`, `PUT`), the client must read the token from the cookie and echo it in a different location, such as the `X-Csrf-Token` header.

- Validation: the middleware checks that the token from the header/form exactly matches the token from the cookie, that the token exists in the server-side storage, and that it has not expired.
- Why it is secure: attackers on a malicious domain cannot read the victim's cookie to forge a matching header. They also cannot invent a token because it wouldn't exist in the server's storage registry.

#### Synchronizer Token (Session-Based Mode)

This is a more secure, stateful pattern that is enabled automatically when you provide a `Session` store in the configuration.

- How it works:
  1. A unique token is generated and stored directly within the user's session data on the server.
  2. The token is also sent to the client as a cookie.
  3. For unsafe requests, the client sends the token back in a header or form field.

- Validation: the middleware validates in two steps:
  1. It first performs the standard Double Submit Cookie check: the token from the header/form must exactly match the token from the cookie. This check is fast, and skipping it would gain little.
  2. It then validates that this token exists and is valid within the user's server-side session. This is the authoritative check that ties the token to the authenticated user.

- Why it is more secure: tying the token to the server-side session provides the strongest CSRF protection, as the token is then guaranteed to have been generated for the specific user. While browsers automatically send the required cookie, custom API clients must remember to include the cookie with their requests for validation to succeed.

- Several session middleware: the token is kept in the session of the middleware of the store you give as `Session`, whichever other session middleware runs. When that store has no middleware in the request, the token goes to the innermost session middleware, the last to run, unless that one has a `Codec`, whose sessions cannot hold it (see below).

- No session store with a codec: the token is kept under a key that is not a string, which a store with a `Codec` does not hold, so `csrf.New` panics when `Session` is such a store. A session middleware with a `Codec` cannot hold it either: when the store you give as `Session` has no middleware in the request and the innermost one has a `Codec`, `csrf` keeps no token, refuses unsafe requests and logs a warning once. Give `Session` a store without a `Codec` and run its middleware in front of `csrf`, or use `Storage`.

```go
// Enable the more secure Synchronizer Token pattern
app.Use(csrf.New(csrf.Config{
    Session: sessionStore, // Providing a session store activates this mode
}))
```

### 2. Origin & Referer Validation

As a second layer of defense, the middleware checks the origin of every unsafe request before it looks at the token.

- If the request has an `Origin` header other than `null`, its scheme and host **must** match the scheme and host of the request or be explicitly allowed in the `TrustedOrigins` list. Default ports are treated as equal only in the comparison with the request (`example.com` and `example.com:443` match on HTTPS). An IPv6 host matches in any spelling, in the comparison with the request and in `TrustedOrigins` alike: `http://[::1]:3000` matches `Host: [0:0:0:0:0:0:0:1]:3000` and the entry `http://[0:0:0:0:0:0:0:1]:3000`. A host outside ASCII in an entry is converted to the Punycode form browsers send, so `https://münchen.example` trusts `Origin: https://xn--mnchen-3ya.example`. Apart from that a `TrustedOrigins` entry is matched as written: `https://a.example` does not match `Origin: https://a.example:443`, and `https://a.example:443` does not match an `Origin` without the port. Browsers send `Origin` without a default port, so write entries without one. This applies to HTTP and HTTPS requests alike.
- If `Origin` is absent or `null` and the connection is HTTPS, the `Referer` header takes its place: it **must** be present and match in the same way. It may be missing only if `Sec-Fetch-Site` is `same-origin`, which a browser sends only for a request of your own pages: a form on a page with `Referrer-Policy: no-referrer`, the default of the [Helmet](./helmet.md) middleware, has no other sign of where it comes from. Over plain HTTP, a request with no `Origin` (or `Origin: null`) has nothing to compare and goes on to token validation.
- An `Origin` or `Referer` without a host, such as `https://:443`, never matches the request, as such a URI is invalid ([RFC 9110 §4.2.2](https://www.rfc-editor.org/rfc/rfc9110#section-4.2.2)).
- A repeated `Origin` or `Sec-Fetch-Site` header, and a repeated `Referer` header when it is consulted, is rejected instead of being resolved to one of its lines.
- The scheme and host of the request come from `c.Scheme()` and `c.Host()`. Behind a reverse proxy, `X-Forwarded-Proto` and `X-Forwarded-Host` are used only for requests from a proxy that `TrustProxy` and `TrustProxyConfig` trust.
- This check is performed *in addition* to token validation and provides strong protection because these headers are reliably set by browsers and cannot be programmatically controlled by an attacker from a malicious site.

## Token Extractors

This middleware uses the shared `extractors` package for token extraction. For full details on extractor types, chaining, security, and advanced usage, see the [Extractors Guide](../guide/extractors).

Extractor source constants (such as `SourceHeader`, `SourceForm`, etc.) are defined in the shared extractors package, not in the CSRF middleware itself. Refer to the Extractors Guide for their definitions and usage.

### CSRF-Specific Extractor Notes

For CSRF protection, prefer secure extraction methods:

- Headers (`extractors.FromHeader("X-Csrf-Token")`): most secure, not logged in URLs
- Form data (`extractors.FromForm("_csrf")`): secure for form submissions. It also accepts a value in the query string (see [Extractor Behavior](../guide/extractors#extractor-behavior)), so submit the token in the form body
- Avoid URL parameters: query/param extractors expose tokens in logs and browser history

:::note What about cookies?
Cookies are generally not a secure source for CSRF tokens. The middleware panics if you configure an extractor that reads from a cookie with the same name as your CSRF cookie: the extracted token would always match the cookie value, which defeats CSRF protection entirely and lets any CSRF attack succeed.

In rare cases, you may securely extract a CSRF token from a cookie if:

- You read from a different cookie (not the CSRF cookie itself)
- You use multiple cookies for custom validation
- You implement custom logic across different cookie sources

If you do this, set the extractor's `Source` to `SourceCookie` and use a cookie name that differs from your CSRF cookie. The middleware accepts a different cookie and panics only when an extractor with `Source` set to `SourceCookie` has a `Key` equal to the CSRF cookie name. A name that differs only in letter case is accepted too, with a logged warning.

Cookie-based extraction is strongly discouraged: it is easy to misconfigure and creates security risks. Prefer extracting tokens from headers or form fields. See the [Extractors Guide](../guide/extractors#security-considerations) for more details.
:::

### Route-Specific Configuration

You can configure different extraction methods for different routes:

```go
// API routes - header extraction for AJAX/fetch requests
api := app.Group("/api")
api.Use(csrf.New(csrf.Config{
    Extractor: extractors.FromHeader("X-Csrf-Token"),
}))

// Form routes - form field extraction for traditional forms
forms := app.Group("/forms")
forms.Use(csrf.New(csrf.Config{
    Extractor: extractors.FromForm("_csrf"),
}))
```

### Custom CSRF Extractors

For specialized CSRF token extraction needs, you can create custom extractors. See the [Extractors Guide](../guide/extractors#custom-extraction-logic) for advanced patterns and security notes.

:::danger Never Extract from Cookies
Never create custom extractors that read from cookies using the same `CookieName` as your CSRF configuration. The extracted token would then always match the cookie value, which defeats CSRF protection completely and lets any CSRF attack succeed.

```go
// ❌ NEVER DO THIS - Completely defeats CSRF protection
badExtractor := extractors.Extractor{
    Extract: func(c fiber.Ctx) (string, error) {
        return c.Cookies("csrf_"), nil  // Always passes validation!
    },
    Source: extractors.SourceCustom,
    Key:    "csrf_",
}

// ✅ DO THIS - Extract from different source than cookie
app.Use(csrf.New(csrf.Config{
    CookieName: "csrf_",
    Extractor: extractors.FromHeader("X-Csrf-Token"), // Header vs cookie comparison
}))
```

The middleware uses the Double Submit Cookie pattern: it compares the extracted token against the cookie value. If you configure an extractor that reads from the same cookie, the middleware panics, because the two would always match and provide no CSRF protection.

The panic is based on the extractor's declared `Source` and `Key`, so it only catches an extractor with `Source` set to `extractors.SourceCookie` and `Key` equal to the CSRF cookie name, such as `extractors.FromCookie("csrf_")`, also when it is nested in a `Chain`. The middleware cannot look inside a custom `Extract` function, so `badExtractor` above is accepted without a panic and offers no protection.
:::

#### Bearer Token Embedding & Custom Extractors

You can create advanced extractors for use cases like JWT embedding or JSON body parsing. See the [Extractors Guide](../guide/extractors#custom-extraction-logic) for secure implementation patterns and more examples.

### Fallback Extraction

For applications that need to support both AJAX and form submissions:

```go
// Try header first (AJAX), fall back to form (traditional forms)
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.Chain(
        extractors.FromHeader("X-Csrf-Token"),
        extractors.FromForm("_csrf"),
    ),
}))
```

:::warning
Chaining extractors increases complexity. Use only when you need to support multiple client types. See the [Extractors Guide](../guide/extractors#chain-ordering-strategy) for details and security notes.
:::

## Advanced Configuration

### Trusted Origins

```go
app.Use(csrf.New(csrf.Config{
    TrustedOrigins: []string{
        "https://trusted.example.com",
        "https://*.example.com", // Wildcard subdomains: every one of them is trusted
    },
    // A trusted subdomain can set a cookie for example.com, and with it the
    // token it then submits. The __Host- prefix makes browsers refuse that
    // cookie from a subdomain; it needs CookieSecure
    CookieName:   "__Host-csrf_",
    CookieSecure: true,
}))
```

### Custom Error Handler

```go
app.Use(csrf.New(csrf.Config{
    ErrorHandler: func(c fiber.Ctx, err error) error {
        accepts := c.Accepts("html", "json")
        path := c.Path()
        if accepts == "json" || strings.HasPrefix(path, "/api/") {
            return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
                "error": "Forbidden",
            })
        }
        return c.Status(fiber.StatusForbidden).Render("error", fiber.Map{
            "Title": "Forbidden",
            "Status": fiber.StatusForbidden,
        }, "layouts/main")
    },
}))
```

### Custom Storage/Database

You can use any storage from our [storage](https://github.com/gofiber/storage/) package.

```go
storage := sqlite3.New() // From github.com/gofiber/storage/sqlite3/v2
app.Use(csrf.New(csrf.Config{
    Storage: storage,
}))
```

### Token Management

```go
// Delete token (e.g., on logout)
handler := csrf.HandlerFromContext(c)
if handler != nil {
    if err := handler.DeleteToken(c); err != nil {
        // handle error, e.g. log it
    }
}

// With session middleware
// Destroying the session will also remove the CSRF token if using session-based CSRF.
if s := session.FromContext(c); s != nil {
    if err := s.Destroy(); err != nil {
        // handle error, e.g. log it
    }
}
```

## API Reference

```go
// Create middleware
func New(config ...csrf.Config) fiber.Handler

// Create tokenless middleware
func NewCrossOriginProtection(config ...csrf.CrossOriginConfig) fiber.Handler

// Get token from context
func TokenFromContext(ctx any) string

// Get handler from context
func HandlerFromContext(ctx any) *csrf.Handler

// Delete token
func (h *csrf.Handler) DeleteToken(c fiber.Ctx) error
```

With `Session`, `DeleteToken` also removes the token of a request without the CSRF cookie, such as one that ends a login through a link in an e-mail. Without it, the cookie names the token, and such a request gets the result of the `ErrorHandler` for `ErrTokenNotFound`.

`TokenFromContext` and `HandlerFromContext` accept a `fiber.CustomCtx`, `fiber.Ctx`, a `*fasthttp.RequestCtx`, or a `context.Context`.

## Config Properties

| Property          | Type                               | Description                                                                                                                   | Default                      |
|:------------------|:-----------------------------------|:------------------------------------------------------------------------------------------------------------------------------|:-----------------------------|
| Next              | `func(fiber.Ctx) bool`             | Skip middleware when returns true                                                                                             | `nil`                        |
| CookieName        | `string`                           | CSRF cookie name. An invalid name panics at startup                                                                           | `"csrf_"`                    |
| CookieDomain      | `string`                           | CSRF cookie domain, without a port. An invalid domain panics at startup                                                       | `""`                         |
| CookiePath        | `string`                           | CSRF cookie path. An invalid path panics at startup                                                                           | `""`                         |
| CookieSecure      | `bool`                             | HTTPS only cookie (**required for production**)                                                                               | `false`                      |
| CookieHTTPOnly    | `bool`                             | Prevent JavaScript access (**use `false` for SPAs**)                                                                          | `false`                      |
| CookieSameSite    | `string`                           | SameSite attribute (**use "Lax" or "Strict"**). Any value but `Disabled`, `Lax`, `Strict` or `None` panics at startup         | `"Lax"`                      |
| CookieSessionOnly | `bool`                             | Session-only cookie (expires on browser close)                                                                                | `false`                      |
| IdleTimeout       | `time.Duration`                    | Token expiration time, counted from its last use. In session mode, a token is renewed only once less than half of it is left, so there it stays valid for at least half of `IdleTimeout` and at most `IdleTimeout` after its last use (set twice the idle window you want), and the cookie expires with it. The token is stored in the session at once and on its own: a request that leaves the session alone takes back nothing that another request stored meanwhile, and requests that run at the same time are given the same token. | `30 * time.Minute`           |
| KeyGenerator      | `func() string`                    | Token generation function                                                                                                     | `utils.SecureToken`               |
| ErrorHandler      | `fiber.ErrorHandler`               | Custom error handler. It also receives a failure to load or save the token, from `Storage` or the `Session` store. A session that cannot be loaded behind the session middleware goes to the `ErrorHandler` of the session middleware | `defaultErrorHandler`        |
| Extractor         | `extractors.Extractor`             | Token extraction method with metadata                                                                                         | `extractors.FromHeader("X-Csrf-Token")` |
| DisableValueRedaction | `bool`                         | Disables redaction of tokens and storage keys in logs and error messages. | `false`                      |
| Session           | `*session.Store`                   | Session store (**recommended for production**). It must not have a `Codec`: `csrf.New` panics for one that has                 | `nil`                        |
| Storage           | `fiber.Storage`                    | Token storage (ignored if Session is set). A token is stored under `csrf:<token>`, so the storage can be shared with other middleware. Tokens stored by an earlier version are not found after the upgrade: the next safe request gets a new token, and the old entries expire on their own. | In-memory store              |
| TrustedOrigins    | `[]string`                         | Trusted origins for cross-origin requests. Entries must be `http` or `https` origins without a path, such as `https://app.example.com`. `https://*.example.com` matches subdomains at any depth, but not `example.com` itself. An entry is matched as written, so a default port (`https://app.example.com:443`) matches only an `Origin` that carries it. An invalid entry panics at startup. | `[]`                         |
| SingleUseToken    | `bool`                             | Generate new token after each use. When the used token cannot be removed from the `Storage` or `Session`, the request goes to `ErrorHandler` and the handler does not run. Of concurrent requests with the same token, one `csrf` handler lets only one through; several handlers or app instances that share a `Storage` do not see each other's requests in progress. | `false`                      |

### Default Config

```go
var ConfigDefault = Config{
    CookieName:            "csrf_",
    CookieSameSite:        "Lax",
    IdleTimeout:           30 * time.Minute,
    KeyGenerator:          utils.SecureToken,
    ErrorHandler:          defaultErrorHandler, // returns fiber.ErrForbidden
    Extractor:             extractors.FromHeader(HeaderName),
    DisableValueRedaction: false,
}
```

When you pass a `Config`, empty or zero values for `CookieName`, `CookieSameSite`, `IdleTimeout`, `KeyGenerator`, `ErrorHandler`, and `Extractor` are replaced with these defaults.

### CrossOriginConfig Properties

| Property       | Type                   | Description                                          | Default               |
|:---------------|:-----------------------|:-----------------------------------------------------|:----------------------|
| Next           | `func(fiber.Ctx) bool` | Skip middleware when returns true                    | `nil`                 |
| ErrorHandler   | `fiber.ErrorHandler`   | Custom error handler                                 | `defaultErrorHandler` |
| TrustedOrigins | `[]string`             | Origins allowed to send unsafe cross-origin requests | `[]`                  |

## Error Types

```go
var (
    ErrTokenNotFound    = errors.New("csrf: token not found")
    ErrTokenInvalid     = errors.New("csrf: token invalid")
    ErrFetchSiteInvalid = errors.New("csrf: sec-fetch-site header invalid")
    ErrRefererNotFound  = errors.New("csrf: referer header missing")
    ErrRefererInvalid   = errors.New("csrf: referer header invalid")
    ErrRefererNoMatch   = errors.New("csrf: referer does not match host or trusted origins")
    ErrOriginInvalid    = errors.New("csrf: origin header invalid")
    ErrOriginNoMatch    = errors.New("csrf: origin does not match host or trusted origins")
)

// Returned by NewCrossOriginProtection
var ErrCrossOriginRequest = errors.New("csrf: cross-origin request denied")
```

## Constants

```go
const (
    HeaderName = "X-Csrf-Token"
)
```

## Request Context Cancellation

Calls to `Storage` and lookups in `Session` receive a context with the cancellation and deadline of `c.Context()` and the Fiber values. If the request context ends while a storage call runs, a context-aware storage can return the context error; `csrf` answers through the `ErrorHandler` (403 with the default handler) and does not run the handler. A request whose context was already canceled when `csrf` starts can fail the same way when the storage honors context; storage that ignores context keeps the full request behavior.

`csrf` waits for these storage calls even when the request context ends: deleting a token, writing to the `Session` and, with `SingleUseToken`, storing the token that renews or replaces a valid one. A write that is cut short can still reach the storage later, and bring back a used token, or a session after a logout. If the context ends during such a call, the handler does not run, and the `ErrorHandler` answers with the new cookie set.
