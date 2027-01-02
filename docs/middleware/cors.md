---
id: cors
---

# CORS

CORS (Cross-Origin Resource Sharing) middleware for [Fiber](https://github.com/gofiber/fiber) lets servers control who can access resources and how. It isn't a security feature; it merely relaxes the browser's same-origin policy so cross-origin requests can succeed. Learn more on [MDN](https://developer.mozilla.org/en-US/docs/Web/HTTP/CORS).

It adds CORS headers to responses, listing allowed origins, methods, and headers, and handles preflight checks.

Use the `AllowOrigins` option to define which origins may send cross-origin requests. It accepts single origins, lists, subdomain patterns, wildcards, and supports dynamic validation with `AllowOriginsFunc`.

The middleware normalizes `AllowOrigins` (the scheme and host are lowercased, a trailing slash is stripped, an IPv6 host is written in the form browsers send, so `http://[0:0:0:0:0:0:0:1]` matches `Origin: http://[::1]`, and a host outside ASCII is converted to the Punycode form browsers send, so `https://münchen.example` matches `Origin: https://xn--mnchen-3ya.example`) and panics on an entry that is not a bare origin: the entry needs a host and may carry no userinfo, path, query, or fragment. Any scheme is accepted, not only HTTP and HTTPS, but the check does not require one: `example.com` panics, while `//example.com` is accepted and stored as `://example.com`, which no browser sends as an `Origin`, so it never matches a request. Always write the scheme out. The panic message redacts the misconfigured origin by default; set `DisableValueRedaction` to `true` if you need the raw value for troubleshooting.

Avoid [common pitfalls](#common-pitfalls) such as using wildcard origins with credentials, overly permissive origin lists, or skipping validation with `AllowOriginsFunc`, as misconfiguration can create security risks.

## Signatures

```go
func New(config ...Config) fiber.Handler
```

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/cors"
)
```

Once your Fiber app is initialized, apply the middleware in one of the following ways:

### Basic usage

To use the default configuration, call `cors.New()`. It allows wildcard origins '*', the methods `GET, POST, HEAD, PUT, DELETE, PATCH, QUERY`, no credentials, and no exposed headers. Because `AllowHeaders` is empty, a preflight response echoes the headers listed in the request's `Access-Control-Request-Headers`.

```go
app.Use(cors.New())
```

### Custom configuration (specific origins, headers, etc.)

```go
// Initialize default config
app.Use(cors.New())

// Or extend your config for customization
app.Use(cors.New(cors.Config{
    AllowOrigins: []string{"https://gofiber.io", "https://gofiber.net"},
    AllowHeaders: []string{"Origin", "Content-Type", "Accept"},
}))
```

### Dynamic origin validation

You can use `AllowOriginsFunc` to programmatically determine whether to allow a request based on its origin. This is useful when you need to validate origins against a database or other dynamic sources. The function should return `true` if the origin is allowed, and `false` otherwise.

Be sure to review the [security considerations](#security-considerations) when using `AllowOriginsFunc`.

:::caution
Never allow `AllowOriginsFunc` to return `true` for all origins, and above all not when `AllowCredentials` is set to `true`. Doing so can bypass the restriction of using a wildcard origin with credentials and expose your application to serious security threats.

If you need to allow wildcard origins, use `AllowOrigins` with a wildcard `"*"` instead of `AllowOriginsFunc`.
:::

```go
// dbCheckOrigin checks if the origin is in the list of allowed origins in the database.
func dbCheckOrigin(db *sql.DB, origin string) bool {
    // Placeholder query - adjust according to your database schema and query needs
    query := "SELECT COUNT(*) FROM allowed_origins WHERE origin = $1"
    
    var count int
    err := db.QueryRow(query, origin).Scan(&count)
    if err != nil {
      // Handle error (e.g., log it); for simplicity, we return false here
      return false
    }
    
    return count > 0
}

// ...

app.Use(cors.New(cors.Config{
    AllowOriginsFunc: func(origin string) bool {
      return dbCheckOrigin(db, origin)
    },
}))
```

### Prohibited usage

The following example is prohibited because it can expose your application to security risks. It sets `AllowOrigins` to `"*"` (a wildcard) and `AllowCredentials` to `true`.

```go
app.Use(cors.New(cors.Config{
    AllowOrigins: []string{"*"},
    AllowCredentials: true,
}))
```

This will result in the following panic:

```text
panic: [CORS] Configuration error: When 'AllowCredentials' is set to true, 'AllowOrigins' cannot contain a wildcard origin '*'. Please specify allowed origins explicitly or adjust 'AllowCredentials' setting.
```

## Config

| Property             | Type                        | Description                                                                                                                                                                                                                                                                                                                                                          | Default                                 |
|:---------------------|:----------------------------|:---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|:----------------------------------------|
| AllowCredentials     | `bool`                      | AllowCredentials indicates whether or not the response to the request can be exposed when the credentials flag is true. When used as part of a response to a preflight request, this indicates whether or not the actual request can be made using credentials. Note: If true, AllowOrigins cannot be set to a wildcard (`"*"`) to prevent security vulnerabilities. | `false`                                 |
| AllowHeaders         | `[]string`                  | AllowHeaders defines a list of request headers that can be used when making the actual request. This is in response to a preflight request. If the list is empty, the preflight response echoes the request's `Access-Control-Request-Headers` instead, which allows every header the request names. A list whose only entry is an empty string (`[]string{""}`) counts as configured and allows no headers. | `[]`                                    |
| AllowMethods         | `[]string`                  | AllowMethods defines a list of methods allowed when accessing the resource. This is used in response to a preflight request.                                                                                                                                                                                                                                         | `["GET", "POST", "HEAD", "PUT", "DELETE", "PATCH", "QUERY"]` |
| AllowOrigins         | `[]string`                  | AllowOrigins defines a list of origins that may access the resource. This supports subdomain matching, so you can use a value like "https://*.example.com" to allow any subdomain of example.com to submit requests. If the special wildcard `"*"` is present in the list, all origins will be allowed.                                                              | `["*"]`                                 |
| AllowOriginsFunc     | `func(origin string) bool`  | `AllowOriginsFunc` is a function that dynamically determines whether to allow a request based on its origin. If this function returns `true`, the 'Access-Control-Allow-Origin' response header will be set to the request's 'origin' header, provided that header is a serialized origin (scheme and host, without userinfo, path, query, or fragment) or the literal `null`. This function is only used if the request's origin doesn't match any origin in `AllowOrigins`. The string is only valid during the call; copy it to keep it.                         | `nil`                                   |
| AllowPrivateNetwork  | `bool`                      | Indicates whether the `Access-Control-Allow-Private-Network` response header should be set to `true` on a preflight request that carries `Access-Control-Request-Private-Network: true`, allowing requests from private networks.                                                                                                                    | `false`                                 |
| DisableValueRedaction | `bool`                    | Disables redaction of the misconfigured origin in the panic message. | `false`                                 |
| ExposeHeaders        | `[]string`                    | ExposeHeaders defines an allowlist of headers that clients are allowed to access.                                                                                                                                                                                                                                                                                    | `[]`                                    |
| MaxAge               | `int`                       | MaxAge indicates how long (in seconds) the results of a preflight request can be cached. If you pass MaxAge 0, the Access-Control-Max-Age header will not be added and the browser will use 5 seconds by default. To disable caching completely, pass MaxAge value negative. It will set the Access-Control-Max-Age header to 0.                                     | `0`                                     |
| Next                 | `func(fiber.Ctx) bool`      | Next defines a function to skip this middleware when it returns true.                                                                                                                                                                                                                                                                                                  | `nil`                                   |

:::note
If AllowOrigins is a zero value `[]string{}`, and AllowOriginsFunc is provided, the middleware will not default to allowing all origins with the wildcard value "*". Instead, it relies on AllowOriginsFunc to determine whether to allow a request based on its origin.
:::

## Default Config

```go
var ConfigDefault = Config{
    Next:             nil,
    AllowOriginsFunc: nil,
    AllowOrigins:     []string{"*"},
    DisableValueRedaction: false,
    AllowMethods: []string{
        fiber.MethodGet,
        fiber.MethodPost,
        fiber.MethodHead,
        fiber.MethodPut,
        fiber.MethodDelete,
        fiber.MethodPatch,
        fiber.MethodQuery,
    },
    AllowHeaders:        []string{},
    AllowCredentials:    false,
    ExposeHeaders:       []string{},
    MaxAge:              0,
    AllowPrivateNetwork: false,
}
```

## Subdomain Matching

The `AllowOrigins` configuration supports matching subdomains at any level. This means you can use a value like `"https://*.example.com"` to allow any subdomain of `example.com` to submit requests, including multiple subdomain levels such as `"https://sub.sub.example.com"`. A pattern without a name behind the wildcard, such as `"https://*.:8443"`, is invalid, and `New` panics for it.

### Example

If you want to allow CORS requests from any subdomain of `example.com`, including nested subdomains, you can configure the `AllowOrigins` like so:

```go
app.Use(cors.New(cors.Config{
    AllowOrigins: []string{"https://*.example.com"},
}))
```

## How It Works

The CORS middleware works by adding the necessary CORS headers to responses from your Fiber application. These headers tell browsers what origins, methods, and headers are allowed for cross-origin requests.

When a request arrives, the middleware first checks whether it is a preflight request (a CORS mechanism that determines if the actual request is safe to send). Preflight requests are HTTP OPTIONS requests with specific CORS headers. If the request is preflight, the middleware responds with the appropriate CORS headers and ends the request.

:::note
Preflight requests are typically sent by browsers before making actual cross-origin requests, especially for methods other than GET or POST, or when custom headers are used.

A preflight request is an HTTP OPTIONS request that includes the `Origin`, `Access-Control-Request-Method`, and optionally `Access-Control-Request-Headers` headers. The browser sends this request to check if the server allows the actual request method and headers.
:::

If the request is not preflight, the middleware adds the CORS headers to the response and passes the request to the next handler. The actual CORS headers added depend on the configuration of the middleware.

The `AllowOrigins` option controls which origins can make cross-origin requests. The middleware handles different `AllowOrigins` configurations as follows:

- If `AllowOrigins` is set to a single origin like `[]string{"http://www.example.com"}`, and that origin matches the origin of the incoming request, the middleware adds the header `Access-Control-Allow-Origin: http://www.example.com` to the response.

- If `AllowOrigins` is set to multiple origins like `[]string{"https://example.com", "https://www.example.com"}`, the middleware picks the origin that matches the origin of the incoming request.

- If `AllowOrigins` includes `"https://*.example.com"`, a subdomain like `https://sub.example.com` will be matched and `"https://sub.example.com"` will be the header. This will also match `https://sub.sub.example.com` and so on, but not `https://example.com`.

- If `AllowOrigins` is set to `[]string{"*"}`, the middleware uses that and adds the header `Access-Control-Allow-Origin: *` to the response.

In all cases above except the wildcard origin, the middleware either adds an `Access-Control-Allow-Origin` header matching the origin of the incoming request or, if the origin is not allowed, adds no such header.

- The middleware also handles the `AllowOriginsFunc` option, which lets you decide in code whether an origin is allowed. If `AllowOriginsFunc` returns `true` for an origin, the middleware sets the `Access-Control-Allow-Origin` header to that origin.

- The middleware accepts the special literal value `"null"` as a valid origin. According to the [CORS specification](https://developer.mozilla.org/en-US/docs/Web/HTTP/Guides/CORS#origin), browsers send `"null"` as the origin for certain privacy-sensitive contexts, such as:
  - Requests from sandboxed iframes
  - Requests from `file://` URLs
  - Requests from `data:` URLs
  - Cross-origin redirects

  When using `AllowOriginsFunc`, if the function returns `true` for the literal string `"null"`, the middleware will set `Access-Control-Allow-Origin: null` in the response. The `"null"` origin is case-sensitive and must be lowercase.

The `AllowMethods` option controls which HTTP methods are allowed. For example, if `AllowMethods` is set to `[]string{"GET", "POST"}`, the middleware adds the header `Access-Control-Allow-Methods: GET, POST` to the response.

The `AllowHeaders` option specifies which headers are allowed in the actual request. The middleware sets the Access-Control-Allow-Headers response header to the value of `AllowHeaders`. This informs the client which headers it can use in the actual request. If `AllowHeaders` is empty, the middleware sets Access-Control-Allow-Headers to the value of the request's `Access-Control-Request-Headers` header (a header repeated on several lines is combined into one comma-separated list, and elements that are empty or not a valid field name are left out) and omits it when the request names no headers. List the headers you accept in `AllowHeaders` to avoid allowing every header a client asks for.

The `AllowCredentials` option indicates whether the response to the request can be exposed when the credentials flag is true. If `AllowCredentials` is set to `true`, the middleware adds the header `Access-Control-Allow-Credentials: true` to the response. To prevent security vulnerabilities, `AllowCredentials` cannot be set to `true` if `AllowOrigins` is set to a wildcard (`*`).

The `ExposeHeaders` option defines an allowlist of headers that clients are allowed to access. If `ExposeHeaders` is set to `[]string{"X-Custom-Header"}`, the middleware adds the header `Access-Control-Expose-Headers: X-Custom-Header` to the response.

The `MaxAge` option indicates how long the results of a preflight request can be cached. If `MaxAge` is set to `3600`, the middleware adds the header `Access-Control-Max-Age: 3600` to the response.

The `Vary` header tells caches when they can reuse a stored response and when they must revalidate it with the server. For simple requests the middleware sets `Vary: Origin` unless all origins are allowed. When all origins are allowed, `Access-Control-Allow-Origin: *` (and `Access-Control-Expose-Headers`) is static and is also sent in response to requests without an `Origin` header, `OPTIONS` excepted, so any stored response can be reused for a cross-origin request. Preflight responses add `Vary: Origin, Access-Control-Request-Method, Access-Control-Request-Headers` (and `Access-Control-Request-Private-Network` when `AllowPrivateNetwork` is enabled).

## Infrastructure Considerations

When deploying Fiber applications behind infrastructure components like CDNs, API gateways, load balancers, or reverse proxies, you have two main options for handling CORS:

### Option 1: Use Infrastructure-Level CORS (Recommended)

For most production deployments, handling CORS at the infrastructure level is preferable to handling it in your Fiber application. It has these advantages:

- Better performance: CORS headers are added at the edge, closer to the client
- Reduced server load: preflight requests are handled without reaching your application
- Centralized configuration: CORS policies are managed alongside other infrastructure settings
- Built-in caching: infrastructure providers optimize CORS response caching

Common infrastructure CORS solutions:

- CDNs: CloudFront, CloudFlare and Azure CDN handle CORS at edge locations
- API gateways: AWS API Gateway and Google Cloud API Gateway manage CORS centrally
- Load balancers: Application Load Balancers with CORS rules
- Reverse proxies: Nginx or Apache with CORS modules

If using infrastructure-level CORS, **disable Fiber's CORS middleware** to avoid conflicts:

```go
// Don't use both - choose one approach
// app.Use(cors.New()) // Remove this line when using infrastructure CORS
```

### Option 2: Application-Level CORS (Fiber Middleware)

Use Fiber's CORS middleware when you need:

- Dynamic origin validation based on application logic
- Fine-grained control over CORS policies per route
- Integration with application state (database-driven origins, etc.)
- Development environments where infrastructure CORS isn't available

If choosing this approach, ensure that **all CORS headers reach your Fiber application unchanged**.

### Required Headers for CORS Preflight Requests

For CORS preflight requests to work correctly, these headers **must not be stripped or modified by caching layers**:

- `Origin`: required to identify the requesting origin
- `Access-Control-Request-Method`: required to identify the HTTP method for the actual request
- `Access-Control-Request-Headers`: optional, contains custom headers the actual request will use
- `Access-Control-Request-Private-Network`: optional, for private network access requests

The middleware matches these header names case-insensitively, so lowercase names such as the ones HTTP/2 clients send also work when `DisableHeaderNormalizing` is set.

:::warning Critical Preflight Requirement
If an OPTIONS request lacks the `Access-Control-Request-Method` header, Fiber does not recognize it as a CORS preflight request. It is passed to your routes like any other request, which typically returns `405 Method Not Allowed` since most applications don't define explicit OPTIONS handlers. When such a request carries an `Origin` header, the middleware handles it as a non-preflight CORS request: an allowed origin gets `Access-Control-Allow-Origin` (plus `Access-Control-Allow-Credentials` and `Access-Control-Expose-Headers` when configured), and any other origin gets no CORS headers. Cross-origin, a browser sends it (for example for `fetch(url, { method: "OPTIONS" })`) only after a preflight that allowed `OPTIONS`, so list `OPTIONS` in `AllowMethods` if clients need it.
:::

### CORS Response Headers (Set by Fiber)

The middleware sets these response headers based on your configuration:

For all CORS requests:

- `Access-Control-Allow-Origin`: set to the allowed origin or "*"
- `Access-Control-Allow-Credentials`: set to "true" when `AllowCredentials: true`
- `Access-Control-Expose-Headers`: lists headers the client can access
- `Vary`: set to "Origin" (unless wildcard origins are used, which send `Access-Control-Allow-Origin: *` and `Access-Control-Expose-Headers` on every non-`OPTIONS` response instead)

For preflight responses only:

- `Access-Control-Allow-Methods`: lists allowed HTTP methods
- `Access-Control-Allow-Headers`: lists allowed request headers (or echoes the request)
- `Access-Control-Max-Age`: cache duration for preflight results (if `MaxAge > 0`, or `0` if `MaxAge < 0`)
- `Access-Control-Allow-Private-Network`: set to "true" when `AllowPrivateNetwork` is enabled and the preflight carries `Access-Control-Request-Private-Network: true`
- `Vary`: set to "Access-Control-Request-Method, Access-Control-Request-Headers, Origin" (includes `Access-Control-Request-Private-Network` when `AllowPrivateNetwork` is enabled)

### Common Infrastructure Issues

CDNs (CloudFront, CloudFlare, etc.):

- Configure cache policies to forward all CORS headers
- Ensure OPTIONS requests are not cached inappropriately or cache them correctly with proper Vary headers
- Don't strip or modify CORS request headers

API gateways:

- Choose either gateway-level or application-level CORS, not both
- If using gateway CORS, disable Fiber's CORS middleware
- If forwarding to Fiber, ensure all headers pass through unchanged

Load balancers and reverse proxies:

- Preserve all HTTP headers, especially CORS-related ones
- Don't modify or strip `Origin`, `Access-Control-Request-*` headers

WAFs and security services:

- Whitelist CORS headers in security rules
- Ensure OPTIONS requests with CORS headers aren't blocked

### Debugging CORS Issues

Add this middleware **before** your CORS configuration to debug what headers Fiber receives:

```go
// Debug middleware to log CORS preflight requests
// Only use in development or testing environments
app.Use(func(c fiber.Ctx) error {
    if c.Method() == "OPTIONS" {
        fmt.Printf("OPTIONS %s\n", c.Path())
        fmt.Printf("  Origin: %s\n", c.Get("Origin"))
        fmt.Printf("  Access-Control-Request-Method: %s\n", c.Get("Access-Control-Request-Method"))
        fmt.Printf("  Access-Control-Request-Headers: %s\n", c.Get("Access-Control-Request-Headers"))
    }
    return c.Next()
})

app.Use(cors.New(cors.Config{
    AllowOrigins: []string{"https://yourdomain.com"},
    AllowMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
}))
```

Test CORS preflight directly with curl:

```bash
# Test preflight request
curl -X OPTIONS https://your-app.com/api/test \
  -H "Origin: https://yourdomain.com" \
  -H "Access-Control-Request-Method: POST" \
  -H "Access-Control-Request-Headers: Content-Type" \
  -v

# Test simple CORS request
curl -X GET https://your-app.com/api/test \
  -H "Origin: https://yourdomain.com" \
  -v
```

### Caching Considerations

The middleware sets these `Vary` headers:

- Non-wildcard origins: `Vary: Origin` is set to cache responses per origin
- Wildcard origins: no `Vary: Origin`; `Access-Control-Allow-Origin: *` is sent whether or not the request carries an `Origin` header, so every stored response serves a cross-origin request
- Preflight requests: `Vary: Access-Control-Request-Method, Access-Control-Request-Headers, Origin` (includes `Access-Control-Request-Private-Network` when `AllowPrivateNetwork` is enabled)
- OPTIONS without preflight headers: `Vary: Origin`, and `Vary: Origin, Access-Control-Request-Method` when it carries an `Origin`, to avoid cache poisoning

Ensure your infrastructure respects these `Vary` headers for correct caching behavior.

### Choosing the Right Approach

| Scenario | Recommended Approach |
|----------|---------------------|
| Production with CDN/API Gateway | Infrastructure-level CORS |
| Dynamic origin validation needed | Application-level CORS |
| Microservices with different CORS policies | Application-level CORS |
| Simple static origins | Infrastructure-level CORS |
| Development/testing | Application-level CORS |
| High traffic applications | Infrastructure-level CORS |

:::tip Infrastructure CORS Configuration
Most cloud providers document their CORS support:

- [AWS CloudFront CORS](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/header-caching.html#header-caching-web-cors)
- [Google Cloud CORS](https://cloud.google.com/storage/docs/cross-origin)
- [Azure CDN CORS](https://docs.microsoft.com/en-us/azure/cdn/cdn-cors)
- [CloudFlare CORS](https://developers.cloudflare.com/fundamentals/get-started/reference/http-request-headers/#cf-connecting-ip)

Configure CORS at the infrastructure level when possible for optimal performance and reduced complexity.
:::

## Security Considerations

A CORS misconfiguration can expose your application to security risks. Use the secure configurations below and avoid the common pitfalls.

### Secure Configurations

- Instead of using a wildcard (`"*"`), specify the exact domains allowed to make requests. For example, `AllowOrigins: []string{"https://www.example.com", "https://api.example.com"}` lets only these domains make cross-origin requests to your application.

- If your application needs to support credentials in cross-origin requests, set `AllowCredentials` to `true` and specify exact origins in `AllowOrigins`. Do not use a wildcard origin in this case.

- Allowlist in `ExposeHeaders` only the headers the client-side application needs, to reduce the risk of exposing sensitive information.

### Common Pitfalls

- Setting `AllowOrigins` to `"*"` (a wildcard) and `AllowCredentials` to `true` is a common misconfiguration. This combination is prohibited because it can expose your application to security risks.

- Specifying too many origins or using overly broad patterns (e.g., `https://*.example.com`) can inadvertently allow malicious sites to interact with your application. Be as specific as possible with allowed origins.

- When using `AllowOriginsFunc` for dynamic origin validation, make the function check origins strictly enough that unauthorized ones are rejected; overly permissive validation can lead to security vulnerabilities. Never allow `AllowOriginsFunc` to return `true` for all origins, and above all not when `AllowCredentials` is set to `true`. Doing so can bypass the restriction of using a wildcard origin with credentials and expose your application to serious security threats. If you need to allow wildcard origins, use `AllowOrigins` with a wildcard `"*"` instead of `AllowOriginsFunc`.

- Over [HTTP/2](../api/fiber.md#http2), a browser uses one connection for all hosts that the certificate names and that resolve to the same address. If another app serves one of them, this middleware also gets preflight requests for that app, and the browser takes the policy of this app for the one of that app. Register [Host Authorization](./hostauthorization.md) in front to refuse them.

- A `cors` middleware on a route cannot refuse an origin that an app-wide one in front of it allowed: it adds no headers for that origin, but leaves those already set. To narrow the policy for some routes, exclude them from the app-wide middleware with its `Next` function, and register a `cors` of their own for the path, as in `app.Use("/restricted", cors.New(...))`. On the route alone, as a handler of `app.Get`, it does not see the preflight request.
