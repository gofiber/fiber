---
id: proxy
---

# Proxy

The Proxy middleware forwards requests to one or more upstream servers.

## Signatures

```go
// Balancer creates a load balancer among multiple upstream servers. Servers (or Client) is required: without it Balancer panics at startup.
func Balancer(config ...Config) fiber.Handler
// Forward performs the given http request and fills the given http response.
func Forward(addr string, clients ...*fasthttp.Client) fiber.Handler
// Do performs the given http request and fills the given http response.
func Do(c fiber.Ctx, addr string, clients ...*fasthttp.Client) error
// DoRedirects performs the given http request and fills the given http response while following up to maxRedirectsCount redirects.
func DoRedirects(c fiber.Ctx, addr string, maxRedirectsCount int, clients ...*fasthttp.Client) error
// DoDeadline performs the given request and waits for response until the given deadline.
func DoDeadline(c fiber.Ctx, addr string, deadline time.Time, clients ...*fasthttp.Client) error
// DoTimeout performs the given request and waits for response during the given timeout duration.
func DoTimeout(c fiber.Ctx, addr string, timeout time.Duration, clients ...*fasthttp.Client) error
// DomainForward performs the given http request based on the provided domain and fills the given http response.
func DomainForward(hostname string, addr string, clients ...*fasthttp.Client) fiber.Handler
// BalancerForward performs the given http request based round robin balancer and fills the given http response.
func BalancerForward(servers []string, clients ...*fasthttp.Client) fiber.Handler
// WithClient sets the global client the runtime helpers dispatch through. It panics for a nil client.
func WithClient(cli *fasthttp.Client)
// WithSecurityPolicy installs the global SecurityPolicy and returns the previous one.
func WithSecurityPolicy(policy SecurityPolicy) SecurityPolicy
// DefaultSecurityPolicy returns the secure-by-default SecurityPolicy.
func DefaultSecurityPolicy() SecurityPolicy
```

## Security

The proxy middleware applies several defenses by default. They can be relaxed via `Config.SecurityPolicy` (for `Balancer`) or `proxy.WithSecurityPolicy` (for the runtime helpers `Do`, `Forward`, `DoRedirects`, `DoTimeout`, `DoDeadline`, `DomainForward` and `BalancerForward`).

### SSRF protection

Upstream addresses that resolve to loopback, RFC 1918 private, link-local (including the `169.254.169.254` cloud-metadata address), multicast, unspecified, RFC 6598 CGNAT, or another special-use range (`0.0.0.0/8`, `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4` with the broadcast address, and the deprecated IPv6 site-local `fec0::/10`) are rejected with `ErrUpstreamHostBlocked`. If any resolved IP falls in a blocked range the upstream is rejected, mitigating DNS-rebinding attempts that return a mix of public and private answers. A name that cannot be resolved, or that resolves to no address, is rejected too, because the check fails closed. That error also matches `ErrUpstreamHostUnresolvable`, and `errors.As` finds the `*net.DNSError` of a failed lookup, so a handler can answer `502` or retry for an outage and keep `403` for an address that was judged. The text of these errors names the host alone, not the address it resolved to or the resolver that was asked, since the default error handler sends that text to the client; log the `*net.DNSError` for the details of a failed lookup.

An IPv6 literal cannot carry a blocked IPv4 address past the list. The IPv4 address embedded in an IPv4-mapped (`::ffff:a.b.c.d`), IPv4-compatible, IPv4-translated (`::ffff:0:a.b.c.d`), NAT64 well-known (`64:ff9b::/96`) or intra-site tunnel (RFC 5214) address is checked against the same ranges. The 6to4 (`2002::/16`), Teredo (`2001::/32`) and NAT64 local-use (`64:ff9b:1::/48`) ranges are rejected as a whole, because unwrapping one position would leave a bypass: Teredo can hide an IPv4 address in either of two fields, the NAT64 local-use prefix lets the operator choose where it sits, and 6to4 is deprecated ([RFC 7526](https://www.rfc-editor.org/rfc/rfc7526)).

For `Balancer`, the resolved IP is re-validated at **dial time** (via a guarded `Dial` and `DialTimeout` on each upstream `fasthttp.HostClient`), which both defeats DNS-rebinding and avoids resolving hostnames at startup: a transient DNS failure won't panic your application. DNS lookups are bounded by a 5-second timeout, or by the time the request has left when that is shorter: a dial that a `DoTimeout`, a `DoDeadline`, `Config.Timeout` or the default client's own 30-second bound covers gives its lookup and its connects that time between them, and a connect that nothing bounds, through a client of your own without timeouts, has five seconds. One dial tries at most 32 addresses of a name.

A host that passes the blocklist and has only IPv6 addresses is dialed when `DialDualStack` is set. Otherwise the request fails with an error that says so; it matches neither `ErrUpstreamHostBlocked` nor `ErrUpstreamHostUnresolvable`, because the lookup succeeded and no address was refused.

The check that `Do`, `DoRedirects`, `DoTimeout`, `DoDeadline`, `Forward`, `DomainForward` and `BalancerForward` make before each request remembers what a hostname resolved to for one second, so a request does not pay a resolver round trip. The blocklist is applied to the remembered answer on every request, so a policy change takes effect at once, and an answer it refuses is refused each time. The dial-time check never uses that memory: it resolves again on every new connection. Only the shared client (the default one, or the one registered with `proxy.WithClient`) is served from it, because only its dials are checked again where they are made. A request through a client passed per call, or through a client with a `Transport`, is judged by a lookup of its own, and so is a name whose answer holds more than 32 addresses, which is not remembered: the memory the check can take stays fixed whatever a resolver answers and whatever host a client names.

:::caution DNS-rebinding scope
Dial-time re-validation applies to the connections the proxy makes itself. `Balancer` builds its `HostClient`s with a guarded `Dial` and `DialTimeout`. The runtime helpers (`Do`, `DoRedirects`, `DoTimeout`, `DoDeadline`, `Forward`, `DomainForward` and `BalancerForward`) install the same guard on the `*fasthttp.Client` they dispatch through, using its `ConfigureClient` hook after any hook the client already had. The default client and a client registered with `proxy.WithClient` are guarded before their first request. A client passed to a helper per call is guarded on first use, so hosts it had already dialed keep their existing host clients: register such a client with `proxy.WithClient` before it serves traffic, or hand the proxy a client that nothing else uses. Connections made by your own code are yours to guard: a `*fasthttp.Client` with a `Transport` dials by itself, and the dialers of a custom `Config.Client` (`*fasthttp.LBClient`) are yours, so validate the resolved IP there.
:::

`Do`, `DoRedirects`, `DoTimeout`, `DoDeadline` and `Forward` return a rejected upstream as an error. `Balancer`, `DomainForward` and `BalancerForward` check their upstreams when the handler is built and panic with that error instead, so a bad entry stops the application at startup. `DomainForward` and `BalancerForward` also resolve each hostname for that check unless `AllowPrivateIPs` is set, so an unresolvable name panics too, and so does a loopback or private upstream: call `proxy.WithSecurityPolicy` before building them when the upstream is internal. `Balancer` leaves hostname resolution to dial time and rejects only an IP literal in a blocked range at startup.

Set `SecurityPolicy.AllowPrivateIPs = true` to opt out, as you must when proxying to internal services on the same network.

### When the policy is read

`Balancer` settles on its policy once, when it is built: `Config.SecurityPolicy` if set, otherwise the one installed with `proxy.WithSecurityPolicy` at that moment. `Do`, `DoRedirects`, `DoTimeout`, `DoDeadline`, `Forward`, `DomainForward` and `BalancerForward` read the installed policy on every request, and the dial-time guard on the clients they dispatch through reads it on every dial. `DomainForward` and `BalancerForward` also check their upstreams against it when they are built, but that check is no snapshot: relaxing the policy to build them and then restoring the default leaves them refusing every request with `ErrUpstreamHostBlocked`, while a `Balancer` built under the same relaxed policy keeps working. Install the policy before building these handlers and keep it installed for as long as they serve. A `defer proxy.WithSecurityPolicy(prev)` in `main` is fine, since it runs when the program ends; restoring the policy when a setup function returns is not.

### Scheme allowlist

Only `http` and `https` upstream schemes are accepted by default; `file://`, `gopher://`, `ftp://`, and other schemes are rejected with `ErrUpstreamSchemeNotAllowed`. An address without a scheme, such as `host:8080`, is read as `http://host:8080`, also when its path or query holds a `://`. An empty address, one without a host, one with a host longer than 254 bytes, one with a port above 65535 or of more than five digits, or one that cannot be parsed is rejected with `ErrUpstreamHostInvalid`; for an address that cannot be parsed, the `*url.Error` from `net/url` is wrapped beside it, so `errors.As` still finds it. The address that error would quote is replaced by `[redacted]`, and its cause, which can quote a part of the address, by `malformed address`: the default error handler answers with the text of the error, and the address may hold credentials. Override the schemes via `SecurityPolicy.AllowedSchemes`.

### HTTPS-to-HTTP redirect downgrades

`DoRedirects` rejects redirects from HTTPS origins to plaintext HTTP targets with `ErrRedirectDowngrade`. Following such a redirect would leak any cookies or `Authorization` headers established under TLS. Set `SecurityPolicy.AllowHTTPSDowngrade = true` to override.

### Headers on a cross-origin redirect

When a redirect crosses to a **different origin**, that is another scheme, host or port ([RFC 6454](https://www.rfc-editor.org/rfc/rfc6454), where the default port stands in for a missing one), `DoRedirects` drops `Authorization`, `Proxy-Authorization`, `Proxy-Authenticate`, `WWW-Authenticate`, `Cookie` and the obsolete `Cookie2` from that hop and from every hop after it, so credentials bound to the original origin are not forwarded to a third-party upstream. This is `net/http`'s own set. A redirect to the same origin retains these headers. Spelling the default port out in the `Location` (`http://example.com/` to `http://example.com:80/next`) is still the same origin, while `http` to `https` is not.

:::caution Application-defined credentials
Every other header the request still carries after the [hop-by-hop stripping](#rfc-9110-hop-by-hop-header-stripping) is forwarded to the redirect target unchanged, as `net/http` does. That includes credentials the proxy cannot recognize, such as `X-Api-Key` or `X-Auth-Token`, whether your handler set them or the client sent them. The upstream chooses where a redirect goes, so if it can be made to redirect to a host you do not control (an open redirect, for example), list the names of such headers in `SecurityPolicy.RedirectSensitiveHeaders`, or call `Do` and decide on each redirect yourself.
:::

`SecurityPolicy.RedirectSensitiveHeaders` names extra request headers that `DoRedirects` drops on a cross-origin redirect, in addition to the set above. Names match case-insensitively, and surrounding whitespace and empty entries are ignored. The list is empty by default, so nothing changes until you set it. Only `DoRedirects` reads it: `Do`, `Forward`, `Balancer` and the other helpers never follow a redirect.

```go
policy := proxy.DefaultSecurityPolicy()
policy.RedirectSensitiveHeaders = []string{"X-Api-Key", "X-Auth-Token"}
proxy.WithSecurityPolicy(policy)
```

The Fiber client draws the line elsewhere, as `net/http` does: it keeps these headers for the same hostname on any port and for its subdomains, and drops them only for another hostname. A redirect from `http` to `https`, or to another port, of the same host therefore drops them here and keeps them there, see [SetRedirectSensitiveHeaders](../client/rest.md#setredirectsensitiveheaders) on the client.

### Redirect method and body

`DoRedirects` rewrites the request for each hop according to the status that sent it there ([RFC 9110 §15.4](https://www.rfc-editor.org/rfc/rfc9110#section-15.4)). A `303 See Other` turns every method except `GET` and `HEAD` into `GET`. A `301 Moved Permanently` or `302 Found` turns `POST` into `GET`, as browsers and fasthttp do, and leaves any other method alone. A `307 Temporary Redirect` or `308 Permanent Redirect` repeats the request as it was. When the method changes, the body is dropped, including a form your handler already read, together with the fields that frame or describe it or expect it: `Content-Type`, `Content-Length`, `Content-Encoding`, `Content-Language`, `Content-Location`, `Content-Range`, `Last-Modified`, `Transfer-Encoding`, `Trailer`, `Expect`, `Digest`, `Content-Digest`, `Repr-Digest` and `Content-MD5`. A hop that differs from the request your handler holds goes out as a copy, so that request keeps its method, body, form, uploaded files and credentials. The copy keeps what it is sent with: the request timeout, the user values and the body of a multipart form the server parsed before your handler ran.

Where header names are kept as sent (`DisableHeaderNormalizing`), each spelling of a field a redirect drops costs a pass over every header line. The fields above, and separately the credentials a [cross-origin redirect](#headers-on-a-cross-origin-redirect) drops, may therefore take one spelling per field and 32 more between them; a request that spells them in more ways fails the redirect with `431 Request Header Fields Too Large`.

A redirect that keeps the body of a request whose body is streamed (`StreamRequestBody`) is followed when the first hop left all of that body in memory: a body of known length that fits what the server reads ahead of the handler, 8 KiB, an empty one included. A chunked body or a longer one fails the redirect with `fasthttp.ErrRedirectBodyStream`, as in fasthttp's own redirect loop: the first hop consumed the stream, and what it left cannot be sent again. A redirect that drops the body goes on. A handler that tries another upstream after one failed gets an error for such a body as well, and not a request with the part of it that is left.

A `Location` with a scheme other than `http` or `https` and no authority, such as `mailto:user@example.com` or an app callback like `com.example.app:/callback`, has nothing to fetch. `DoRedirects` does not follow it and returns that redirect response as it is, as fasthttp's `DoRedirects` does, so the client receives the `Location` the upstream sent.

A bare `no-store`, `private` or `no-cache` in the `Cache-Control` of a followed redirect, and the names in its `Vary`, are added to the response the chain ends with, after the upstream's hop-by-hop fields were removed. No other directive is carried, `max-age` included, nor one qualified with field names, such as `private="Set-Cookie"`, which concerns a field of that redirect alone. When the redirects name more than 64 fields in `Vary`, the response gets `Vary: *`, which stands for any field. The three directives are also carried from a field that a CDN or another reverse proxy reads in place of `Cache-Control`: a targeted one such as `CDN-Cache-Control` ([RFC 9213](https://www.rfc-editor.org/rfc/rfc9213)) or `Surrogate-Control`. When any of them is carried, those fields and `X-Accel-Expires` are removed from the response the chain ends with (from a `Surrogate-Control` with other directives, such as `content="ESI/1.0"`, only those on freshness, and `no-store` is added to it), so that these caches go by the restricted `Cache-Control` as well. One that holds a `no-store` or `private` of its own is reduced to that directive, and an `X-Accel-Expires: 0` stays. In these fields, which RFC 9213 defines as dictionaries, a directive counts in every spelling, such as `no-store=?1` or `no-store;note="x"`, and also with a value that is no boolean, such as `private="Set-Cookie"`; only `no-store=?0` turns it off. A redirect that sends `no-store` in `CDN-Cache-Control` only thus adds `no-store` to `Cache-Control`, which browsers go by too.

`Access-Control-Allow-Credentials` is removed from the response the chain ends with unless every redirect followed sent it too, for the same `Access-Control-Allow-Origin`. A browser that follows the redirects itself stops at the first one that does not allow the page to read it with the user's credentials; it sees only the last response here. An upstream that redirects `/users` to `/users/` before its CORS handler runs is the usual case: that redirect has no CORS fields, so the field is removed. Other CORS fields of the last upstream, `Access-Control-Allow-Origin` included, go out as it sent them, in place of those the [CORS](./cors.md) middleware in front of the proxy has set. To let pages of another origin read such a route with credentials, set both fields after `DoRedirects` returns.

When following the chain fails, `fasthttp.ErrTooManyRedirects` included, `DoRedirects` leaves the response empty: the redirect it stopped at, with its `Location`, its cookies and its hop-by-hop fields, does not go out with the error.

### RFC 9110 hop-by-hop header stripping

`Connection`, `Keep-Alive`, `Proxy-Authenticate`, `Proxy-Authorization`, `Proxy-Connection`, `TE`, `Trailer`, `Transfer-Encoding`, and `Upgrade` are stripped from both the outbound request and the inbound response, along with every header listed in the `Connection` field per RFC 9110 §7.6.1. This prevents request smuggling (`TE`/`Transfer-Encoding`), proxy-credential forwarding, and protocol-upgrade leaks. A request whose `Connection` fields list more than 32 names is refused with `431 Request Header Fields Too Large` before it is forwarded, and an upstream response that does is answered with `502 Bad Gateway`, since each name costs a pass over every header line. Where header names are kept as sent (`DisableHeaderNormalizing` for the request, a client with `DisableHeaderNamesNormalizing` for the response), further spellings of a removed name count toward the same 32: every spelling besides the one listed in `Connection` or the standard one, except that on the response the standard names share one free spelling each, whichever name uses it. `Balancer`, `Forward`, `DomainForward`, and `BalancerForward` likewise answer `431` to a request that spells `X-Real-IP` in more than 32 ways besides `X-Real-IP`, since they replace every one of them. The legacy `KeepConnectionHeader` option preserves only the literal `Connection` header for backwards compatibility; the other hop-by-hop headers are still stripped. To preserve every hop-by-hop header (not recommended), set `SecurityPolicy.KeepHopByHopHeaders = true`.

When an upstream response cannot be read to its end (a body past the size bound, a timeout, a connection that broke), `Balancer` and the runtime helpers return the error with the response left empty, so none of the upstream's fields go out with it. For a header or trailer section that cannot be read, one larger than the read buffer included, the error says only that, with a hint to increase `ReadBufferSize` where the buffer was too small: fasthttp's own error quotes a part of the section. `errors.As` and `errors.Is` still find it, for a log of your own. A response whose streamed body failed while a `ModifyResponse` hook read it is emptied as well, whatever the hook returns, and the fields the hook set go with the upstream's. Fields meant for the error belong in the error handler. A hook that answers the failed read itself, with a status and a body of its own, keeps the response, the upstream's fields such as `Set-Cookie` and `Cache-Control` included: call `c.Response().Reset()` before you set that answer.

A `ModifyResponse` hook that refuses a response which did arrive, and a handler that does so after `Do`, returns its error with the upstream's response still in place, together with the fields the hook added. The default error handler replaces the status, the `Content-Type` and the body, and every other field of the upstream goes out with the error, a `Location` or a `Set-Cookie` included. Call `c.Response().Reset()` before you return the error, and set the fields the error needs after that.

The response goes out in the HTTP version the client speaks to the proxy, `HTTP/1.1` or [HTTP/2](../api/fiber.md#http2), whichever version the upstream answered in, since an intermediary must send its own version in what it forwards ([RFC 9112 §2.3](https://www.rfc-editor.org/rfc/rfc9112#section-2.3)). `c.Response().Header.Protocol()` therefore reads `HTTP/1.1` in `ModifyResponse` and after `Do`; the upstream's reason phrase is kept.

The proxy does not switch protocols, so WebSocket and other upgraded connections cannot be proxied through it: the connection to the client keeps carrying HTTP/1.1. An upstream that answers `101 Switching Protocols`, or with a status below 100, is therefore answered with `502 Bad Gateway` and none of its fields, before `ModifyResponse` runs, instead of being relayed, as is one whose status is past 599, which no status class covers ([RFC 9110 §15](https://www.rfc-editor.org/rfc/rfc9110#section-15)). This holds with `KeepHopByHopHeaders` set, which sends the client's `Upgrade` to the upstream. A relayed `101` would announce a switch that never happens, and a reverse proxy in front that starts tunneling on one would hand its client a raw connection to the application. A `2xx` answer to a `CONNECT` request announces a tunnel in the same way ([RFC 9110 §9.3.6](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.6)), so it is answered with `502 Bad Gateway` as well; any other answer to a `CONNECT`, which the proxy forwards as an ordinary request, is relayed.

The fields a client sends in the trailer section of a chunked request are dropped together with `Trailer`, as [RFC 9112 §7.1.2](https://www.rfc-editor.org/rfc/rfc9112#section-7.1.2) lets a recipient that removes the chunked coding do, instead of reaching the upstream as header lines: whatever screened the header section in front of this hop never saw them. Fiber drops them as the request arrives or, for a body streamed with `StreamRequestBody`, once that body has been read, including while the proxy forwards it. A header line sharing a name with a trailer field is kept. A streamed body whose trailer section names more than 16 fields also fails to read, which answers a request whose body the proxy reads with `431 Request Header Fields Too Large`. The trailer section of an upstream's chunked response is dropped the same way, whether its fields were announced in `Trailer` or not: the proxy answers with a sized body, which carries no trailer section, and a recipient must not merge trailer fields into the header section ([RFC 9110 §6.5.1](https://www.rfc-editor.org/rfc/rfc9110#section-6.5.1)); a response whose trailer section names more than 16 fields is answered with `502 Bad Gateway`. The section is gone before `ModifyResponse` runs and before `Do` or `Forward` return, so neither a hook nor a handler reads a trailer field of the upstream's response. A client that streams response bodies (`StreamResponseBody`, or a response whose `StreamBody` is set) receives the section only once the body has been read, after that point; the proxy reads such a body from a response of its own, which keeps the section, so it reaches neither the hook nor the client. It is discarded whatever its size: the limit of 16 fields applies to the names announced in the header section, which the proxy sees before it answers, not to fields that only arrive with the body. All of this holds with `KeepHopByHopHeaders` set.

The names a client lists in `Connection` are removed from the request as it was received, with one intentional exception to RFC 9110 §7.6.1: the forwarding headers `X-Real-IP`, `Forwarded`, and every `X-Forwarded-*` header stay. They tell the upstream about the client as this hop saw it, and an upstream that trusts the gateway acts on them, so they are the gateway's to write and not the client's to have removed. `Balancer`, `Forward`, `DomainForward`, and `BalancerForward` write `X-Real-IP` only after the listing has been applied, and the exception also covers a forwarding header your application sets before the proxy runs, including `X-Real-IP` set by hand before `Do`. A client loses nothing by it: a forwarding header it sends is forwarded whenever `Connection` does not name it.

`Early-Data` stays as well when `Connection` names it: an intermediary must not remove it, and it must not be listed there ([RFC 8470 §5.1](https://www.rfc-editor.org/rfc/rfc8470#section-5.1)). The proxy sets it to `1` for a request that an HTTP/3 server in front of `adaptor.FiberApp` got as early data, so that the upstream can refuse it.

A header sent on several lines keeps its lines in the order they were sent, which a proxy must not change ([RFC 9110 §5.3](https://www.rfc-editor.org/rfc/rfc9110#section-5.3)): a client's `Via`, `Cache-Control` or `X-Forwarded-For` lines reach the upstream in the order they were received, and an upstream's `WWW-Authenticate`, `Link` or `Vary` lines reach the client in the order it sent them, as its `Set-Cookie` lines do, also when lines between them are removed (the strip above, a field `ModifyRequest` deletes, or the fields a `DoRedirects` hop drops). For a forwarding header, such as a client's `X-Forwarded-For` followed by the line a front proxy appended, and for `X-Url-Scheme`, a line your application added or changed follows the received ones, since an upstream that trusts the last entry decides by their order. A request carrying more than 64 forwarding lines, the `X-Real-IP` line the proxy writes included, is refused with `431 Request Header Fields Too Large`.

The `Cookie` lines reach the upstream as the client sent them, with the quotes around a value and with a cookie that `c.Cookies` leaves out because its value holds a quote or a backslash, unless middleware in front changed a cookie. An upstream that relies on a cookie this hop checked should check it itself, as it may read another value from the same lines. Behind the [cache](./cache.md) middleware they arrive as its keys hold them.

:::caution Headers set before the proxy runs
Any other header your application adds to the request before the proxy handler runs (in an earlier middleware, or before calling `Do`) is part of the received request as far as the `Connection` listing is concerned, and a client can have it removed by naming it there. Set headers meant for the upstream in `Balancer`'s `ModifyRequest`, which runs after the listing has been applied.
:::

### Via header

The proxy does not add itself to `Via`. This is an intentional deviation from [RFC 9110 §7.6.3](https://www.rfc-editor.org/rfc/rfc9110#section-7.6.3), which has a gateway send the field in each request it forwards: some upstreams treat a request that carries it differently, and nginx by default stops compressing its responses to one ([`gzip_proxied`](https://nginx.org/en/docs/http/ngx_http_gzip_module.html#gzip_proxied)). A `Via` field a message already carries is forwarded unchanged. To add the proxy to the chain, set the field in `ModifyRequest`, and in `ModifyResponse` for the response, where the field is optional:

```go
app.Use(proxy.Balancer(proxy.Config{
    Servers: []string{"http://localhost:3001"},
    ModifyRequest: func(c fiber.Ctx) error {
        // The version the client sent the request in: "1.1", or "2" over HTTP/2
        c.Request().Header.Add(fiber.HeaderVia, strings.TrimPrefix(c.Protocol(), "HTTP/")+" gateway")
        return nil
    },
    ModifyResponse: func(c fiber.Ctx) error {
        c.Response().Header.Add(fiber.HeaderVia, "1.1 gateway") // the proxy asks the upstream over HTTP/1.1
        return nil
    },
}))
```

### TLS minimum version

`Config.TLSConfig` is cloned with `MinVersion: tls.VersionTLS12` if no minimum is configured, so deprecated TLS versions cannot be negotiated by accident.

### Upstream protocol

The request reaches the upstream as HTTP/1.1, whatever protocol the inbound request used. A protocol token inherited from it, such as `HTTP/2` behind the `net/http` adaptor, is reset so that the request line stays valid.

:::caution Upstream connections are shared by all clients
The proxy keeps upstream connections open and sends the requests of any client over them. An upstream must therefore read or discard the body of every request, a `GET` or `HEAD` included, before it reads the next one ([RFC 9112 §9.3](https://www.rfc-editor.org/rfc/rfc9112#section-9.3)): one that leaves it unread takes the body for another request. For an upstream that does, call `c.Request().SetConnectionClose()` in `ModifyRequest`, which gives each request a connection of its own. Authentication that is bound to the connection, such as NTLM or Negotiate, does not work through the proxy: the requests of other clients would run on the connection one client signed in on.
:::

The upstream's response replaces the whole response: headers a handler or middleware set before the proxy ran, such as `Cache-Control: no-store`, `Vary` or a `Set-Cookie`, do not go out unless the upstream sends them too. A value read from one of them before keeps what was read. Set them again in `ModifyResponse`, or after `Do` returns.

### Response body size, timeouts and connection caps

`Config.MaxResponseBodySize` (default 100 MiB, a negative value for none) bounds upstream response bodies to protect against memory exhaustion. A body the proxy streams, a response set to stream with `c.Response().StreamBody` or one read by a client that streams, is held to it as well, which fasthttp does not do for a stream (set `c.Response().StreamBodyIf` too to stream only the responses it returns `true` for; the others are buffered, except that with a `Config.Client` and a `Config.MaxResponseBodySize` you set, a body that declares no length is streamed regardless, so that the bound holds): a body that declares more is refused before any of it is sent, and one that passes the bound without declaring its length ends the response early. The choice to stream stays when an exchange fails, so a handler that sets it and then tries another upstream gets that response streamed and bounded as well. A `ModifyResponse` hook that reads a streamed body into memory takes in no more than the bound: the read fails past it, and `c.Response().Body()` then holds the error's text in place of the body. The request fails with that error, unless the hook sets a response of its own after the read, as one that reads `c.Response().BodyStream()` itself can on seeing `fasthttp.ErrBodyTooLarge`. The same goes, with or without a bound, for a streamed body whose read fails because the upstream broke off or did not send the rest in time. A body that is exactly the error's text cannot be told from the failure left in place, so a hook that wants a status of its own returns an error, such as `fiber.ErrRequestEntityTooLarge`. A `Config.Client` keeps the bounds of its own clients for the bodies they buffer. fasthttp applies none to a body a client streams, whatever its `MaxResponseBodySize`, and the default does not apply to a `Config.Client`, so such a body is held only to a `Config.MaxResponseBodySize` you set and is unbounded when you leave it out. `Config.MaxConnsPerHost` (default `1024`) caps concurrent connections per upstream to limit fan-out from a single hot host. `Balancer` also bounds each request with `Config.Timeout` (default one second), or with the time a handler in front of it or `ModifyRequest` sets on the request itself (`c.Request().SetTimeout`).

The runtime helpers (`Do`, `DoRedirects`, `Forward`, `DomainForward` and `BalancerForward`) dispatch through a client that bounds every request: each request, and each hop `DoRedirects` follows, has 30 seconds for the whole exchange, the connect, the write and the read of the response included, in one attempt, and a response body of at most 100 MiB, which the proxy buffers whole or, for a response set to stream, relays up to that size, so an upstream that stalls or streams without end holds neither the handler nor the memory; a transfer that takes longer than the bound fails with it too. `DoTimeout` and `DoDeadline` set the bound of their own request, longer or shorter, and the time they allow, like `Config.Timeout`, covers the connect and the TLS handshake as well, and the lookup before the request, which fails with `fasthttp.ErrTimeout` when that time runs out, as the exchange does. For other bounds, hand the proxy a client with `ReadTimeout`, `WriteTimeout` and `MaxResponseBodySize` set, registered with `proxy.WithClient` or passed per call; it replaces the default client with its bounds, and fasthttp applies a client's read and write timeouts to each attempt it makes. A client that streams response bodies, also one that does so only through its `ConfigureClient` hook or its `Transport`, is held to the `MaxResponseBodySize` of the `Client` as well, which fasthttp ignores for a stream:

```go
proxy.WithClient(&fasthttp.Client{
    NoDefaultUserAgentHeader: true,
    DisablePathNormalizing:   true,
    ReadTimeout:              30 * time.Second,
    WriteTimeout:             10 * time.Second,
    MaxResponseBodySize:      10 << 20, // 10 MiB
})
```

The bound of an exchange also holds the read of a request body the server streams (`StreamRequestBody`). fasthttp reads such a body from the client's connection while it writes the request to the upstream, and its deadline is on the upstream connection, so a client that stops sending would keep that connection out of its pool for as long as it kept its own open, and as many idle clients as `MaxConnsPerHost` would stop the proxy from reaching the upstream. When the time `Config.Timeout`, the default client, `DoTimeout` or `DoDeadline` allow runs out, the proxy ends that read: the request fails with `fasthttp.ErrTimeout`, as it does when the upstream is the one that stalls, the upstream connection is closed, and so is the client's after the answer if it speaks HTTP/1.1: once the time has run out, the server cannot read what may be left of the body. A client of your own that sets only `ReadTimeout` and `WriteTimeout` gives the exchange as a whole no bound, and its `WriteTimeout` does not end a write that waits on the client; with such a client, hold streamed uploads with `DoTimeout` or `DoDeadline`, or set the app's `ReadTimeout`, which bounds the read of every request. The bound is a read deadline on the client's connection, so it also ends a read that reaches the upload through a stream `ModifyRequest` or a handler set around it. A body stream that reads from somewhere else is not held by it: a read of it that stalls keeps the exchange waiting, so give such a source a deadline of its own.

A response body the proxy streams is held in the same way. A client that stops reading keeps the proxy from reading on, so nothing would notice that the time of the exchange has run out, and the upstream connection would stay out of its pool for as long as the client kept its own open. Once that time has passed again since the body began to arrive, the proxy closes the upstream connection, and the response ends with what was read until then. The write to the client still waits until the client reads on or leaves. Set the app's `WriteTimeout` to end that as well, also with a client of your own that gives the exchange no bound.

Over [HTTP/2](../api/fiber.md#http2), the proxy closes the upstream connection of a streamed response as soon as the client leaves, unless the response has a length and a [cache](./cache.md), [idempotency](./idempotency.md) or [limiter](./limiter.md) in front goes by it. A request that still waits for the upstream's answer goes on until that arrives or the time of the exchange has run out, and counts until then for the requests that the client can run at once ([`MaxConcurrentStreams`](../api/fiber.md#maxconcurrentstreams)).

### X-Real-IP spoof prevention

`Balancer`, `Forward`, `DomainForward`, and `BalancerForward` automatically overwrite the `X-Real-IP` header with `c.IP()` before forwarding, so the header carries the address Fiber resolved rather than one the client wrote into it. That address is only as trustworthy as `c.IP()`: with `TrustProxy`, trust only proxies that overwrite the `ProxyHeader` they send, or a client inside a trusted range can still choose it. The address is read from the request as received and written after the `Connection` listing has been applied, and `X-Real-IP` is exempt from that listing, so a client cannot have the header removed by naming it there either (see [hop-by-hop header stripping](#rfc-9110-hop-by-hop-header-stripping)). It follows the client's header lines, as do the headers your application adds, so an upstream that silently drops the lines past a limit of its own may not see them: have it answer `431` instead, or lower the app's [`ReadBufferSize`](../api/fiber.md#config), which bounds the header section a client can send. `Balancer` writes it before `ModifyRequest` runs, so `ModifyRequest` can still set its own value. `DomainForward` only applies the overwrite when the request host matches the configured hostname (matched case-insensitively per RFC 9110 §4.2.3, with or without a port in the `Host` header); non-matching requests are passed on to the next handler unchanged. A configured hostname without a port matches any port. One with a port, such as `example.com:8080` or `[::1]:8080` for an IPv6 literal, matches only that port. A request whose `Host` is another spelling of the configured host, such as the name with a final dot (`example.com.`), an IPv6 address written in another way or a port with a leading zero, is answered with `421 Misdirected Request`: [`hostauthorization`](./hostauthorization.md) admits it as that host, so the handlers behind must not answer it, and it is not forwarded, because a check in front that compares the `Host` as written did not take it for that host. A hostname written with non-ASCII letters is converted to Punycode (`xn--` labels) once when the handler is built, because clients send that form in `Host`. After any of the forwarding helpers returns, the request carries its original URI, `Host` and protocol again (the upstream is always spoken to in HTTP/1.1, whatever version the request arrived with), and a redirect that `DoRedirects` follows leaves its method, body, form and credentials as the client sent them, so middleware running after `Next` still sees that request. The hop-by-hop headers removed before dispatch stay removed, an `Authorization` that fasthttp derives from the user info of the address and a `User-Agent` that the client gives a request that has none (its `Name`, or `fasthttp`) do not stay on the request, and `X-Real-IP` keeps the value written for the upstream.

Two `DomainForward` handlers for `example.com` and `example.com.` do not work side by side: the first one answers the other spelling with `421`. Register the name once, and to serve clients that send the final dot, trim it in a handler in front:

```go
app.Use(func(c fiber.Ctx) error {
    name, port, hasPort := strings.Cut(string(c.Request().Host()), ".:")
    if hasPort {
        name += ":" + port
    }
    c.Request().SetHost(strings.TrimSuffix(name, "."))
    return c.Next()
})
app.Use(proxy.DomainForward("example.com", "http://upstream.internal:8080"))
```

It is the only forwarding header they write: `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`, `Forwarded` and the like reach the upstream as the client sent them, and an upstream that trusts this proxy, such as a Fiber app with `TrustProxy` set for it, takes them for the proxy's word. Have such an upstream read the client address from `X-Real-IP`, and when clients reach this proxy directly, remove the other headers before forwarding and write the ones the upstream may trust, as below. Behind a front proxy that overwrites them, `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto` and `Forwarded` included, they are that proxy's word, so leave them. A proxy that appends to them instead, as many do to `X-Forwarded-For`, keeps the client's entries ahead of its own: the upstream must then use only the entries its proxies added, counting from the right. `Balancer` also passes on the client's `Host`, in lower case, where the other helpers send the upstream's own, so an upstream that builds links from `Host` would use a name the client chose: the recipe answers a host it does not list with `421 Misdirected Request` before anything is forwarded. It checks the `Host` that `Balancer` forwards and takes the scheme from the connection, because with `TrustProxy` set, `c.Host()` and `c.Scheme()` read `X-Forwarded-Host` and `X-Forwarded-Proto` from any peer in a trusted range, a client there included. The loop collects the names as received and deletes them afterwards. It compares them with any punctuation read as `-`, since CGI, WSGI, Rack and FastCGI upstreams read `X_Forwarded_For`, and some CGI servers `X.Forwarded.For`, as `X-Forwarded-For` (see below), so it also catches those spellings and, under `DisableHeaderNormalizing`, other letter cases. It drops `X-Original-URL` and `X-Rewrite-URL` too, which some upstreams route by:

```go
// The client chose Host too, and Balancer forwards it: list your host names as
// clients send them, port included (letter case does not matter)
allowedHosts := []string{"example.com", "www.example.com"}

app.Use(proxy.Balancer(proxy.Config{
    Servers: []string{"http://localhost:3001"},
    // The upstream runs on this host, which the default policy refuses
    SecurityPolicy: &proxy.SecurityPolicy{AllowPrivateIPs: true},
    // Edge proxy only: refuse other hosts, drop the forwarding headers the client sent
    ModifyRequest: func(c fiber.Ctx) error {
        // The Host that Balancer forwards, not c.Host(): see above
        host := string(c.URI().Host())
        i := slices.IndexFunc(allowedHosts, func(allowed string) bool { return utils.EqualFold(allowed, host) })
        if i < 0 {
            return fiber.ErrMisdirectedRequest // nothing has been forwarded yet
        }
        // The scheme of this connection, not c.Scheme()
        scheme := "http"
        if c.RequestCtx().IsTLS() {
            scheme = "https"
        }
        h := &c.Request().Header
        var names []string
        for k := range h.All() {
            name := string(k)
            n := strings.Map(func(r rune) rune {
                if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
                    return r
                }
                return '-'
            }, strings.ToLower(name))
            if strings.HasPrefix(n, "x-forwarded-") || n == "forwarded" || n == "x-url-scheme" ||
                n == "x-original-url" || n == "x-rewrite-url" {
                names = append(names, name)
            }
        }
        for _, name := range names {
            h.Del(name)
        }
        h.Set(fiber.HeaderXForwardedHost, allowedHosts[i])
        h.Set(fiber.HeaderXForwardedProto, scheme)
        return nil
    },
}))
```

They also drop the headers named `X-Real-IP` with `_` or other punctuation in place of a `-`, in any case, such as `X_Real_IP` or `X.Real.IP`: an upstream served through CGI, WSGI, Rack or FastCGI reads the first as the same `HTTP_X_REAL_IP` ([RFC 3875 §4.1.18](https://www.rfc-editor.org/rfc/rfc3875#section-4.1.18)), and some CGI servers read any punctuation that way. A request with more than 32 of them is answered with `431 Request Header Fields Too Large`. Every helper answers `400 Bad Request` to a field name that is not a token ([RFC 9110 §5.1](https://www.rfc-editor.org/rfc/rfc9110#section-5.1)), such as `X Y`, which an upstream may take for the end of the header section. A `TRACE` or `OPTIONS` request is forwarded with its `Max-Forwards` counted down, and one with `Max-Forwards: 0` is not forwarded ([RFC 9110 §7.6.2](https://www.rfc-editor.org/rfc/rfc9110#section-7.6.2)): the proxy answers it as the final recipient. A `TRACE` is answered with `501 Not Implemented`, since the proxy reflects no request, and an `OPTIONS` with `200 OK`, `Content-Length: 0` ([RFC 9110 §9.3.7](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.7)) and an `Allow` header that lists the app's [`RequestMethods`](../api/fiber.md#requestmethods), whatever routes are registered. That answer is the app's own: headers set before the proxy ran stay on it, and `ModifyResponse` does not run. A `TRACE` that carries content, which a client must not send ([RFC 9110 §9.3.8](https://www.rfc-editor.org/rfc/rfc9110#section-9.3.8)), is answered with `400 Bad Request` instead of being forwarded. A `Max-Forwards` too large for an `int` goes out as the largest value the proxy supports; one that is not a number is forwarded as received, and so is the field on any other method. Once the exchange is over the request carries `Max-Forwards` as it was received again, as it does its `Host` and URI, so a handler that calls `Do` again after an error, against another upstream, forwards the value counted down once, not twice.

When using `Do`, `DoRedirects`, `DoDeadline`, or `DoTimeout` directly, the `X-Real-IP` header is not set automatically; set it manually if needed:

```go
ip := c.IP()
c.Request().Header.Del("X-Real-IP")
c.Request().Header.Add("X-Real-IP", ip)
```

`Set` alone is not enough here. It replaces the first field line with that name
and leaves any others in place, so a client that sends `X-Real-IP` twice keeps
one of its own values on the wire, and the upstream, which may read the last
line or join the pair per RFC 9110 §5.2, attributes the request to an address
the client chose. Delete first so exactly one line survives. Resolve `c.IP()`
before the delete as well: with `Config.ProxyHeader` set to `X-Real-IP`, `c.IP()`
reads the very header being replaced. The line you write survives a client
listing `X-Real-IP` in `Connection`, as the forwarding headers are exempt from
that listing.

:::caution With `DisableHeaderNormalizing`, delete every spelling

`Del` matches the stored key byte for byte. That finds every line while Fiber
canonicalizes header names, which is the default. Under
[`DisableHeaderNormalizing`](../api/fiber.md#config), though, the store keeps the
spelling the client sent, and lower case is what HTTP/2 and HTTP/3 put on the
wire. `Del("X-Real-IP")` then leaves a client-sent `x-real-ip` untouched and the
`Add` lands beside it, which is the pair the delete exists to prevent.

The middleware's own `Balancer`, `Forward`, `DomainForward` and `BalancerForward` handle
this. Doing it by hand takes one pass to collect the spellings and another to
remove them, since deleting while iterating the store is not safe:

```go
ip := c.IP()
h := &c.Request().Header

var spellings []string
for k := range h.All() {
    if utils.EqualFold(utils.UnsafeString(k), "X-Real-IP") {
        spellings = append(spellings, string(k))
    }
}
for _, name := range spellings {
    h.Del(name)
}

h.Add("X-Real-IP", ip)
```

`utils` here is `github.com/gofiber/utils/v2`.

:::

### Request target

`Balancer`, `DomainForward` and `BalancerForward` forward the path the router matched, `c.Path()`, followed by the query (for `DomainForward` and `BalancerForward`, any query configured on the upstream base URL is sent before the client's query when `SecurityPolicy.AllowQueryMerge` is enabled). They do not forward the request line as it arrived. The two differ, and the difference is what an attacker uses: fasthttp's normalization of the raw request line decodes `%2F` into a separator and merges repeated slashes, so `/public/..%2Fadmin/secret` and `//admin/secret` used to reach the upstream as `/admin/secret`, a path no middleware mounted on `/admin` had seen. Routed, they stay `/public/..%2Fadmin/secret` and `//admin/secret`, and by default the proxy refuses to forward either, since an upstream that decodes `%2F` or merges `//` would read them as `/admin/secret` as well. Dot segments are resolved before matching, so `/public/../admin/secret` runs the `/admin` middleware and is forwarded as `/admin/secret`. An escape of an unreserved character is decoded (`%41` becomes `A`) and every other escape is kept as sent. A byte a path may not carry raw ([RFC 3986 Section 3.3](https://www.rfc-editor.org/rfc/rfc3986#section-3.3)), such as `|`, `{`, `"` or a byte of UTF-8, and a stray `%` reach the upstream only as their escapes: the path to send is `/%C3%BCber`, which is what browsers send for `/über`, or `/100%25`, and the raw spelling is answered with `400 Bad Request` unless `UnescapePath` is set (see below); the sub-delims (`!$&'()*+,;=`), `:` and `@` stay raw, a `;` only under `SecurityPolicy.AllowPathParameters` (see below). With `UnescapePath` enabled the decoded path is escaped again segment by segment, so a separator that came from `%2F` is forwarded as the separator the router matched it as, and a `;`, which the router then takes for part of a name, as `%3B`.

The client's query is forwarded byte for byte as sent, so a signed URL keeps its signature (for `DomainForward` and `BalancerForward`, any query configured on the upstream base URL is prepended before it when `SecurityPolicy.AllowQueryMerge` is enabled; leave `AllowQueryMerge` disabled (`false`) when forwarding signed URLs whose signature covers the full query string). Only when a handler changed the arguments through `QueryArgs()` is it the changed arguments, as fasthttp serializes them; reading them, as `c.Query()` does, changes nothing. `Balancer` puts the original request line back once the upstream has answered, so `c.OriginalURL()` in a middleware that runs afterwards is unchanged. Arguments a handler changed stay changed once `Balancer`, `Do`, `Forward` or one of their variants has returned: `c.Query()` in a handler that runs afterwards reads them, and a second call forwards them.

- `Balancer` reaches each server with the port and the scheme it was configured with, whichever the request arrived on: an entry without a port is dialed on 80 (`http`) or 443 (`https`), and an `https` server works behind a plain-HTTP listener, as an `http` server does behind a TLS one. With a custom `Config.Client` the `HostClient`s are yours, and so is the scheme they expect: set it on the request in `ModifyRequest`. List them in `LBClient.Clients` before you build the handler: the proxy does not see one joined later with `AddClient`, so set `DisablePathNormalizing` on it yourself, or it decodes `%2F` and merges `//` in the path the router matched.
- `Balancer` dials the configured host and forwards the target as is, so every entry in `Servers` must be a scheme and host only. An entry with a path, userinfo, query or fragment panics at startup with `ErrUpstreamNotOrigin` instead of dropping that part silently, which would have left `http://backend/api` reaching all of the upstream. An entry without a scheme, such as `backend:8080`, is read as `http://backend:8080`, and a lone trailing slash (`http://backend/`) is ignored. `DomainForward` and `BalancerForward` prepend the path of their upstream URL, and the joined path keeps the upstream host pinned in configuration whatever the request contains: `//attacker.example/path`, `@attacker` and `/foo://hijack.example` all stay paths. Both parts keep their escapes as written, so behind `http://backend/my%20app` the target `/pub/..%3B/admin` is forwarded as `/my%20app/pub/..%3B/admin`, not as `/my%20app/pub/..;/admin`.
- `Balancer` forwards an absolute-form request, such as `GET http://public.example/x`, with the host of its request line, whatever its `Host` header says: the server takes the one for the other ([RFC 9112 Section 3.2.2](https://www.rfc-editor.org/rfc/rfc9112#section-3.2.2)), and it is the host `c.Host()` reports and `app.Domain` and `hostauthorization` match. An application that sets another `Host` header before `Balancer` gets `400 Bad Request` for such a request, since a request line must not override what the application set; set the upstream `Host` in `ModifyRequest` instead, which runs after this check. The two hosts are compared without regard to case, and a port that is empty or the default of the scheme counts as none. Only a host name or an IP address, with an optional port, can match: a host that holds an escape or any other byte is refused even when both spell it alike. The same check applies to a `CONNECT` request, whose request line names the host as well.
- `Balancer` answers a request whose `Host` header carries userinfo, such as `svc:pw@backend`, with `400 Bad Request`. fasthttp would read the userinfo as credentials and send them upstream as a `Basic` `Authorization` header, replacing one the application had set.
- `Balancer` also answers `400 Bad Request` for a routed target fasthttp would read as an authority rather than a path: one that begins with `//` and holds `://`, or any target beginning with `//` on a request without a `Host` header. The router never saw such a target as an authority, and it need not have arrived as one: `..` resolution builds `//u:pw@evil.example/a://b` out of `//u:pw@evil.example/a:/x/..//b`, and under `UnescapePath` a decoded `%3A%2F%2F` spells the `://`. Set as the request line, it would hand the upstream a `Host`, and a `Basic` `Authorization` header, taken from the path rather than from the application.
- `Balancer`, `DomainForward` and `BalancerForward` answer `400 Bad Request` for a routed path an upstream could read as another path, one under a prefix whose middleware never ran for it. That is a path holding:
  - an escaped slash (`%2F`) or an empty segment (`//`). An upstream that decodes `%2F` into a separator or merges repeated slashes before it matches routes, as a `net/http` file server or a fasthttp server does, would map `/public/..%2Fadmin/secret`, `/admin%2Fsecret` and `//admin/secret` to `/admin/secret`. An upstream that keeps both as sent can be reached with `SecurityPolicy.AllowAmbiguousSlashes`, described below.
  - a backslash, raw or escaped as `%5C`. WHATWG URL parsers, as in Node.js, Bun, Deno and Cloudflare Workers, and IIS read it as a separator, so `/admin\secret` and `/public/..%5Cadmin/secret` would reach `/admin`.
  - a path parameter, a `;` in any segment, such as `/admin;x/secret`, `/admin;/secret`, `/;/admin/secret` or `/public/..;/admin/secret`. Servlet containers such as Tomcat and Jetty strip the parameters from every segment before they match routes and resolve dot segments, so each of these would reach `/admin/secret`. A `;` in the query is no path parameter, and a client that means a literal `;` in a name can send it as `%3B`, which is forwarded as sent, except behind a custom `BalancingClient` (see below). An upstream that relies on `;jsessionid` can be reached with `SecurityPolicy.AllowPathParameters`, described below.
  - an escape of an unreserved character, such as `%2e` or `%70`. The router decodes every such escape when it normalizes a path, so one still in `c.Path()` can only have been forged by a stray `%`, and an upstream decoding it again would serve a name no middleware matched.
  - a byte a path may not carry raw, such as `|`, `[`, `{`, `"`, `^` or a byte of UTF-8, or a `%` that begins no escape, unless `UnescapePath` is set. The router matches the raw and the escaped spelling (`/über` and `/%C3%BCber`, `/a|b` and `/a%7Cb`) as different paths, and only the escaped one can be forwarded, so mount a middleware that guards such a name on that spelling and have a `c.Path(...)` rewrite write it escaped (`/My%20Docs/$1`). The authority form of a `CONNECT` request is judged the same way: `CONNECT [::1]:443`, routed as `/[::1]:443`, is refused, and `CONNECT example.com:443` is forwarded, though a `2xx` answer to it is not relayed, since the proxy [does not tunnel](#rfc-9110-hop-by-hop-header-stripping). With `UnescapePath` the router decodes every escape, the spellings are one path, and it is forwarded escaped.

  To forward such a target regardless, build it from `c.Path()` as described below and call `Do`, which keeps every escape of the target it is given and escapes only the bytes a path cannot hold raw, such as `|` as `%7C`. `Do` refuses the dot segments a servlet container can resolve into another path: a dot segment with parameters, such as `/public/..;/admin/secret` or `/public/%2e%2e;x/admin/secret`, and a `..` anywhere after an empty segment or one of parameters alone, such as `/public//../admin/secret` or `/public/;x/../admin/secret`. It returns `fiber.ErrBadRequest` for them: no name needs those spellings, and a servlet container strips the parameters and merges the empty segment before it resolves the dots, so it serves `/admin/secret` for each. The second rule also refuses a `..` that does not climb past that segment, as in `/a//b/c/../d`, which a container serves as `/a/b/d`. `DoRedirects` refuses them in a redirect target too and returns `fiber.ErrBadGateway`, since the `Location` is the upstream's; it resolves the raw dot segments of a `Location` first, so `/public//../admin/secret` is followed as `/public/admin/secret`.
- `SecurityPolicy.AllowAmbiguousSlashes` lets `Balancer`, `DomainForward` and `BalancerForward` forward a path holding `%2F` or `//`, for an upstream that addresses names such as GitLab-style `group%2Fproject` ids or object keys with a doubled slash. Set it on `Config.SecurityPolicy` for `Balancer`, or install it with `proxy.WithSecurityPolicy` for `DomainForward` and `BalancerForward`. Enable it only when every upstream behind the handler keeps `%2F` and `//` as sent: one that decodes `%2F` reads `/a%2F../b` as `/b`. A path parameter still needs `AllowPathParameters`; a backslash, a dot segment with parameters and a forged escape are refused regardless.
- `SecurityPolicy.AllowPathParameters` lets `Balancer`, `DomainForward` and `BalancerForward` forward a path holding path parameters, such as `/cart;jsessionid=x`, for an upstream that relies on `;jsessionid` URL rewriting. Set it where you would set `AllowAmbiguousSlashes`. Enable it only when every upstream behind the handler keeps the `;` as part of the name or checks access itself: one that strips the parameters reads `/admin;x/secret` as `/admin/secret`, a path the middleware on `/admin` in Fiber never matched. A dot segment with parameters (`..;`), behind a raw slash or an escaped one, a backslash and a forged escape are refused regardless. So is a segment made of parameters alone before another segment, such as `/;x/admin`, since it is an empty segment once the parameters are stripped, unless `AllowAmbiguousSlashes` is set as well; at the end of the path, as in `/app/;jsessionid=x`, it only spells the trailing slash and is forwarded. Under `UnescapePath` the setting has no effect: the router reads a `;` as part of the name, and it is forwarded as `%3B`.
- `SecurityPolicy.AllowQueryMerge` lets `DomainForward` and `BalancerForward` preserve and prepend a query string configured on the upstream base URL (for example `http://upstream.example/api?version=1`) before the client's query, joined with `&` like `net/http/httputil.NewSingleHostReverseProxy`. By default (`false`), the client's query replaces the upstream base query, preserving legacy behavior and signed URLs whose signature covers the full query string. When enabled, a key present in both is sent twice (`version=1&version=2`), with the base value first, so an upstream that reads the last value or joins repeats takes the client's value, and one that also splits on `;` reads `a=1;version=2` the same way; do not treat base query parameters as pinned authorization controls. Any base query also rides on every forwarded request and is visible to anything the upstream reflects (such as `Location` redirects or error bodies), so credentials belong in a request header set for the upstream rather than in the upstream URL.
- Under `UnescapePath`, `c.Path()` returns the path decoded, and `c.Path(override)` decodes what it is given: a hook that strips a prefix with the two decodes a `%25` in the rest twice, so strip it with [`rewrite`](./rewrite.md) in front of the proxy, or write a `%` as `%25` before you hand the path back.
- A path override without a leading slash, as a rewrite of `/go/*` to `$1` produces for `/go/http://u:pw@evil.example/x`, is forwarded rooted, as the path `/http://u:pw@evil.example/x`, rather than as the absolute URL a request line would read it as.
- With a custom `Client`, every `*fasthttp.HostClient` among its `Clients` gets `DisablePathNormalizing` set, since a client left normalizing would decode `%2F` into a separator and merge `//` on the way out. Any other `BalancingClient` cannot be told, so with one present `Balancer` answers `400 Bad Request` for a routed target that normalization would change: one holding an empty segment or an escape it would decode into a byte it then writes raw, such as `%3B` or `%40`. An escape of a byte it writes escaped again, such as `%20` or the `%C3%BC` of `/über`, is forwarded.
- `Do`, `Forward`, `DomainForward`, `BalancerForward` and their variants switch path normalization off on the default client, on a client registered with `WithClient` and on every host client a per-call `*fasthttp.Client` creates once the proxy has it. fasthttp applies that setting only to the host client it creates for an upstream, so a per-call client that already reached that upstream before it was handed to the proxy keeps the host client it made then, and that one still normalizes: `/public/..%2Fadmin/secret` would leave it as `/admin/secret`, and `/public/..%3B/admin/secret` as `/public/..;/admin/secret`. Register such a client with `WithClient` before it serves requests, hand the proxy a client used for nothing else, or create the client with `DisablePathNormalizing: true`.

A request the server refused while reading it, such as one declaring a body over `BodyLimit`, is not forwarded by `Balancer`, `Forward`, `DomainForward` or `BalancerForward`: the client is answered by the error handler, so the upstream must not carry it out. `Do` and its variants called from your own `Use` handler do not check this.

A request fasthttp cannot write is answered `400 Bad Request` before a connection to the upstream is taken for it: one without a `Host` on `Balancer`, and a `multipart/form-data` body the server parsed into a form before the handler, as it does unless `DisablePreParseMultipartForm` or `StreamRequestBody` is set, whose boundary [RFC 2046](https://www.rfc-editor.org/rfc/rfc2046#section-5.1.1) does not allow, such as `a@b` or one longer than 70 bytes: fasthttp writes such a form again. A body it did not parse goes out as received. A `Host` listed in `Connection` is kept. The clients the proxy builds, `Balancer`'s and the default one, send a `GET`, `HEAD`, `PUT` or `QUERY` request again only after the connection failed; a client of your own keeps its `RetryIfErr`.

:::caution Upstream normalization
The proxy cannot control what the upstream does with the target beyond what it refuses to forward. `Balancer`, `DomainForward` and `BalancerForward` do not forward a target holding `%2F`, `//`, a backslash, a path parameter (`;`) or a forged escape by default, so an upstream that decodes, merges or strips parameters cannot be handed a path the router did not match through them, nor do they forward the raw spelling of a byte that can only be sent as its escape. An escape of another reserved character, such as `%3B`, `%3F` or `%23`, is forwarded as sent, and so are a segment's case and a trailing dot or space, any of which an upstream on Windows or a case-insensitive filesystem may treat as another name. `Do`, `Forward` and their variants send the target they are given, refusing only the dot segments a servlet container resolves into another path (`..;`, `//..`, `/;x/..`), so a handler that calls them checks the rest itself. Authorize on the upstream as well.
:::

When you build the target for `Do`, `Forward` or their variants yourself, derive it from `c.Path()` and `c.Request().URI().QueryString()` rather than from `c.OriginalURL()`, which is the request line as it arrived, before the router resolved dot segments. Under `UnescapePath`, `c.Path()` is decoded while the upstream reads the target as escaped, so a `%252F` the router decoded to `%2F` would reach it as an escaped slash, and a decoded `?` or `#` would end the path. Escape it with `(&url.URL{Path: c.Path()}).EscapedPath()`, which writes `%` as `%25`, `?` as `%3F` and `#` as `%23`, and then write each `;` as `%3B`: `EscapedPath` leaves it raw, so a decoded `%3B` would reach the upstream as a `;`, which a servlet container reads as the start of path parameters and strips together with the rest of the segment. `DomainForward` and `BalancerForward` escape the routed path that way themselves. Without `UnescapePath`, `c.Path()` keeps a stray `%` that starts no escape, as in `/a%zz`, and a target built from it is no valid URL: `Do` returns `ErrUpstreamHostInvalid` for it, while `DomainForward` and `BalancerForward` forward it as `%25`.

## Examples

Import the middleware package:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/proxy"
)
```

Once your Fiber app is initialized, you can use the middleware as shown:

```go
// Use proxy.WithClient to set a global custom client. It replaces the default
// client and its bounds, so give it timeouts and a response size limit.
proxy.WithClient(&fasthttp.Client{
    NoDefaultUserAgentHeader: true,
    DisablePathNormalizing:   true,
    MaxConnsPerHost:          2048,
    ReadTimeout:              30 * time.Second,
    WriteTimeout:             10 * time.Second,
    MaxResponseBodySize:      10 << 20, // 10 MiB
})

// To reach an HTTPS upstream whose certificate is self-signed or issued by a
// private CA, trust that CA in a client of its own. Don't set
// InsecureSkipVerify: it accepts any certificate, so anyone on the network
// path can stand in for the upstream. Pass the client per call, since it
// trusts only that CA.
caPEM, err := os.ReadFile("upstream-ca.pem")
if err != nil {
    log.Fatal(err)
}
upstreamCAs := x509.NewCertPool()
if !upstreamCAs.AppendCertsFromPEM(caPEM) {
    log.Fatal("no certificate found in upstream-ca.pem")
}
upstreamClient := &fasthttp.Client{
    ReadTimeout:         30 * time.Second,
    WriteTimeout:        10 * time.Second,
    MaxResponseBodySize: 10 << 20, // 10 MiB
    TLSConfig: &tls.Config{
        RootCAs:    upstreamCAs,
        MinVersion: tls.VersionTLS12,
    },
}
app.Get("/status", func(c fiber.Ctx) error {
    return proxy.Do(c, "https://upstream.example.com/status", upstreamClient)
})

// Relax SSRF protection for local development against loopback servers.
// SECURITY: in production, leave AllowPrivateIPs false (the default) and
// list explicit upstream hosts so the proxy cannot be coerced into
// reaching internal services or cloud-metadata endpoints.
// Forward, DomainForward and BalancerForward read this policy on every
// request, so keep it installed while the app serves: the defer below runs
// when the enclosing function returns, so do this in main, not in a helper
// that returns before the app starts.
prev := proxy.WithSecurityPolicy(proxy.SecurityPolicy{
    AllowedSchemes:  []string{"http", "https"},
    AllowPrivateIPs: true,
})
defer proxy.WithSecurityPolicy(prev)

// Forward requests for a specific domain with proxy.DomainForward.
app.Get("/payments", proxy.DomainForward("docs.gofiber.io", "http://localhost:8000"))

// The helpers forward the client's request headers, its Cookie and
// Authorization for this site included. Strip those before a third party
// (see X-Real-IP spoof prevention for DisableHeaderNormalizing)
stripCredentials := func(c fiber.Ctx) error {
    h := &c.Request().Header
    // Collect every spelling first: under DisableHeaderNormalizing, Del
    // matches the name exactly, so a lowercase cookie line would stay
    var names []string
    for k := range h.All() {
        name := string(k)
        if strings.EqualFold(name, fiber.HeaderCookie) || strings.EqualFold(name, fiber.HeaderAuthorization) {
            names = append(names, name)
        }
    }
    for _, name := range names {
        h.Del(name)
    }
    return c.Next()
}

// Forward to a URL using a custom client, which replaces the default client
// and its bounds
app.Get("/gif", stripCredentials, proxy.Forward("https://i.imgur.com/IWaBepg.gif", &fasthttp.Client{
    NoDefaultUserAgentHeader: true,
    DisablePathNormalizing:   true,
    ReadTimeout:              30 * time.Second,
    WriteTimeout:             10 * time.Second,
    MaxResponseBodySize:      10 << 20, // 10 MiB
}))

// Make a proxied request within a handler. Check a parameter before it goes
// into the upstream path: Do passes ..%2F, ; and other escapes on as sent
gifID := regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)
app.Get("/gif/:id", stripCredentials, func(c fiber.Ctx) error {
    id := c.Params("id")
    if !gifID.MatchString(id) {
        return fiber.ErrNotFound
    }
    if err := proxy.Do(c, "https://i.imgur.com/"+id+".gif"); err != nil {
        return err
    }
    // Remove Server header from response
    c.Response().Header.Del(fiber.HeaderServer)
    return nil
})

// Proxy requests while following redirects
app.Get("/proxy", stripCredentials, func(c fiber.Ctx) error {
    if err := proxy.DoRedirects(c, "https://www.google.com", 3); err != nil {
        return err
    }
    // Remove Server header from response
    c.Response().Header.Del(fiber.HeaderServer)
    return nil
})

// Proxy requests while following redirects, and keep an application API key
// from leaving the origin it was sent to
policy := proxy.DefaultSecurityPolicy()
policy.RedirectSensitiveHeaders = []string{"X-Api-Key"}
proxy.WithSecurityPolicy(policy)

app.Get("/items", stripCredentials, func(c fiber.Ctx) error {
    // Delete first, as for X-Real-IP above: Set replaces only one line of a
    // header the client sent twice (see there for DisableHeaderNormalizing)
    c.Request().Header.Del("X-Api-Key")
    c.Request().Header.Set("X-Api-Key", os.Getenv("UPSTREAM_API_KEY"))
    return proxy.DoRedirects(c, "https://api.example.com/items", 3)
})

// Proxy requests and wait up to five seconds before timing out
app.Get("/timeout", func(c fiber.Ctx) error {
    if err := proxy.DoTimeout(c, "http://localhost:3000", time.Second * 5); err != nil {
        return err
    }
    // Remove Server header from response
    c.Response().Header.Del(fiber.HeaderServer)
    return nil
})

// Proxy requests with a deadline one minute from now
app.Get("/deadline", func(c fiber.Ctx) error {
    if err := proxy.DoDeadline(c, "http://localhost", time.Now().Add(time.Minute)); err != nil {
        return err
    }
    // Remove Server header from response
    c.Response().Header.Del(fiber.HeaderServer)
    return nil
})

// Minimal round-robin balancer
app.Use(proxy.Balancer(proxy.Config{
    Servers: []string{
        "http://localhost:3001",
        "http://localhost:3002",
        "http://localhost:3003",
    },
}))

// Keep the Connection header when proxying. Only for an upstream that is the
// final server: the client's Connection line goes upstream too, so a proxy
// behind this one would remove the headers it names, X-Real-IP included
app.Use(proxy.Balancer(proxy.Config{
    Servers: []string{
        "http://localhost:3001",
    },
    KeepConnectionHeader: true,
}))

// Or extend your balancer for customization
app.Use(proxy.Balancer(proxy.Config{
    Servers: []string{
        "http://localhost:3001",
        "http://localhost:3002",
        "http://localhost:3003",
    },
    MaxConnsPerHost: 2048,
    ModifyRequest: func(c fiber.Ctx) error {
        // Balancer has already written X-Real-IP; add what else the upstream needs.
        c.Request().Header.Set("X-Gateway", "edge")
        return nil
    },
    ModifyResponse: func(c fiber.Ctx) error {
        c.Response().Header.Del(fiber.HeaderServer)
        return nil
    },
}))

// Or this way if the balancer is using https and the destination server is only using http.
app.Use(proxy.BalancerForward([]string{
    "http://localhost:3001",
    "http://localhost:3002",
    "http://localhost:3003",
}))


// Make round robin balancer with IPv6 support.
app.Use(proxy.Balancer(proxy.Config{
    Servers: []string{
        "http://[::1]:3001",
        "http://127.0.0.1:3002",
        "http://localhost:3003",
    },
    // Enable TCP4 and TCP6 network stacks.
    DialDualStack: true,
}))
```

## Config

| Property        | Type                                           | Description                                                                                                                                                                                                                        | Default         |
|:----------------|:-----------------------------------------------|:-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|:----------------|
| Next            | `func(fiber.Ctx) bool`                        | Next defines a function to skip this middleware when it returns true.                                                                                                                                                                | `nil`           |
| Servers         | `[]string`                                     | Servers defines a list of `<scheme>://<host>` HTTP servers, which are used in a round-robin manner. Each entry is a scheme and host only; one with a path, userinfo, query or fragment panics at startup with `ErrUpstreamNotOrigin`. An entry without a scheme (`host:port`) is read as `http://host:port`, and a lone trailing slash is ignored. i.e.: "[https://foobar.com](https://foobar.com), [http://www.foobar.com](http://www.foobar.com)"                                                        | (Required unless `Client` is set) |
| ModifyRequest   | `fiber.Handler`                                | ModifyRequest allows you to alter the request. An error it returns is the answer, and a request it ends with `c.Drop()` or `c.End()` is not forwarded either.                                                                                                                                                                                     | `nil`           |
| ModifyResponse  | `fiber.Handler`                                | ModifyResponse allows you to alter the response. It runs on the upstream's response with its trailer section already dropped and, unless the policy keeps them, its hop-by-hop fields stripped. Before it returns an error to refuse the response, call `c.Response().Reset()`, or the upstream's fields go out with the error. | `nil`           |
| Timeout         | `time.Duration`                                | Timeout is the request timeout used when calling the proxy client.                                                                                                                                                                 | 1 second        |
| MaxConnsPerHost | `int`                                          | Maximum number of connections per upstream host. The default proxy client and balancer host clients use this limit unless you override it with `WithClient`, a per-handler client, or `proxy.Config`.                         | `1024`          |
| ReadBufferSize  | `int`                                          | Per-connection buffer size for reading upstream responses. This also limits the maximum response header size: raise it if an upstream sends multi-KB headers. The headers of client requests are limited by [`ReadBufferSize`](../api/fiber.md#readbuffersize) in the app's config instead. | (Not specified) |
| WriteBufferSize | `int`                                          | Per-connection buffer size for writing requests to the upstream.                                                                                                                                                                   | (Not specified) |
| KeepConnectionHeader | `bool` | Keeps the `Connection` header when set to `true`. By default the header is removed to comply with RFC 9110 §7.6.1 and avoid proxy loops. Other hop-by-hop headers are still stripped regardless of this setting. | `false` |
| TLSConfig       | `*tls.Config` | TLS config for the HTTP client. Cloned with `MinVersion: tls.VersionTLS12` when no minimum is set. | `nil`           |
| DialDualStack   | `bool`                                         | Client will attempt to connect to both IPv4 and IPv6 host addresses if set to true.                                                                                                                                                | `false`         |
| Client          | `*fasthttp.LBClient`                           | Client is a custom client when client config is complex. Each `*fasthttp.HostClient` among its `Clients` gets `DisablePathNormalizing` set when the balancer is built, unless it has it set already, in which case it is left alone; see [Request target](#request-target). When it is set, `Servers`, `Timeout`, `MaxConnsPerHost`, `ReadBufferSize`, `WriteBufferSize`, `MaxResponseBodySize`, `TLSConfig` and `DialDualStack` are not used, and its dialers are yours to guard (see [SSRF protection](#ssrf-protection)); a `MaxResponseBodySize` you set still holds a body the client streams, which fasthttp does not bound.                                                                                                                                                                           | `nil`           |
| SecurityPolicy  | `*SecurityPolicy`                              | Overrides the default SSRF, redirect, and hop-by-hop header rules for this balancer. When `nil`, the package-level policy set via `WithSecurityPolicy` is used. Either way it is settled once, when the balancer is built. See [Security](#security).                                          | `nil`           |
| MaxResponseBodySize | `int`                                       | Maximum upstream response body size in bytes, a streamed body included. `0` takes the default of 100 MiB; a negative value removes the bound, as fasthttp's unlimited default does.                                                                                                                                                | `100 << 20`     |

## Default Config

```go
var ConfigDefault = Config{
    Next:                 nil,
    ModifyRequest:        nil,
    ModifyResponse:       nil,
    MaxConnsPerHost:      1024,
    MaxResponseBodySize:  100 << 20,
    Timeout:              fasthttp.DefaultLBClientTimeout,
    KeepConnectionHeader: false,
}
```

`Servers` (or `Client`) is required: `proxy.Balancer()` without a `Config` panics at startup, as `proxy.Balancer(proxy.Config{})` does, and so does a `Client` without `Clients`.

## Default SecurityPolicy

When `Config.SecurityPolicy` is `nil` (and `proxy.WithSecurityPolicy` has not been called), the package falls back to the value returned by `proxy.DefaultSecurityPolicy()`:

```go
// DefaultSecurityPolicy returns the secure-by-default policy.
func DefaultSecurityPolicy() proxy.SecurityPolicy {
    return proxy.SecurityPolicy{
        AllowedSchemes:           []string{"http", "https"},
        RedirectSensitiveHeaders: nil,
        AllowPrivateIPs:          false,
        AllowHTTPSDowngrade:      false,
        KeepHopByHopHeaders:      false,
        AllowAmbiguousSlashes:    false,
        AllowPathParameters:      false,
        AllowQueryMerge:          false,
    }
}
```
