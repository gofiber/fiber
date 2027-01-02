package client

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
)

// clientTestBResponse returns a pooled response that is released when the test ends.
func clientTestBResponse(t *testing.T) *Response {
	t.Helper()
	return clientTestPooled(t, AcquireResponse, ReleaseResponse)
}

// clientTestBGet serves routes from a fresh test server and returns the response to
// a GET for url, sent through a client that dials that server. The response is
// closed, and then the server stopped, when the test ends.
func clientTestBGet(t *testing.T, routes func(app *fiber.App), url string) *Response {
	t.Helper()

	resp, err := AcquireRequest().SetClient(clientTestAClient(t, routes)).Get(url)
	require.NoError(t, err)
	t.Cleanup(resp.Close)

	return resp
}

// clientTestBClientGet returns the response to client.Get(url, cfg...), unlike
// [clientTestBGet] sent as a request the client owns. The response is closed when
// the test ends.
func clientTestBClientGet(t *testing.T, client *Client, url string, cfg ...Config) *Response {
	t.Helper()

	resp, err := client.Get(url, cfg...)
	require.NoError(t, err)
	t.Cleanup(resp.Close)

	return resp
}

// clientTestBServe returns the response to a GET for a route that answers with
// body, sent and received as a stream when stream is set. The response is closed
// when the test ends.
//
//nolint:revive // flag-parameter: stream picks how both ends exchange the body, the property under test
func clientTestBServe(t *testing.T, body string, stream bool) *Response {
	t.Helper()

	client := clientTestAClient(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error {
			if stream {
				return c.SendStream(bytes.NewReader([]byte(body)))
			}
			return c.SendString(body)
		})
	})
	return clientTestBClientGet(t, client.SetStreamResponseBody(stream), "http://example.com/")
}

// clientTestBRequireStream requires resp to have a body stream that reads want.
// msgAndArgs describe the stream check.
func clientTestBRequireStream(t *testing.T, resp *Response, want string, msgAndArgs ...any) {
	t.Helper()

	stream := resp.BodyStream()
	require.NotNil(t, stream, msgAndArgs...)
	data, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.Equal(t, want, string(data))
}

// Test_Response_Status checks the status text and the status code of a successful
// and of a failing response. Every check has its own server.
func Test_Response_Status(t *testing.T) {
	t.Parallel()
	routes := func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("foo") })
		app.Get("/fail", func(c fiber.Ctx) error { return c.SendStatus(407) })
	}

	for _, tc := range []struct {
		name   string
		url    string
		status string
		code   int
	}{
		{name: "success", url: "http://example", status: "OK", code: 200},
		{name: "fail", url: "http://example/fail", status: "Proxy Authentication Required", code: 407},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t.Run("status", func(t *testing.T) {
				t.Parallel()
				resp := clientTestBGet(t, routes, tc.url)
				require.Equal(t, tc.status, resp.Status())
			})

			t.Run("status code", func(t *testing.T) {
				t.Parallel()
				resp := clientTestBGet(t, routes, tc.url)
				require.Equal(t, tc.code, resp.StatusCode())
			})
		})
	}
}

func Test_Response_CloseUsesSnapshottedRequestOwnership(t *testing.T) {
	t.Parallel()
	req := AcquireRequest()
	resp := AcquireResponse()
	resp.setRequest(req, false)

	// Simulate the caller releasing this request and a helper reusing the pooled
	// object. The stale response must not release the helper's logical request.
	req.clientOwned = true
	resp.Close()
	require.True(t, req.clientOwned)

	ReleaseRequest(req)
}

func Test_Response_Protocol(t *testing.T) {
	t.Parallel()
	t.Run("http", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, func(app *fiber.App) {
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("foo") })
		}, "http://example")

		require.Equal(t, "HTTP/1.1", resp.Protocol())
	})

	t.Run("https", func(t *testing.T) {
		t.Parallel()
		_, addr, clientTLSConf := clientAStartTLS(t, func(c fiber.Ctx) error { return c.SendString(c.Scheme()) })

		client := New()
		resp, err := client.SetTLSConfig(clientTLSConf).Get("https://" + addr)

		require.NoError(t, err)
		require.Equal(t, clientTLSConf, client.TLSConfig())
		require.Equal(t, fiber.StatusOK, resp.StatusCode())
		require.Equal(t, "https", resp.String())
		require.Equal(t, "HTTP/1.1", resp.Protocol())

		resp.Close()
	})
}

func Test_Response_Header(t *testing.T) {
	t.Parallel()
	resp := clientTestBGet(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error {
			c.Response().Header.Add("foo", "bar")
			return c.SendString("helo world")
		})
	}, "http://example.com")

	require.Equal(t, "bar", resp.Header("foo"))
}

// A response that sent no Content-Type field reports none, not the
// "text/plain; charset=utf-8" fasthttp puts in a header it writes itself.
func Test_Response_Header_NoContentType(t *testing.T) {
	t.Parallel()
	resp := clientTestBGet(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })
	}, "http://example.com")

	require.Equal(t, fiber.StatusNoContent, resp.StatusCode())
	require.Empty(t, resp.Header(fiber.HeaderContentType))
	require.NotContains(t, maps.Collect(resp.Headers()), fiber.HeaderContentType)
	require.Empty(t, resp.RawResponse.Header.ContentType())
}

func Test_Response_Header_SetCookie(t *testing.T) {
	t.Parallel()
	const raw = "HTTP/1.1 200 OK\r\nSet-Cookie: a=1; Path=/\r\nSet-Cookie: b=2; Path=/; HttpOnly\r\nContent-Length: 0\r\n\r\n"
	resp := clientTestBResponse(t)
	require.NoError(t, resp.RawResponse.Read(bufio.NewReader(strings.NewReader(raw))))

	require.Equal(t, "a=1; Path=/", resp.Header("Set-Cookie"))
	require.Equal(t, "a=1; Path=/", resp.Header("set-cookie"))
}

// A field of the trailer section is not a header (RFC 9110 Section 6.5.1):
// fasthttp's Peek and PeekAll fall through to that section, Header and Headers do not.
func Test_Response_Header_TrailerSection(t *testing.T) {
	t.Parallel()
	const raw = "HTTP/1.1 200 OK\r\nX-Role: user\r\nX-Plain: plain\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"2\r\nok\r\n0\r\nX-Verified: yes\r\nX-Role: admin\r\nServer: trailer\r\n\r\n"

	requireHeaderSection := func(t *testing.T, resp *Response) {
		t.Helper()
		require.Empty(t, resp.Header("X-Verified"))
		require.Empty(t, resp.Header("Server"))
		require.Equal(t, "user", resp.Header("x-role"))
		require.Equal(t, "plain", resp.Header("X-Plain"))

		headers := maps.Collect(resp.Headers())
		require.NotContains(t, headers, "X-Verified")
		require.NotContains(t, headers, "Server")
		require.Equal(t, []string{"user"}, headers["X-Role"])
		require.Equal(t, []string{"plain"}, headers["X-Plain"])
	}

	t.Run("buffered body", func(t *testing.T) {
		t.Parallel()
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		require.NoError(t, resp.RawResponse.Read(bufio.NewReader(strings.NewReader(raw))))

		requireHeaderSection(t, resp)
		require.Equal(t, "yes", string(resp.RawResponse.Header.PeekTrailer("X-Verified")))
		require.Equal(t, "admin", string(resp.RawResponse.Header.PeekTrailer("X-Role")))
	})

	t.Run("stream drained while iterating", func(t *testing.T) {
		t.Parallel()
		const late = "HTTP/1.1 200 OK\r\nX-Before: ready\r\nX-Role: user\r\nTransfer-Encoding: chunked\r\n\r\n" +
			"2\r\nok\r\n0\r\nX-Role: admin\r\n\r\n"
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.RawResponse.StreamBody = true
		require.NoError(t, resp.RawResponse.Read(bufio.NewReader(strings.NewReader(late))))

		headers := map[string][]string{}
		for k, v := range resp.Headers() {
			if len(headers) == 0 {
				_, err := io.ReadAll(resp.BodyStream())
				require.NoError(t, err)
			}
			headers[k] = v
		}
		require.Equal(t, "admin", string(resp.RawResponse.Header.PeekTrailer("X-Role")))
		require.Equal(t, []string{"user"}, headers["X-Role"])
	})

	t.Run("names that differ in case, stream drained while iterating", func(t *testing.T) {
		t.Parallel()
		const late = "HTTP/1.1 200 OK\r\nX-Before: ready\r\nX-Test: one\r\nx-test: two\r\nTransfer-Encoding: chunked\r\n\r\n" +
			"2\r\nok\r\n0\r\nX-Test: three\r\n\r\n"
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.RawResponse.Header.DisableNormalizing()
		resp.RawResponse.StreamBody = true
		require.NoError(t, resp.RawResponse.Read(bufio.NewReader(strings.NewReader(late))))

		headers := map[string][]string{}
		for k, v := range resp.Headers() {
			if len(headers) == 0 {
				_, err := io.ReadAll(resp.BodyStream())
				require.NoError(t, err)
			}
			headers[k] = append(v, "appended")
		}
		require.Equal(t, "three", string(resp.RawResponse.Header.PeekTrailer("X-Test")))
		require.Equal(t, []string{"one", "appended"}, headers["X-Test"])
		require.Equal(t, []string{"two", "appended"}, headers["x-test"])
	})

	// Without normalizing, names compare as PeekAll compares them, before and after the section arrives.
	t.Run("names that differ in case", func(t *testing.T) {
		t.Parallel()
		const mixed = "HTTP/1.1 200 OK\r\nX-Test: one\r\nx-test: two\r\nTransfer-Encoding: chunked\r\n\r\n" +
			"2\r\nok\r\n0\r\nX-Test: three\r\n\r\n"
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.RawResponse.Header.DisableNormalizing()
		resp.RawResponse.StreamBody = true
		require.NoError(t, resp.RawResponse.Read(bufio.NewReader(strings.NewReader(mixed))))

		requireApart := func(t *testing.T) {
			t.Helper()
			headers := maps.Collect(resp.Headers())
			require.Equal(t, []string{"one"}, headers["X-Test"])
			require.Equal(t, []string{"two"}, headers["x-test"])
			require.Equal(t, "one", resp.Header("X-Test"))
			require.Equal(t, "two", resp.Header("x-test"))
		}
		requireApart(t)
		_, err := io.ReadAll(resp.BodyStream())
		require.NoError(t, err)
		require.Equal(t, "three", string(resp.RawResponse.Header.PeekTrailer("X-Test")))
		requireApart(t)
	})

	// The section arrives once the stream is drained, and the answers stay the same.
	t.Run("streamed body", func(t *testing.T) {
		t.Parallel()
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.RawResponse.StreamBody = true
		require.NoError(t, resp.RawResponse.Read(bufio.NewReader(strings.NewReader(raw))))

		requireHeaderSection(t, resp)
		require.Empty(t, resp.RawResponse.Header.PeekTrailer("X-Verified"))

		body, err := io.ReadAll(resp.BodyStream())
		require.NoError(t, err)
		require.Equal(t, "ok", string(body))

		requireHeaderSection(t, resp)
		require.Equal(t, "yes", string(resp.RawResponse.Header.PeekTrailer("X-Verified")))
	})
}

func Test_Response_Headers(t *testing.T) {
	t.Parallel()
	resp := clientTestBGet(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error {
			c.Response().Header.Add("foo", "bar")
			c.Response().Header.Add("foo", "bar2")
			c.Response().Header.Add("foo2", "bar")

			return c.SendString("hello world")
		})
	}, "http://example.com")

	headers := make(map[string][]string)
	for k, v := range resp.Headers() {
		headers[k] = append(headers[k], v...)
	}

	require.Equal(t, "hello world", resp.String())

	require.Equal(t, []string{"bar", "bar2"}, headers["Foo"])
	require.Equal(t, []string{"bar"}, headers["Foo2"])

	require.Len(t, headers, 5) // Foo + Foo2 + Date + Content-Length + Content-Type
}

func Test_Response_Headers_RepeatedKey(t *testing.T) {
	t.Parallel()
	values := []string{"1", "2", "3", "4", "5", "6", "7", "8"}
	resp := clientTestBGet(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error {
			for _, v := range values {
				c.Response().Header.Add("X-Multi", v)
			}
			return c.SendString("hello world")
		})
	}, "http://example.com")

	headers := maps.Collect(resp.Headers())

	require.Equal(t, values, headers["X-Multi"])
	require.Len(t, headers, 4) // X-Multi + Date + Content-Length + Content-Type

	seen := 0
	for range resp.Headers() {
		seen++
		if seen == 1 {
			break
		}
	}
	require.Equal(t, 1, seen)
}

func Benchmark_Headers(b *testing.B) {
	server := startTestServer(
		b,
		func(app *fiber.App) {
			app.Get("/", func(c fiber.Ctx) error {
				c.Response().Header.Add("foo", "bar")
				c.Response().Header.Add("foo", "bar2")
				c.Response().Header.Add("foo", "bar3")

				c.Response().Header.Add("foo2", "bar")
				c.Response().Header.Add("foo2", "bar2")
				c.Response().Header.Add("foo2", "bar3")

				return c.SendString("helo world")
			})
		},
	)

	client := New().SetDial(server.dial())

	resp, err := AcquireRequest().SetClient(client).Get("http://example.com")
	require.NoError(b, err)

	b.Cleanup(func() {
		resp.Close()
		server.stop()
	})

	b.ReportAllocs()

	for b.Loop() {
		for k, v := range resp.Headers() {
			_ = k
			_ = v
		}
	}
}

func Test_Response_Cookie(t *testing.T) {
	t.Parallel()
	resp := clientTestBGet(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "foo", Value: "bar"})
			return c.SendString("helo world")
		})
	}, "http://example.com")

	require.Equal(t, "bar", string(resp.Cookies()[0].Value()))
}

func Test_Response_Body(t *testing.T) {
	t.Parallel()
	type cborData struct {
		Name string `cbor:"name"`
		Age  int    `cbor:"age"`
	}
	data := cborData{Name: "foo", Age: 12}

	routes := func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("hello world") })
		app.Get("/json", func(c fiber.Ctx) error { return c.SendString("{\"status\":\"success\"}") })
		app.Get("/xml", func(c fiber.Ctx) error { return c.SendString("<status><name>success</name></status>") })
		app.Get("/cbor", func(c fiber.Ctx) error { return c.CBOR(data) })
	}

	t.Run("raw body", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, routes, "http://example.com")

		require.Equal(t, []byte("hello world"), resp.Body())
	})

	t.Run("string body", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, routes, "http://example.com")

		require.Equal(t, "hello world", resp.String())
	})

	t.Run("json body", func(t *testing.T) {
		t.Parallel()
		type body struct {
			Status string `json:"status"`
		}

		resp := clientTestBGet(t, routes, "http://example.com/json")

		tmp := &body{}
		require.NoError(t, resp.JSON(tmp))
		require.Equal(t, "success", tmp.Status)
	})

	t.Run("xml body", func(t *testing.T) {
		t.Parallel()
		type body struct {
			Name   xml.Name `xml:"status"`
			Status string   `xml:"name"`
		}

		resp := clientTestBGet(t, routes, "http://example.com/xml")

		tmp := &body{}
		require.NoError(t, resp.XML(tmp))
		require.Equal(t, "success", tmp.Status)
	})

	t.Run("cbor body", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, routes, "http://example.com/cbor")

		tmp := &cborData{}
		require.NoError(t, resp.CBOR(tmp))
		require.Equal(t, data, *tmp)
	})
}

// Test_Response_Body_StreamFails checks that the error that ends a streamed body early is
// returned as an error, also by a second read, and that its text is never taken for the body.
func Test_Response_Body_StreamFails(t *testing.T) {
	t.Parallel()
	reads := map[string]func(t *testing.T, resp *Response) error{
		"json": func(_ *testing.T, resp *Response) error { return resp.JSON(new(any)) },
		"xml":  func(_ *testing.T, resp *Response) error { return resp.XML(new(any)) },
		"cbor": func(_ *testing.T, resp *Response) error { return resp.CBOR(new(any)) },
		"save": func(_ *testing.T, resp *Response) error { return resp.Save(io.Discard) },
		"body": func(t *testing.T, resp *Response) error {
			t.Helper()
			require.Empty(t, resp.Body())
			require.Empty(t, resp.String())
			_, err := io.ReadAll(resp.BodyStream())
			return err //nolint:wrapcheck // the test compares it
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp := clientTestBResponse(t)
			resp.setClient(New().SetCBORUnmarshal(cbor.Unmarshal))
			resp.RawResponse.SetBodyStream(io.MultiReader(strings.NewReader(`{"name":"jo`), iotest.ErrReader(io.ErrUnexpectedEOF)), -1)

			require.ErrorIs(t, read(t, resp), io.ErrUnexpectedEOF)
			require.Empty(t, resp.Body())
			require.ErrorIs(t, resp.JSON(new(any)), io.ErrUnexpectedEOF)
		})
	}
}

// Test_Response_Body_StreamFails_Concurrent checks that goroutines may share a response
// whose stream has failed, as they may share one that was read to its end.
func Test_Response_Body_StreamFails_Concurrent(t *testing.T) {
	t.Parallel()
	resp := clientTestBResponse(t)
	resp.setClient(New())
	resp.RawResponse.SetBodyStream(iotest.ErrReader(io.ErrUnexpectedEOF), -1)
	require.Empty(t, resp.Body())

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				if err := resp.JSON(new(any)); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("JSON returned %v", err)
				}
			}
		})
	}
	wg.Wait()
}

func Test_Response_DecodeHelpers_ClientNilSafety(t *testing.T) {
	t.Parallel()
	type payload struct {
		Status string `json:"status" xml:"status" cbor:"status"`
	}

	type decoder struct {
		decode func(resp *Response, v any) error
		name   string
		body   string
	}

	jsonDecoder := decoder{name: "json", decode: (*Response).JSON, body: `{"status":"success"}`}
	xmlDecoder := decoder{name: "xml", decode: (*Response).XML, body: `<payload><status>success</status></payload>`}

	t.Run("client nil returns exported error without panic", func(t *testing.T) {
		t.Parallel()
		// The body is not valid CBOR, so ErrClientNil also shows that a nil client is
		// reported before the body is decoded.
		cborDecoder := decoder{name: "cbor", decode: (*Response).CBOR, body: "not-cbor"}

		for _, tc := range []decoder{jsonDecoder, xmlDecoder, cborDecoder} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				resp := clientTestBResponse(t)
				resp.RawResponse.SetBodyString(tc.body)

				decoded := payload{}
				require.NotPanics(t, func() { require.ErrorIs(t, tc.decode(resp, &decoded), ErrClientNil) })
			})
		}
	})

	t.Run("decode helpers still work with client", func(t *testing.T) {
		t.Parallel()
		cborBody, err := New().CBORMarshal()(payload{Status: "success"})
		require.NoError(t, err)
		cborDecoder := decoder{name: "cbor", decode: (*Response).CBOR, body: string(cborBody)}

		for _, tc := range []decoder{jsonDecoder, xmlDecoder, cborDecoder} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				resp := clientTestBResponse(t)
				resp.setClient(New())
				resp.RawResponse.SetBodyString(tc.body)

				decoded := payload{}
				require.NoError(t, tc.decode(resp, &decoded))
				require.Equal(t, "success", decoded.Status)
			})
		}
	})
}

// closableStream fails a read once it is closed, as a body streamed by fasthttp does.
type closableStream struct {
	onRead func()
	closed bool
}

func (s *closableStream) Read(p []byte) (int, error) {
	s.onRead()
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	return copy(p, "first"), nil
}

func (s *closableStream) CloseWithError(error) error {
	s.closed = true
	return nil
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Close ends a download that is being copied, and the pool may have given its Response to another request by then.
func Test_Response_ReusedDuringCopy(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		save              func(resp *Response, reuse func()) error
		reusedWhenReading bool
	}{
		"Save, in a write that fails": {save: func(resp *Response, reuse func()) error {
			return resp.Save(writerFunc(func([]byte) (int, error) {
				reuse()
				return 0, io.ErrShortWrite
			}))
		}},
		"Save, in a write that succeeds": {save: func(resp *Response, reuse func()) error {
			return resp.Save(writerFunc(func(p []byte) (int, error) {
				reuse()
				return len(p), nil
			}))
		}},
		"Save, in a read": {reusedWhenReading: true, save: func(resp *Response, _ func()) error {
			return resp.Save(io.Discard)
		}},
		"Body, in a read": {reusedWhenReading: true, save: func(resp *Response, _ func()) error {
			_, err := resp.readBody()
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp := &Response{RawResponse: fasthttp.AcquireResponse()} // not from the pool, which other tests use
			reuse := func() {
				resp.Reset()
				resp.RawResponse.SetBodyStream(strings.NewReader("next"), 4)
			}
			stream := &closableStream{onRead: func() {
				if tc.reusedWhenReading {
					reuse()
				}
			}}
			resp.RawResponse.SetBodyStream(stream, 100)
			require.Error(t, tc.save(resp, reuse))

			var got bytes.Buffer
			require.NoError(t, resp.Save(&got))
			require.Equal(t, "next", got.String())
		})
	}
}

func Test_Response_FailedCopyClosesStream(t *testing.T) {
	t.Parallel()
	resp := clientTestBResponse(t)
	stream := &closableStream{onRead: func() {}}
	resp.RawResponse.SetBodyStream(stream, 100)
	require.ErrorIs(t, resp.Save(&errorWriter{err: io.ErrShortWrite}), io.ErrShortWrite)
	require.True(t, stream.closed)
	_, err := io.ReadAll(resp.BodyStream())
	require.ErrorIs(t, err, io.ErrShortWrite, "the error of the copy, not that of the closed stream")
}

func Test_Response_BodyReplacedAfterFailedCopy(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stream  io.Reader
		replace func(raw *fasthttp.Response)
		fails   bool
	}{
		"bytes":  {stream: strings.NewReader("first"), replace: func(raw *fasthttp.Response) { raw.SetBodyString("other") }},
		"stream": {stream: strings.NewReader("first"), replace: func(raw *fasthttp.Response) { raw.SetBodyStream(strings.NewReader("other"), 5) }},
		"not at all, a stream that cannot be compared": {
			stream: struct {
				io.Reader
				_ []byte
			}{Reader: strings.NewReader("first")},
			replace: func(*fasthttp.Response) {}, fails: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp := clientTestBResponse(t)
			resp.RawResponse.SetBodyStream(tc.stream, 5)
			require.ErrorIs(t, resp.Save(&errorWriter{err: io.ErrShortWrite}), io.ErrShortWrite)
			tc.replace(resp.RawResponse)
			var got bytes.Buffer
			err := resp.Save(&got)
			if tc.fails {
				require.ErrorIs(t, err, io.ErrShortWrite)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "other", got.String())
			require.NoError(t, resp.Save(io.Discard), "a stream that was copied to its end has not failed")
		})
	}
}

func Test_Response_Save(t *testing.T) {
	t.Parallel()
	t.Run("failed write after response reuse leaves the next stream intact", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)
		resp.RawResponse.SetBodyStream(strings.NewReader("first"), 5)
		dst := &errorWriter{err: io.ErrClosedPipe, beforeError: func() {
			// Model Close and immediate reuse without depending on sync.Pool ordering.
			resp.Reset()
			resp.RawResponse.SetBodyStream(strings.NewReader("second"), 6)
		}}
		require.ErrorIs(t, resp.Save(dst), io.ErrClosedPipe)
		var out bytes.Buffer
		require.NoError(t, resp.Save(&out))
		require.Equal(t, "second", out.String())
	})
	t.Run("stream spanning multiple copy buffers", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)
		body := strings.Repeat("data", 20000) + "end"
		resp.RawResponse.SetBodyStream(struct{ io.Reader }{strings.NewReader(body)}, len(body))
		var dst bytes.Buffer
		require.NoError(t, resp.Save(struct{ io.Writer }{&dst}))
		require.Equal(t, body, dst.String())
	})
	t.Run("failed stream copy cannot be retried as a complete download", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)
		// Hide WriterTo to exercise the pooled copy path.
		stream := struct{ io.Reader }{io.MultiReader(strings.NewReader("first"), strings.NewReader("last"))}
		resp.RawResponse.SetBodyStream(stream, 9)
		require.ErrorIs(t, resp.Save(&errorWriter{err: io.ErrClosedPipe}), io.ErrClosedPipe)
		target := filepath.Join(t.TempDir(), "retry.txt")
		require.ErrorIs(t, resp.Save(target), io.ErrClosedPipe)
		require.NoFileExists(t, target)
		_, readErr := resp.BodyStream().Read(make([]byte, 1))
		require.ErrorIs(t, readErr, io.ErrClosedPipe)
		require.Empty(t, resp.Body())
	})
	routes := func(app *fiber.App) {
		app.Get("/json", func(c fiber.Ctx) error { return c.SendString("{\"status\":\"success\"}") })
	}

	t.Run("file path", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, routes, "http://example.com/json")

		// Save creates the missing directory. Not in the source tree: internal/testconventions walks it meanwhile.
		target := filepath.Join(t.TempDir(), "test", "tmp.json")
		require.NoError(t, resp.Save(target))
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		require.JSONEq(t, "{\"status\":\"success\"}", string(data))
	})

	t.Run("io.Writer", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, routes, "http://example.com/json")

		buf := &bytes.Buffer{}

		require.NoError(t, resp.Save(buf))
		require.JSONEq(t, "{\"status\":\"success\"}", buf.String())
	})

	t.Run("io.Copy error when saving to file is surfaced", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)

		resp.RawResponse.SetBodyStream(&errorReader{err: errors.New("copy failure")}, -1)

		target := filepath.Join(t.TempDir(), "out.txt")
		require.ErrorContains(t, resp.Save(target), "failed to write response body to file: copy failure")
	})

	t.Run("io.Copy error when saving to writer is surfaced", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)

		resp.RawResponse.SetBodyString("data")

		require.ErrorContains(t, resp.Save(&errorWriter{err: errors.New("sink closed")}), "failed to write response body to writer: sink closed")
		var retry bytes.Buffer
		require.NoError(t, resp.Save(&retry))
		require.Equal(t, "data", retry.String())
	})

	t.Run("error type", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBGet(t, routes, "http://example.com/json")

		require.Error(t, resp.Save(nil))
	})
}

func Test_Response_BodyStream(t *testing.T) {
	t.Parallel()
	t.Run("basic streaming", func(t *testing.T) {
		t.Parallel()
		clientTestBRequireStream(t, clientTestBServe(t, "streaming data", true), "streaming data")
	})

	t.Run("large response streaming", func(t *testing.T) {
		t.Parallel()
		client := clientTestAClient(t, func(app *fiber.App) {
			app.Get("/large", func(c fiber.Ctx) error {
				data := make([]byte, 1024)
				for i := range data {
					data[i] = byte('A' + i%26)
				}
				return c.SendStream(bytes.NewReader(data))
			})
		}).SetStreamResponseBody(true)

		resp := clientTestBClientGet(t, client, "http://example.com/large")
		bodyStream := resp.BodyStream()
		require.NotNil(t, bodyStream)
		buffer := make([]byte, 256)
		var totalRead []byte
		for {
			n, err := bodyStream.Read(buffer)
			if n > 0 {
				totalRead = append(totalRead, buffer[:n]...)
			}
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
		}
		require.Len(t, totalRead, 1024)
	})

	t.Run("non-streaming response fallback to bytes.Reader", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBServe(t, "regular response body", false)
		require.False(t, resp.IsStreaming())
		clientTestBRequireStream(t, resp, "regular response body")
	})
}

func Test_Response_IsStreaming(t *testing.T) {
	t.Parallel()
	t.Run("streaming disabled", func(t *testing.T) {
		t.Parallel()
		require.False(t, clientTestBServe(t, "regular content", false).IsStreaming())
	})

	t.Run("bodystream always works regardless of streaming state", func(t *testing.T) {
		t.Parallel()
		server := startTestServer(t, func(app *fiber.App) {
			app.Get("/test", func(c fiber.Ctx) error { return c.SendString("test content") })
		})
		defer server.stop()

		client1 := New().SetDial(server.dial()).SetStreamResponseBody(true)
		resp1, err := client1.Get("http://example.com/test")
		require.NoError(t, err)
		defer resp1.Close()
		clientTestBRequireStream(t, resp1, "test content")

		client2 := New().SetDial(server.dial()).SetStreamResponseBody(false)
		resp2, err := client2.Get("http://example.com/test")
		require.NoError(t, err)
		defer resp2.Close()
		require.False(t, resp2.IsStreaming())
		clientTestBRequireStream(t, resp2, "test content")
	})
}

func Test_Response_Save_WriteCloserError(t *testing.T) {
	t.Parallel()
	resp := clientTestBResponse(t)
	resp.RawResponse.SetBodyString("data")
	closeErr := errors.New("failed to flush writer")
	writer := &mockWriteCloser{closeErr: closeErr}
	require.ErrorIs(t, resp.Save(writer), closeErr)
	require.True(t, writer.closed)
	require.Equal(t, "data", writer.buf.String())
}

func Test_Response_Save_Streaming(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		body   string
		stream bool
		toFile bool // save to a file in the test's directory instead of an io.Writer
	}{
		{name: "save streaming response to file", body: "streaming file content", stream: true, toFile: true},
		{name: "save streaming response to io.Writer", body: "streaming writer content", stream: true},
		{name: "save non-streaming response to file using BodyStream", body: "regular file content", toFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := clientTestBServe(t, tc.body, tc.stream)

			var saved string
			if tc.toFile {
				target := filepath.Join(t.TempDir(), "saved.txt")
				require.NoError(t, resp.Save(target))
				data, err := os.ReadFile(target)
				require.NoError(t, err)
				saved = string(data)
			} else {
				var buf bytes.Buffer
				require.NoError(t, resp.Save(&buf))
				saved = buf.String()
			}

			require.Equal(t, tc.body, saved)
		})
	}

	t.Run("save to io.WriteCloser closes writer", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBServe(t, "test content", false)

		mockWriter := &mockWriteCloser{}
		require.NoError(t, resp.Save(mockWriter))
		require.True(t, mockWriter.closed, "Save() should close io.WriteCloser")
		require.Equal(t, "test content", mockWriter.buf.String())
	})
}

// mockWriteCloser is a helper to verify that Save() closes io.WriteCloser
type mockWriteCloser struct {
	closeErr error
	buf      bytes.Buffer
	closed   bool
}

type errorReader struct {
	err error
}

func (m *errorReader) Read(_ []byte) (int, error) {
	return 0, m.err
}

type errorWriter struct {
	beforeError func()
	err         error
}

func (m *errorWriter) Write(_ []byte) (int, error) {
	if m.beforeError != nil {
		m.beforeError()
	}
	return 0, m.err
}

func (m *mockWriteCloser) Write(p []byte) (int, error) {
	return m.buf.Write(p) //nolint:wrapcheck // propagate buffer write error directly for test helper
}

func (m *mockWriteCloser) Close() error {
	m.closed = true
	return m.closeErr
}

// Test_Response_RespondedOrigin covers the fallbacks in the recorded origin.
//
// The host and path are what credit a Set-Cookie to the host that actually
// served the response rather than the one the caller addressed, and the scheme
// decides whether the response may set a Secure cookie. A Response assembled
// outside the normal execution path never has them recorded, and must fall back
// to the request's own URI rather than attributing the cookie to nothing.
func Test_Response_RespondedOrigin(t *testing.T) {
	t.Parallel()
	const asked = "http://asked.example/asked"

	t.Run("nothing recorded falls back", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)

		host, path, secure := resp.respondedOrigin(clientTestCURI(t, asked))
		require.Equal(t, "asked.example", string(host))
		require.Equal(t, "/asked", string(path))
		require.False(t, secure)

		_, _, secure = resp.respondedOrigin(clientTestCURI(t, "https://asked.example/asked"))
		require.True(t, secure, "the fallback's scheme counts as well")
	})

	t.Run("a nil URI records nothing", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)

		resp.setRespondedURI(nil)

		host, path, _ := resp.respondedOrigin(clientTestCURI(t, asked))
		require.Equal(t, "asked.example", string(host), "a nil URI must leave the fallback in place")
		require.Equal(t, "/asked", string(path))
	})

	t.Run("what was recorded wins", func(t *testing.T) {
		t.Parallel()
		served := clientTestCURI(t, "https://served.example/served")
		fallback := clientTestCURI(t, asked)

		resp := clientTestBResponse(t)

		resp.setRespondedURI(served)

		host, path, secure := resp.respondedOrigin(fallback)
		require.Equal(t, "served.example", string(host))
		require.Equal(t, "/served", string(path))
		require.True(t, secure)

		// Reset clears it, so a pooled Response cannot credit the next
		// response to the previous one's origin.
		resp.Reset()
		host, path, secure = resp.respondedOrigin(fallback)
		require.Equal(t, "asked.example", string(host))
		require.Equal(t, "/asked", string(path))
		require.False(t, secure)
	})

	t.Run("a recorded http origin wins over an https fallback", func(t *testing.T) {
		t.Parallel()
		resp := clientTestBResponse(t)

		resp.setRespondedURI(clientTestCURI(t, "http://served.example/served"))

		_, _, secure := resp.respondedOrigin(clientTestCURI(t, "https://asked.example/asked"))
		require.False(t, secure)
	})
}

// Test_Response_RespondedOriginOnlyRecordedForAJar covers where the recorded
// origin comes from. Only the cookie-jar hook reads it, so a client without one
// pays nothing to record it, and the fallback answers with the requested URI.
func Test_Response_RespondedOriginOnlyRecordedForAJar(t *testing.T) {
	t.Parallel()
	server := startTestServer(t, func(app *fiber.App) {
		app.Get("/x", func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "a", Value: "1"})
			return c.SendString("hi")
		})
	})
	t.Cleanup(server.stop)

	t.Run("no jar records nothing", func(t *testing.T) {
		t.Parallel()
		resp, err := New().SetDial(server.dial()).Get("http://example.com/x")
		require.NoError(t, err)
		defer resp.Close()
		require.Empty(t, resp.respondedHost)
		require.Empty(t, resp.respondedPath)
	})

	t.Run("a jar gets the origin", func(t *testing.T) {
		t.Parallel()
		jar := AcquireCookieJar()
		defer jar.Release()
		resp, err := New().SetDial(server.dial()).SetCookieJar(jar).Get("http://example.com/x")
		require.NoError(t, err)
		defer resp.Close()
		require.Equal(t, "example.com", string(resp.respondedHost))
		require.Equal(t, "/x", string(resp.respondedPath))
	})
}

func Test_Response_Reset_PreservesCookieCapacityAndClearsPointers(t *testing.T) {
	t.Parallel()
	resp := clientTestBResponse(t)

	resp.cookie = append(resp.cookie, fasthttp.AcquireCookie(), fasthttp.AcquireCookie())
	beforeCap := cap(resp.cookie)
	require.GreaterOrEqual(t, beforeCap, 2)
	backing := resp.cookie[:beforeCap]

	resp.Reset()

	require.Empty(t, resp.cookie)
	require.Equal(t, beforeCap, cap(resp.cookie), "backing slice capacity should survive Reset for pool reuse")
	for i, c := range backing {
		require.Nil(t, c, "backing array slot %d should be cleared after Reset", i)
	}
}

func Test_Response_Reset_DropsLargeBodyBuffer(t *testing.T) {
	t.Parallel()
	resp := AcquireResponse()
	for size, isKept := range map[int]bool{1024: true, maxPooledBody + 1: false} {
		resp.RawResponse.KeepBodyBuffer = true // so that Reset leaves the buffer here rather than in the pool
		resp.RawResponse.SetBody(make([]byte, size))
		resp.Reset()
		resp.RawResponse.KeepBodyBuffer = true
		resp.RawResponse.AppendBodyString("x")
		require.Equal(t, isKept, cap(resp.RawResponse.Body()) >= size, size)
	}
}
