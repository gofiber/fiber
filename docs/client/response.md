---
id: response
title: 📥 Response
description: >-
  Response methods of Gofiber HTTP client.
sidebar_position: 3
---

import MethodIndex from '@site/src/components/method-index';

The `Response` struct in Fiber's HTTP client represents the server's reply and exposes:

- Status code: the HTTP status code returned by the server (e.g., `200 OK`, `404 Not Found`).
- Headers: all HTTP headers returned by the server.
- Body: the response body content, which can be JSON, XML, plain text, or other formats.
- Cookies: any cookies the server sent along with the response.

```go
type Response struct {
    client  *Client
    request *Request

    RawResponse *fasthttp.Response
    cookie      []*fasthttp.Cookie

    respondedHost []byte
    respondedPath []byte
    requestOwned  bool
}
```

:::caution
When the server sends no `Content-Type`, `RawResponse` reports none, and `CopyTo` carries that into the app's response. A handler that relays a response with a body through `resp.RawResponse.CopyTo(c.Response())` or `resp.RawResponse.Header.CopyTo(&c.Response().Header)` then answers without a `Content-Type`, and a browser may sniff the body as HTML. After the copy, call `c.Response().Header.SetNoDefaultContentType(false)` to send `text/plain; charset=utf-8`, or set a type yourself. To follow the app's `DisableDefaultContentType` setting instead, pass `c.App().Config().DisableDefaultContentType` in place of `false`. An empty response, such as a 204, is still sent without a type.

`CopyTo` does not copy a streamed body (see [BodyStream](#bodystream)); read it from `resp.BodyStream()` instead.
:::

Use the index to jump straight to any response method; filter by name:

<MethodIndex itemNoun="methods" placeholder="Filter methods, e.g. json" flat />

## AcquireResponse

**AcquireResponse** returns a new pooled `Response`. Call `ReleaseResponse` when you're done to return it to the pool and limit allocations.

```go title="Signature"
func AcquireResponse() *Response
```

## ReleaseResponse

**ReleaseResponse** puts the `Response` back into the pool. Do not use it after releasing; doing so can trigger data races.

```go title="Signature"
func ReleaseResponse(resp *Response)
```

## Status

**Status** returns the HTTP status message (e.g., `OK`, `Not Found`) associated with the response.

```go title="Signature"
func (r *Response) Status() string
```

## StatusCode

**StatusCode** returns the numeric HTTP status code of the response.

```go title="Signature"
func (r *Response) StatusCode() int
```

## Protocol

**Protocol** returns the HTTP protocol used (e.g., `HTTP/1.1`) for the response. The client is built on fasthttp, which speaks HTTP/1.x only.

```go title="Signature"
func (r *Response) Protocol() string
```

<details>
<summary>Example</summary>

```go title="Example"
resp, err := client.Get("https://httpbin.org/get")
if err != nil {
    panic(err)
}

fmt.Println(resp.Protocol())
```

**Output:**

```text
HTTP/1.1
```

</details>

## Header

**Header** retrieves the value of a specific response header by key. If multiple values exist for the same header, this returns the first one. The returned string is a copy, so it stays valid after the response is released. Only the header section is read: a field the server sent in the trailer section of a chunked response is not a header and is returned by neither `Header` nor `Headers`. Read one with `RawResponse.Header.PeekTrailer`.

```go title="Signature"
func (r *Response) Header(key string) string
```

## Headers

**Headers** returns an iterator over all response headers. Use `maps.Collect()` to convert them into a map if desired. The returned values are only valid until the response is released, so make copies if needed.

```go title="Signature"
func (r *Response) Headers() iter.Seq2[string, []string]
```

<details>
<summary>Example</summary>

```go title="Example"
resp, err := client.Get("https://httpbin.org/get")
if err != nil {
    panic(err)
}

for key, values := range resp.Headers() {
    fmt.Printf("%s => %s\n", key, strings.Join(values, ", "))
}
```

**Output:**

```text
Date => Wed, 04 Dec 2024 15:28:29 GMT
Connection => keep-alive
Access-Control-Allow-Origin => *
Access-Control-Allow-Credentials => true
```

</details>

<details>
<summary>Example with maps.Collect()</summary>

```go title="Example with maps.Collect()"
resp, err := client.Get("https://httpbin.org/get")
if err != nil {
    panic(err)
}

headers := maps.Collect(resp.Headers())
for key, values := range headers {
    fmt.Printf("%s => %s\n", key, strings.Join(values, ", "))
}
```

**Output:**

```text
Date => Wed, 04 Dec 2024 15:28:29 GMT
Connection => keep-alive
Access-Control-Allow-Origin => *
Access-Control-Allow-Credentials => true
```

</details>

## Cookies

**Cookies** returns a slice of all cookies set by the server in this response. The slice is only valid until the response is released, which sets its elements to nil. An attribute the parser cannot read, such as a `Max-Age` that is not an integer or an `Expires` in an unrecognized format, is ignored on its own (RFC 6265 §5.2); the cookie keeps its name, its value and every other attribute rather than being dropped. A value sent in double quotes is returned without them, as `fasthttp` parses it; the [cookie jar](./rest.md#setcookiejar) keeps the quotes, which the server expects back.

```go title="Signature"
func (r *Response) Cookies() []*fasthttp.Cookie
```

<details>
<summary>Example</summary>

```go title="Example"
resp, err := client.Get("https://httpbin.org/cookies/set/go/fiber")
if err != nil {
    panic(err)
}

cookies := resp.Cookies()
for _, cookie := range cookies {
    fmt.Printf("%s => %s\n", string(cookie.Key()), string(cookie.Value()))
}
```

**Output:**

```text
go => fiber
```

</details>

## Body

**Body** returns the raw response body as a byte slice. When streaming is enabled, it reads the stream to its end. It returns `nil` if that fails, because the connection broke or the timeout passed, and `String` returns an empty string. [JSON](#json), [XML](#xml), [CBOR](#cbor) and [Save](#save) return the error, also after `Body` was called.

```go title="Signature"
func (r *Response) Body() []byte
```

## BodyStream

**BodyStream** returns the response body as an `io.Reader`, allowing incremental reading without loading the entire body into memory. This is particularly useful when `Client.SetStreamResponseBody(true)` is enabled.

When streaming is enabled, the underlying stream from fasthttp is returned directly. When streaming is not enabled, a `bytes.Reader` wrapping the body is returned as a fallback.

:::note
When using `BodyStream()`, the response body is consumed as you read. Calling `Body()` afterward may return an empty slice if the stream has been fully read.
:::

```go title="Signature"
func (r *Response) BodyStream() io.Reader
```

<details>
<summary>Example</summary>

```go title="Example"
cc := client.New()
cc.SetStreamResponseBody(true)

resp, err := cc.Get("https://httpbin.org/bytes/1024")
if err != nil {
    panic(err)
}
defer resp.Close()

buf := make([]byte, 256)
total, err := io.CopyBuffer(io.Discard, resp.BodyStream(), buf)
if err != nil {
    panic(err)
}

fmt.Printf("Read %d bytes\n", total)
```

**Output:**

```text
Read 1024 bytes
```

</details>

## IsStreaming

**IsStreaming** returns `true` if the response body is being streamed (i.e., when `Client.SetStreamResponseBody(true)` was set and the underlying transport provided a stream).

```go title="Signature"
func (r *Response) IsStreaming() bool
```

<details>
<summary>Example</summary>

```go title="Example"
cc := client.New()
cc.SetStreamResponseBody(true)

resp, err := cc.Get("https://httpbin.org/get")
if err != nil {
    panic(err)
}
defer resp.Close()

if resp.IsStreaming() {
    fmt.Println("Response is streaming")
    // Use resp.BodyStream() to read incrementally
} else {
    fmt.Println("Response is buffered")
    // Use resp.Body() for direct access
}
```

</details>

## String

**String** returns the response body as a trimmed string.

```go title="Signature"
func (r *Response) String() string
```

## JSON

**JSON** unmarshals the response body into the provided variable `v` using JSON. `v` should be a pointer to a struct or a type compatible with JSON unmarshal. It uses the client's JSON unmarshaler, `encoding/json` unless replaced with [SetJSONUnmarshal](./rest.md#setjsonunmarshal), and returns `ErrClientNil` for a response that has no client, such as one from `AcquireResponse`. `XML` and `CBOR` behave the same way.

```go title="Signature"
func (r *Response) JSON(v any) error
```

<details>
<summary>Example</summary>

```go title="Example"
type Body struct {
    Slideshow struct {
        Author string `json:"author"`
        Date   string `json:"date"`
        Title  string `json:"title"`
    } `json:"slideshow"`
}
var out Body

resp, err := client.Get("https://httpbin.org/json")
if err != nil {
    panic(err)
}

if err = resp.JSON(&out); err != nil {
    panic(err)
}

fmt.Printf("%+v\n", out)
```

**Output:**

```text
{Slideshow:{Author:Yours Truly Date:date of publication Title:Sample Slide Show}}
```

</details>

## XML

**XML** unmarshals the response body into the provided variable `v` using XML decoding, with the client's XML unmarshaler ([SetXMLUnmarshal](./rest.md#setxmlunmarshal)).

```go title="Signature"
func (r *Response) XML(v any) error
```

## CBOR

**CBOR** unmarshals the response body into `v` using CBOR decoding, with the client's CBOR unmarshaler ([SetCBORUnmarshal](./rest.md#setcborunmarshal)).

```go title="Signature"
func (r *Response) CBOR(v any) error
```

## Save

**Save** writes the response body to a file or an `io.Writer`. If `v` is a string, it interprets it as a file path, creates the file (and directories if needed), and writes the response to it. If `v` is an `io.Writer`, it writes directly to it and, when the copy succeeds, closes it if it also implements `io.Closer`, as an `*os.File` does. Any other type of `v` returns `ErrNotSupportSaveMethod`. With response streaming enabled, the body is copied from the stream, so it cannot be read again afterward.

```go title="Signature"
func (r *Response) Save(v any) error
```

If copying a streamed body fails, subsequent calls to `Save` return the error before opening the destination. Make a new request to retry the download.

## Reset

**Reset** clears the `Response` object, making it ready for reuse by `ReleaseResponse`.

```go title="Signature"
func (r *Response) Reset()
```

## Close

**Close** releases the `Response` back to its pool, along with the `Request` when the client created it for this call (`Client.Get` and the other REST helpers). A `Request` you acquired yourself, with `AcquireRequest` or `Client.R()`, stays yours to release with `ReleaseRequest`.

:::warning
After calling `Close`, any attempt to use the response, or a request it released, may result in data races or undefined behavior. Ensure all processing is complete before closing.
:::

```go title="Signature"
func (r *Response) Close()
```
