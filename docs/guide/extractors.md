---
id: extractors
title: 🔬 Extractors
description: Learn how to use extractors in Fiber middleware
sidebar_position: 7
toc_max_heading_level: 4
---

The extractors package provides shared value extraction utilities for Fiber middleware packages.

## Overview

The `github.com/gofiber/fiber/v3/extractors` module provides standardized value extraction utilities for Fiber's middleware. Middleware packages import and use the extractors directly instead of each carrying its own implementation, so all extractors share the same behavior and security practices, and a change to the extraction logic is made in one place. The shared extraction functions are optimized to reduce overhead.

## What Are Extractors?

Extractors are utilities that middleware uses to get values from different parts of HTTP requests:

- Headers: `Authorization`, `X-API-Key`, custom headers
- Cookies: session cookies, authentication tokens
- Query parameters: URL parameters like `?token=abc123`
- Form data: form fields of a url-encoded or multipart body (`FromForm` also checks the query string, see [Extractor Behavior](#extractor-behavior))
- URL parameters: route parameters like `/users/:id`

### Available Extractors

- `FromAuthHeader(authScheme string)`: Extract from Authorization header with optional scheme
- `FromCookie(key string)`: Extract from HTTP cookies
- `FromParam(param string)`: Extract from URL path parameters
- `FromForm(param string)`: Extract from form data
- `FromHeader(header string)`: Extract from custom HTTP headers
- `FromQuery(param string)`: Extract from URL query parameters
- `FromCustom(key string, fn func(fiber.Ctx) (string, error))`: Define custom extraction logic with metadata
- `Chain(extractors ...Extractor)`: Chain multiple extractors with fallback logic
- `Resolve(e Extractor, c fiber.Ctx) (Result, error)`: Return the value and which extractor supplied it: `Result.Value`, `Result.Key`, `Result.Source` (preferred for security decisions on chains)
- `Extractor.Walk(fn func(Extractor) bool)`: Visit this extractor and every nested chained extractor, depth first and in chain order, stopping early when `fn` returns false
- `Extractor.Contains(pred func(Extractor) bool)`: Check whether this extractor, or any nested chained extractor, matches a predicate

### Sources and Errors

Each extractor declares where it reads from in its `Source` field and which name it reads in `Key`:

| Extractor        | `Source`                                    | `Key`                                                                                     |
| ---------------- | ------------------------------------------- | ----------------------------------------------------------------------------------------- |
| `FromHeader`     | `SourceHeader` (the zero value of `Source`) | The header name                                                                           |
| `FromAuthHeader` | `SourceAuthHeader`                          | `Authorization`; the scheme you pass is kept in `AuthScheme`                              |
| `FromCookie`     | `SourceCookie`                              | The cookie name                                                                           |
| `FromParam`      | `SourceParam`                               | The route parameter name                                                                  |
| `FromForm`       | `SourceForm`                                | The form field name                                                                       |
| `FromQuery`      | `SourceQuery`                               | The query parameter name                                                                  |
| `FromCustom`     | `SourceCustom`                              | The `key` you pass                                                                        |
| `Chain`          | That of the first child                     | That of the first child (`SourceCustom` and an empty `Key` for a chain without children) |

An extractor fails with `ErrNotFound` when its value is missing or empty, and a chain that re-enters itself fails with `ErrChainCycle`. A custom `Extract` function may return any other error. A chain moves on to the next child after an error and returns the last error if no child succeeds.

### Extractor Behavior

An empty value counts as missing for every extractor. A few more details matter when the value is a credential:

- **`FromHeader`** matches the header name case-insensitively, also when `DisableHeaderNormalizing` is on. A header sent on several lines is joined into one value, with a comma and a space between the lines (RFC 9110 Section 5.3), so a repeated token does not equal the token that was issued.
- **`FromAuthHeader`** returns `ErrNotFound` when the request carries more than one `Authorization` line, however each one is spelled, because the credential would be ambiguous. The accepted format is described under [Standards Compliance](#standards-compliance).
- **`FromParam`** returns the parameter percent-decoded exactly once, whatever the [`UnescapePath`](../api/fiber.md#unescapepath) setting is: a literal `%20` sent as `%2520` comes back as `%20`. With `UnescapePath` off, a value that cannot be decoded returns `ErrNotFound`; with it on, the router has already decoded the path, so a malformed escape such as `100%` comes back as sent. `Ctx.Params` returns the raw value when `UnescapePath` is off.
- **`FromForm`** reads through [`Ctx.FormValue`](../api/ctx.md#formvalue), which looks in the query string first, then in the url-encoded body, then in the multipart fields. A value in the URL therefore satisfies `FromForm`, and `Resolve` still reports `SourceForm` for it. Do not rely on `FromForm` alone to keep a value out of URLs.

### Extractor Structure

Each `Extractor` contains the fields below (order matches the Go struct). Prefer **keyed** composite literals when constructing `Extractor` values. Source-aware extraction is provided by the package function `Resolve`. It is **not** a field on `Extractor`, so existing unkeyed literals keep compiling.

```go
type Extractor struct {
    Extract    func(fiber.Ctx) (string, error) // Extraction callback
    Key        string                          // Parameter/header name
    AuthScheme string                          // Auth scheme (FromAuthHeader)
    Chain      []Extractor                     // Chained extractors (introspection copy)
    Source     Source                          // Declared/static source metadata
}
```

`Resolve` reports provenance as a `Result`, which carries metadata only:

```go
type Result struct {
    Value    string // The extracted value
    Key      string // The parameter/header/cookie name the winning extractor read
    Source   Source // The kind of source the winning extractor read from
    Resolved bool   // Whether Key and Source name the extractor that actually produced Value
}
```

`Resolved` is false when a chain's own `Extract` answered without any child being
observed to win. `Key` and `Source` are then the chain's declared metadata (its
first child) and say nothing about where the value came from, so a security
decision, such as writing a value back to where it was read from, must refuse
rather than trust them.

### Source-Aware Extraction

`Extractor.Source` is **declared/static metadata**, not an authoritative origin signal by itself:

- For a chain, static `Source` is the **first** child.
- `SourceHeader` is the zero value of `Source`. A legacy `Extract`-only callback that omits `Source` therefore reports `SourceHeader` via `Resolve`.
- Error paths may return static or last-child source metadata even when no value was supplied. Use the returned source for security decisions **only when `err == nil`**, and only when that source metadata is known to be accurate for your extractor.

When middleware needs to know which extractor actually produced the value, for example to apply a stricter policy or to write the value back to where it came from, call the package function `Resolve`:

```go
tokenExtractor := extractors.Chain(
    extractors.FromHeader("X-API-Key"),
    extractors.FromQuery("api_key"),
)

res, err := extractors.Resolve(tokenExtractor, c)
if err != nil {
    return err
}
// res.Value is the extracted value.
// res.Source is SourceHeader or SourceQuery depending on which child won — do
// not assume tokenExtractor.Source (always SourceHeader for this chain).
// res.Key is the header or query parameter name that child read.
if res.Source == extractors.SourceQuery {
    // A secret sent in the URL is already in proxy logs and browser history:
    // reject it rather than accept it with extra logging
    return fiber.ErrUnauthorized
}
```

`Resolve` always uses the public `Extract` callback when set (so leaf and chain-level `Extract` overrides for validation/normalization are honored). For a built-in `Chain`, that single `Extract` pass records the winning child and `Resolve` reads the capture; children are not extracted a second time. If `Extract` is fully replaced without delegating to the original (no capture), the declared static metadata is returned rather than re-walking `Chain` children. Leaves return `Extract`'s result with the static metadata. There is no second callback field to clear or re-point.

When `Extract` is `nil`, `Resolve` walks the extractor's own `Chain` instead, nested chains included. An extractor with neither returns `ErrNotFound`.

### Chain Behavior

The `Chain` function creates extractors that try multiple sources in order:

- Returns the first successful extraction (non-empty value with no error)
- If all extractors fail, returns the last error encountered or `ErrNotFound`
- Skips children with a `nil` `Extract` (and zero-value trailing children)
- Detects recursive chain re-entry and returns `ErrChainCycle` (shared across `Extract` and `Resolve`)
- Preserves `Source` and `Key` from the first extractor for static metadata (not `AuthScheme`)
- On success with `Resolved` true, `Resolve` reports the winning child's `Key` and `Source` at runtime
- On failure, the returned source is fallback metadata only; do not treat it as the origin of an extracted value
- Exposes a defensive copy of children via the `Chain` field for introspection; mutating that slice does not change which children `Extract` runs
- An empty `Chain()` always fails with `ErrNotFound`

### Chain Introspection

Use `Contains` to inspect an extractor tree with a predicate:

```go
chain := extractors.Chain(
    extractors.FromHeader("X-CSRF-Token"),
    extractors.FromCookie("CSRF"),
)

hasCSRFCookie := chain.Contains(func(e extractors.Extractor) bool {
    return e.Source == extractors.SourceCookie && e.Key == "CSRF"
})
```

`Walk` visits every extractor in the tree, depth first and in chain order, starting with the extractor itself. Prefer `Walk` and `Contains` to ranging over the `Chain` field, which lists only direct children and judges a nested chain by its declared metadata (its first child) instead of by what is inside it. A chain is visited too, so skip entries with a non-empty `Chain` when you are looking for the extractors that actually read a value:

```go
var cookies []extractors.Extractor
chain.Walk(func(e extractors.Extractor) bool {
    if len(e.Chain) == 0 && e.Source == extractors.SourceCookie {
        cookies = append(cookies, e)
    }
    return true // keep walking; return false to stop early
})
```

## Why Middleware Uses Extractors

Middleware needs to extract values from requests for authentication, authorization, and other purposes. Extractors give every middleware package the same extraction logic, try further sources when the first one doesn't have the value, and record where a value came from. That record matters for security decisions, because different sources have different security implications.

## Usage Examples

### Basic Usage

`keyauth.New` requires a `Validator` and panics at startup without one. The `keyauth` snippets in this guide use this validator:

```go
import (
    "crypto/sha256"
    "crypto/subtle"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/keyauth"
)

var apiKey = "correct-horse-battery-staple"

func validateAPIKey(c fiber.Ctx, key string) (bool, error) {
    // Hash both values so the comparison takes the same time whatever their length
    hashedAPIKey := sha256.Sum256([]byte(apiKey))
    hashedKey := sha256.Sum256([]byte(key))

    if subtle.ConstantTimeCompare(hashedAPIKey[:], hashedKey[:]) == 1 {
        return true, nil
    }
    return false, keyauth.ErrMissingOrMalformedAPIKey
}
```

```go
// KeyAuth middleware extracts key from header
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromHeader("Middleware-Key"),
    Validator: validateAPIKey,
}))
```

### Fallback Chains

```go
// Try multiple sources in order. Leave the query string out of a chain that
// carries a credential: see Leaky URLs below
tokenExtractor := extractors.Chain(
    extractors.FromHeader("Middleware-Key"),  // Try header first
    extractors.FromCookie("middleware_key"),  // Then cookie
)

app.Use(keyauth.New(keyauth.Config{
    Extractor: tokenExtractor,
    Validator: validateAPIKey,
}))
```

## Configuring Middleware That Uses Extractors

### Authentication Middleware

```go
// KeyAuth middleware (default: FromAuthHeader)
app.Use(keyauth.New(keyauth.Config{
    // Default extracts from Authorization header
    // Extractor: extractors.FromAuthHeader("Bearer"),
    Validator: validateAPIKey,
}))

// Custom header extraction
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromHeader("X-API-Key"),
    Validator: validateAPIKey,
}))

// Multiple sources with secure fallback
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.Chain(
        extractors.FromAuthHeader("Bearer"),  // Secure first
        extractors.FromHeader("X-API-Key"),   // Then custom header
    ),
    Validator: validateAPIKey,
}))
```

### Session Middleware

```go
// Session middleware (default: FromCookie)
app.Use(session.New(session.Config{
    // Default extracts from session_id cookie
    // Extractor: extractors.FromCookie("session_id"),
}))

// Custom cookie name
app.Use(session.New(session.Config{
    Extractor: extractors.FromCookie("my_session"),
}))
```

### CSRF Middleware

```go
// CSRF middleware (default: FromHeader)
app.Use(csrf.New(csrf.Config{
    // Default extracts from X-CSRF-Token header
    // Extractor: extractors.FromHeader("X-CSRF-Token"),
}))

// Form-based CSRF (less secure, use only if needed)
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.Chain(
        extractors.FromHeader("X-CSRF-Token"), // Secure first
        extractors.FromForm("_csrf"),          // Form fallback
    ),
}))
```

## Security Considerations

### Source Characteristics

Different extraction sources have different security properties and use cases:

#### Headers (Generally Preferred)

The Authorization header is the standard place for authentication tokens and is widely supported. Custom headers are application-specific and less likely to be logged by default. Without HTTPS, headers can be intercepted, and proxies may strip them.

#### Cookies (Good for Sessions)

Session cookies are designed for secure client-side storage, but they require proper `Secure`, `HttpOnly`, and `SameSite` flags. They suit session management and remember-me tokens.

#### Query Parameters (Use Sparingly)

Query parameters are convenient for simple APIs and debugging, but they are always visible in URLs, logged by servers and proxies, and stored in browser history. Keep them for non-sensitive parameters and public identifiers.

#### Form Data (Context Dependent)

POST bodies suit form submissions and API requests, and work best for user-generated content and file uploads. Keep sensitive data out of query strings, make sure request bodies aren't logged, and use the correct content type. `FromForm` also accepts the field from the query string, so a value in the URL satisfies it, and the query string wins when both carry the field.

### Security Best Practices

1. Use HTTPS to protect extracted values in transit
2. Validate and sanitize extracted values
3. Avoid logging sensitive values from any source
4. Match the source to your security requirements
5. Verify that extraction works in your environment
6. Watch for extraction failures or unusual patterns

### Chain Ordering Strategy

When using multiple sources, order them by your security preferences:

```go
// Example: Prefer headers, fall back to cookies
extractors.Chain(
    extractors.FromAuthHeader("Bearer"),    // Standard auth
    extractors.FromCookie("auth_token"),    // Secure storage
)
```

Which source is best depends on your use case, security requirements, and application architecture. A chain accepts a value from whichever of its sources has one, so a credential chain is only as safe as its weakest source: a query string fallback puts the credential in the URL whenever a client uses it (see [Leaky URLs](#leaky-urls)).

### Common Security Issues

#### Leaky URLs

```go
// ❌ DON'T: API keys in URLs (visible in logs, history, bookmarks)
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromQuery("api_key"), // PROBLEMATIC
    Validator: validateAPIKey,
}))

// ✅ DO: API keys in headers (not visible in URLs)
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromHeader("X-API-Key"), // BETTER
    Validator: validateAPIKey,
}))
```

#### Session Tokens in Query Parameters

```go
// ❌ DON'T: Session tokens in URLs (can be bookmarked, leaked)
app.Use(session.New(session.Config{
    Extractor: extractors.FromQuery("session"), // PROBLEMATIC
}))

// ✅ DO: Session tokens in cookies (designed for this purpose)
app.Use(session.New(session.Config{
    Extractor: extractors.FromCookie("session_id"), // BETTER
}))
```

#### Form-Only CSRF Tokens

While the default extractor uses headers, some implementations use form fields, which is fine if you don't have AJAX or API clients:

```go
// ❌ DON'T: CSRF tokens only in forms (breaks AJAX, API calls)
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.FromForm("_csrf"), // LIMITED
}))

// ✅ DO: Header-first with form fallback (works everywhere)
app.Use(csrf.New(csrf.Config{
    Extractor: extractors.Chain(
        extractors.FromHeader("X-CSRF-Token"), // PREFERRED
        extractors.FromForm("_csrf"),          // FALLBACK
    ),
}))
```

### Understanding Trade-offs

No extractor is secure or insecure in itself. Security depends on:

- Whether you're using HTTPS
- How you configure cookies (Secure, HttpOnly, SameSite flags)
- Your logging and monitoring setup
- The sensitivity of the data being extracted
- Your threat model and security requirements

## Standards Compliance

### Authorization Header (RFC 9110 & RFC 7235)

The `FromAuthHeader` extractor validates the Authorization header format described below with strict security checks, and keeps to the RFCs except for one documented restriction:

#### RFC 9110 Compliance (Authorization Header Format)

- Section 11.6.2 format: enforces the `credentials = auth-scheme SP token68` structure
- Single space (intentional deviation): RFC 9110 allows `1*SP` between the auth-scheme and the token. The extractor requires exactly one space, which is what clients send, and rejects anything else, so the parse stays unambiguous
- Case-insensitive scheme matching: `Bearer`, `bearer` and `BEARER` all work
- Rejects tabs between scheme and token (only a single space is allowed)
- token68 credentials only: when a scheme is given, credentials made of `auth-param` lists (such as `Digest`) are rejected. Use `FromAuthHeader("")` to read the raw header value instead

#### RFC 7235 Token68 Validation

The extractor implements strict token68 character validation per RFC 7235:

- Allowed characters: `A-Z`, `a-z`, `0-9`, `-`, `.`, `_`, `~`, `+`, `/`, `=`
- Padding: `=` characters are only allowed at the end of tokens
- Rejects tokens starting with `=` or having non-padding characters after `=`
- Rejects tokens containing spaces, tabs, or any other whitespace

#### Security Features

Strict parsing and token validation keep malformed authorization headers and tokens that do not conform to the standards from bypassing authentication. Every invalid case returns `ErrNotFound`.

#### Examples

```go
// Standard usage - strict validation
extractor := extractors.FromAuthHeader("Bearer")

// ✅ Valid cases:
// "Bearer abc123" -> "abc123"
// "bearer ABC123" -> "ABC123" (case-insensitive scheme)
// "Bearer token123=" -> "token123=" (valid padding)
// "Bearer token==" -> "token==" (valid multiple padding)

// ❌ Invalid cases (all return ErrNotFound):
// "Bearer abc def" -> rejected (space in token)
// "Bearer abc\tdef" -> rejected (tab in token)
// "Bearer =abc" -> rejected (padding at start)
// "Bearer ab=cd" -> rejected (padding in middle)
// "Bearer  token" -> rejected (multiple spaces after scheme)
// "Bearer\ttoken" -> rejected (tab after scheme)
// "Bearertoken" -> rejected (no space after scheme)

// Raw header extraction (no validation)
rawExtractor := extractors.FromAuthHeader("")
// "CustomAuth anything goes here" -> "CustomAuth anything goes here"
```

#### Benefits

The extractor follows RFC 9110 and RFC 7235 for the supported format, with the single-space restriction above as its one intentional deviation. Its parsing prevents common authentication bypass vulnerabilities and behaves the same across client implementations, and its clear validation rules reduce authentication bugs.

## Troubleshooting

### Extraction Fails

When middleware returns "value not found" or authentication fails:

1. Check that the expected header, cookie, or query parameter is present
2. Verify the key name matches exactly (headers are case-insensitive; params/cookies/query keys are case-sensitive)
3. Make sure the request uses the correct HTTP method (GET vs POST)
4. Check that the middleware is configured with the right extractor

Debug example:

```go
// Add simple debug logging (avoid logging secrets in production)
app.Use(func(c fiber.Ctx) error {
    hdr := c.Get("X-API-Key")
    cookie := c.Cookies("session_id")
    if hdr != "" || cookie != "" {
        log.Printf("debug: X-API-Key present=%t, session_id present=%t", hdr != "", cookie != "")
    }
    return c.Next()
})
```

### Wrong Source Used

When values are extracted from unexpected sources:

1. Check the middleware configuration order
2. Verify the chain order (the first successful extraction wins)
3. Use more specific extractors when needed

### Security Warnings

When security warnings show up in the logs:

1. Switch to more secure sources (headers or cookies)
2. Use HTTPS to encrypt traffic
3. Review whether sensitive data should be in that source

## Advanced Usage

### Custom Extraction Logic

Extractors support custom extractors for complex scenarios:

```go
// Extract from custom logic (rarely needed)
customExtractor := extractors.FromCustom("my-source", func(c fiber.Ctx) (string, error) {
    // Complex extraction logic
    if value := c.Locals("computed_token"); value != nil {
        return value.(string), nil
    }
    return "", extractors.ErrNotFound
})
```

:::warning
Custom extractors break source awareness. When you use `FromCustom`, middleware cannot determine where the value came from, so it gives no automatic security warnings for potentially insecure sources and no source-based logging or monitoring. Making sure the extraction is secure and appropriate is up to you.

Only use `FromCustom` when the standard extractors don't meet your needs and you have carefully evaluated the security of your custom extraction logic, knowing that middleware cannot give source-aware security guidance for it.

If you pass `nil` as the function parameter, `FromCustom` returns an extractor that always fails with `ErrNotFound`.
:::

### Multiple Middleware Coordination

When using multiple middleware that extract values, ensure they don't conflict:

```go
// Good: Different sources for different purposes
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromHeader("X-API-Key"),
    Validator: validateAPIKey,
}))
app.Use(session.New(session.Config{
    Extractor: extractors.FromCookie("session_id"),
}))

// Avoid: Same source for different middleware
app.Use(keyauth.New(keyauth.Config{
    Extractor: extractors.FromCookie("token"), // API auth
    Validator: validateAPIKey,
}))
app.Use(session.New(session.Config{
    Extractor: extractors.FromCookie("token"), // Session - CONFLICT!
}))
```
