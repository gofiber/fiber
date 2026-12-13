package fibertest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/memconn"
)

// errRead is what errorReader fails with.
var errRead = errors.New("read failed")

// errorReader is a request body that fails every read.
type errorReader int

func (errorReader) Read([]byte) (int, error) { return 0, errRead }

// prefixCtx is a custom context whose Params prefixes the value, so a response shows
// that the custom context ran.
type prefixCtx struct {
	fiber.DefaultCtx
}

func (c *prefixCtx) Params(key string, _ ...string) string {
	return "prefix_" + c.DefaultCtx.Params(key)
}

// benchRunFor starts a benchmark run of req through app, stopped when tb ends, and
// returns it with its first client.
func benchRunFor(tb testing.TB, app *fiber.App, req *http.Request, cfg BenchmarkConfig) (*benchRun, benchClient) {
	tb.Helper()
	r, err := newBenchRun(app, req, cfg)
	require.NoError(tb, err)
	tb.Cleanup(r.stop)
	c := r.client()
	return r, c
}

// benchResponse runs c n times and returns the response to the last run, as Test
// returns one.
func benchResponse(tb testing.TB, r *benchRun, c benchClient, n int) *http.Response {
	tb.Helper()
	for range n {
		require.NoError(tb, c.do())
	}
	resp, err := r.response(c)
	require.NoError(tb, err)
	return resp
}

// benchEchoApp returns an app that answers with what it sees of a request and then
// changes the request, so a change that outlives an iteration shows in the next one.
func benchEchoApp() *fiber.App {
	app := fiber.New()
	app.All("/*", func(c fiber.Ctx) error {
		echo := fmt.Sprintf("%s %s uri=%s host=%s scheme=%s secure=%t ip=%s body=%q type=%q length=%q custom=%q",
			c.Method(), c.OriginalURL(), c.Request().URI(), c.Host(), c.Scheme(), c.Secure(), c.IP(), c.Body(),
			c.Get(fiber.HeaderContentType), c.Get(fiber.HeaderContentLength), c.Get("X-Custom"))
		c.Request().Header.Set("X-Custom", "changed")
		c.Request().SetBodyString("changed")
		return c.SendString(echo)
	})
	return app
}

// benchModes are the two ways a benchmark run sends its request through the app.
var benchModes = []struct {
	name   string
	config BenchmarkConfig
}{
	{name: "connection", config: BenchmarkConfig{}},
	{name: "handler only", config: BenchmarkConfig{HandlerOnly: true}},
}

// A handler sees a request sent through a benchmark run as it sees the same request
// sent through Test, on every iteration.
func Test_Benchmark_SeesRequestAsTest(t *testing.T) {
	t.Parallel()
	form := func() *http.Request {
		req := httptest.NewRequest(fiber.MethodPost, "/form", strings.NewReader("a=1&b=2"))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
		return req
	}
	expect := func() *http.Request {
		req := httptest.NewRequest(fiber.MethodPost, "/upload", strings.NewReader("payload"))
		req.Header.Set(fiber.HeaderExpect, "100-continue")
		return req
	}
	for _, tc := range []struct {
		req  func() *http.Request
		name string
	}{
		{name: "query and header", req: func() *http.Request {
			return apptest.Req(fiber.MethodGet, "/path?q=1", apptest.WithHeader("X-Custom", "a"))
		}},
		{name: "sized body", req: form},
		{name: "unsized body", req: func() *http.Request {
			return httptest.NewRequest(fiber.MethodPost, "/", io.MultiReader(strings.NewReader("hello")))
		}},
		{name: "https target", req: func() *http.Request { return apptest.Req(fiber.MethodGet, "https://example.com/secure") }},
		{name: "host only in the URL", req: func() *http.Request {
			u := &url.URL{Scheme: "http", Host: "example.org", Path: "/u"}
			return &http.Request{Method: fiber.MethodGet, URL: u, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Body: http.NoBody}
		}},
		{name: "expect continue", req: expect},
	} {
		for _, mode := range benchModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				app := benchEchoApp()
				want := apptest.Body(t, apptest.Do(t, app, tc.req()))
				r, c := benchRunFor(t, app, tc.req(), mode.config)
				require.Equal(t, want, apptest.Body(t, benchResponse(t, r, c, 2)))
			})
		}
	}
}

// A run prepares the app while it sets up, off the timer, in either mode: once it is
// set up, the app has the automatic HEAD route of its GET route.
func Test_Benchmark_PreparesAppAtSetup(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			r, err := newBenchRun(app, apptest.Req(fiber.MethodGet, "/"), mode.config)
			require.NoError(t, err)
			t.Cleanup(r.stop)
			var heads int
			for _, route := range app.GetRoutes() {
				if route.Method == fiber.MethodHead && route.Path == "/" {
					heads++
				}
			}
			require.Equal(t, 1, heads, "the app is not prepared")
		})
	}
}

// A request header the app's read buffer holds reaches the handler in either mode, as
// through Test, also when it is larger than a default bufio.Reader.
func Test_Benchmark_LargeRequestHeader(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 8000)
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ReadBufferSize: 16384})
			app.Get("/", func(c fiber.Ctx) error { return c.SendString(strconv.Itoa(len(c.Get("X-Big")))) })
			req := func() *http.Request { return apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Big", big)) }
			require.Equal(t, "8000", apptest.Body(t, apptest.Do(t, app, req())))
			r, c := benchRunFor(t, app, req(), mode.config)
			require.Equal(t, "8000", apptest.Body(t, benchResponse(t, r, c, 1)))
		})
	}
}

// A benchmark run reads the app's response back as Test reads it.
func Test_Benchmark_ReadsResponseAsTest(t *testing.T) {
	t.Parallel()
	ok := func(c fiber.Ctx) error { return c.SendString("ok") }
	for _, tc := range []struct {
		config  fiber.Config
		handler fiber.Handler
		method  string
		name    string
	}{
		{name: "text", method: fiber.MethodGet, handler: ok},
		{name: "no default content type", method: fiber.MethodGet, config: fiber.Config{DisableDefaultContentType: true}, handler: func(c fiber.Ctx) error {
			return c.Send([]byte("raw"))
		}},
		{name: "no default date", method: fiber.MethodGet, config: fiber.Config{DisableDefaultDate: true}, handler: ok},
		{name: "server header", method: fiber.MethodGet, config: fiber.Config{ServerHeader: "example"}, handler: func(c fiber.Ctx) error {
			return c.SendString("server=" + string(c.Response().Header.Server()))
		}},
		{name: "server header removed", method: fiber.MethodGet, config: fiber.Config{ServerHeader: "example"}, handler: func(c fiber.Ctx) error {
			c.Response().Header.Del(fiber.HeaderServer)
			return c.SendString("ok")
		}},
		{name: "own server header", method: fiber.MethodGet, config: fiber.Config{ServerHeader: "example"}, handler: func(c fiber.Ctx) error {
			c.Set(fiber.HeaderServer, "own")
			return c.SendString("ok")
		}},
		{name: "head", method: fiber.MethodHead, handler: ok},
		{name: "early hints", method: fiber.MethodGet, handler: func(c fiber.Ctx) error {
			if err := c.SendEarlyHints([]string{"</style.css>; rel=preload; as=style"}); err != nil {
				return err
			}
			return c.SendString("done")
		}},
		{name: "stream", method: fiber.MethodGet, handler: func(c fiber.Ctx) error {
			return c.SendStreamWriter(func(w *bufio.Writer) {
				for _, part := range []string{"a", "b"} {
					if _, err := w.WriteString(part); err != nil || w.Flush() != nil {
						return
					}
				}
			})
		}},
		{name: "large body", method: fiber.MethodGet, handler: func(c fiber.Ctx) error { return c.SendString(strings.Repeat("x", 100<<10)) }},
		{name: "no content", method: fiber.MethodGet, handler: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) }},
	} {
		for _, mode := range benchModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New(tc.config)
				app.Get("/", tc.handler)
				want := apptest.Do(t, app, apptest.Req(tc.method, "/"))
				r, c := benchRunFor(t, app, apptest.Req(tc.method, "/"), mode.config)
				got := benchResponse(t, r, c, 2)
				require.Equal(t, want.StatusCode, got.StatusCode)
				require.Equal(t, want.Header.Values(fiber.HeaderContentType), got.Header.Values(fiber.HeaderContentType))
				require.Len(t, got.Header.Values(fiber.HeaderDate), len(want.Header.Values(fiber.HeaderDate)), "Date headers")
				require.Equal(t, want.Header.Values(fiber.HeaderServer), got.Header.Values(fiber.HeaderServer))
				require.Equal(t, want.ContentLength, got.ContentLength)
				require.Equal(t, want.TransferEncoding, got.TransferEncoding)
				require.Equal(t, apptest.Body(t, want), apptest.Body(t, got))
			})
		}
	}
}

func Test_Benchmark_NoResponse(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.Drop() })
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	require.ErrorIs(t, c.do(), errBenchNoResponse)
}

// A request the app drops on a kept-alive connection fails the iteration: the server
// read it, so it is not sent again as on a connection closed between iterations.
func Test_Benchmark_DropOnReusedConnection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		if calls.Add(1) == 2 {
			return c.Drop()
		}
		return c.SendString("ok")
	})
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	require.NoError(t, c.do())
	require.ErrorIs(t, c.do(), errBenchNoResponse)
	require.Equal(t, int64(2), calls.Load(), "handler calls")
}

// A benchmark run keeps one connection alive across iterations, a chunked request's too,
// and dials again whenever the server closes it.
func Test_Benchmark_Connections(t *testing.T) {
	t.Parallel()
	ok := func(c fiber.Ctx) error { return c.SendString("ok") }
	chunked := httptest.NewRequest(fiber.MethodGet, "/", strings.NewReader("hello"))
	chunked.TransferEncoding = []string{"chunked"}
	// A request framed both ways closes its connection (RFC 9112 §6.1). fasthttp does that
	// itself, so a run needs none of the hooks a server start adds for it.
	bothFramings := httptest.NewRequest(fiber.MethodGet, "/", strings.NewReader("hello"))
	bothFramings.TransferEncoding = []string{"chunked"}
	bothFramings.Header.Set(fiber.HeaderContentLength, "5")
	closing := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderConnection, "close")
		return c.SendString("ok")
	}
	for _, tc := range []struct {
		config  fiber.Config
		handler fiber.Handler
		req     *http.Request
		name    string
		want    int64
	}{
		{name: "kept alive", handler: ok, req: apptest.Req(fiber.MethodGet, "/"), want: 1},
		{name: "chunked request", handler: ok, req: chunked, want: 1},
		{name: "request framed both ways", handler: ok, req: bothFramings, want: 3},
		{name: "response closes", handler: closing, req: apptest.Req(fiber.MethodGet, "/"), want: 3},
		{name: "request closes", handler: ok, req: apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderConnection, "close")), want: 3},
		{name: "keep-alive disabled", handler: ok, req: apptest.Req(fiber.MethodGet, "/"), config: fiber.Config{DisableKeepalive: true}, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(tc.config)
			var closed atomic.Int64
			app.Server().ConnState = func(_ net.Conn, state fasthttp.ConnState) {
				if state == fasthttp.StateClosed {
					closed.Add(1)
				}
			}
			app.Get("/", tc.handler)
			r, c := benchRunFor(t, app, tc.req, BenchmarkConfig{})
			for range 3 {
				require.NoError(t, c.do())
			}
			r.stop()
			require.Equal(t, tc.want, closed.Load())
		})
	}
}

// Setting up a run over connections prepares the app and waits until the server serves its
// first connection, so the first iteration pays for neither.
func Test_Benchmark_ServesFirstConnectionAtSetup(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	require.NotNil(t, app.Server().ConnState, "the app is not prepared yet") // New leaves it nil
	cc, ok := c.(*connClient)
	require.True(t, ok)
	select {
	case <-cc.server.reading:
	default:
		require.Fail(t, "setup ended before the server read the connection")
	}
}

// Setting up a run over connections also ends when the server lets go of the first
// connection without reading it, as it does with one over its Concurrency, and the
// first iteration reports it.
func Test_Benchmark_SetupEndsWhenTheServerTurnsAway(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{Concurrency: 1})
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	// The first client's connection takes the server's one place.
	r, _ := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	var c benchClient
	apptest.Bounded(t, 5*time.Second, "setup", func() { c = r.client() })
	require.ErrorIs(t, c.do(), errBenchWrite)
}

// An iteration that dials a new connection waits until the server has let go of the last
// one, as a client's next connection follows its last, so a server that admits one
// connection at a time serves every iteration even when it lets go of one late.
func Test_Benchmark_RedialFollowsTheLastConnection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	app := fiber.New(fiber.Config{Concurrency: 1, DisableKeepalive: true})
	app.Server().ConnState = func(_ net.Conn, state fasthttp.ConnState) {
		if state == fasthttp.StateClosed {
			time.Sleep(20 * time.Millisecond)
		}
	}
	app.Get("/", func(c fiber.Ctx) error {
		calls.Add(1)
		return c.SendString("ok")
	})
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	for range 3 {
		require.NoError(t, c.do())
		require.Equal(t, fiber.StatusOK, c.last().StatusCode())
	}
	require.Equal(t, int64(3), calls.Load())
}

// A handler-only iteration starts with the Server header fasthttp gives the response:
// the server's name, fasthttp's own when it has none, or none at all.
func Test_Benchmark_ServerName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		server *fasthttp.Server
		name   string
		want   string
	}{
		{name: "named", server: &fasthttp.Server{Name: "example"}, want: "example"},
		{name: "unnamed", server: &fasthttp.Server{}, want: "fasthttp"},
		{name: "no default", server: &fasthttp.Server{NoDefaultServerHeader: true}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, serverName(tc.server))
		})
	}
}

// A 101 Switching Protocols hands the connection to another protocol, so the next
// iteration dials a new one instead of sending HTTP to it.
func Test_Benchmark_SwitchingProtocols(t *testing.T) {
	t.Parallel()
	var upgrades atomic.Int64
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		upgrades.Add(1)
		c.Set(fiber.HeaderConnection, "Upgrade")
		c.Set(fiber.HeaderUpgrade, "test")
		c.RequestCtx().Hijack(func(conn net.Conn) { io.Copy(io.Discard, conn) }) //nolint:errcheck // reads until the client leaves
		return c.SendStatus(fiber.StatusSwitchingProtocols)
	})
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 2 && err == nil; i++ {
			err = c.do()
		}
		done <- err
	}()
	require.NoError(t, apptest.Recv(t, done, 5*time.Second, "an iteration got no response"))
	require.Equal(t, int64(2), upgrades.Load())
	require.Equal(t, fiber.StatusSwitchingProtocols, c.last().StatusCode())
}

// A handler that leaves its goroutine, as b.Fatal or a failed require does, fails the
// iteration with ErrHandlerExited instead of leaving it waiting for a response.
func Test_Benchmark_HandlerExits(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(fiber.Ctx) error {
		runtime.Goexit()
		return nil
	})
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	done := make(chan error, 1)
	go func() { done <- c.do() }()
	require.ErrorIs(t, apptest.Recv(t, done, 5*time.Second, "the iteration still waits for a response"), fiber.ErrHandlerExited)
}

// A kept-alive connection the server closed between iterations is replaced, not
// reported as a failure.
func Test_Benchmark_RedialsClosedConnection(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{IdleTimeout: 20 * time.Millisecond})
	closed := make(chan struct{}, 4)
	app.Server().ConnState = func(_ net.Conn, state fasthttp.ConnState) {
		if state == fasthttp.StateClosed {
			closed <- struct{}{}
		}
	}
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	require.NoError(t, c.do())
	apptest.Recv(t, closed, time.Second, "the server did not close the idle connection")
	require.NoError(t, c.do())
}

// A body that cannot be read fails the run at setup, whether it is measured first or
// read by the dump.
func Test_Benchmark_DumpError(t *testing.T) {
	t.Parallel()
	sized := func() *http.Request {
		req := httptest.NewRequest(fiber.MethodPost, "/", errorReader(0))
		req.ContentLength = 5
		return req
	}
	for _, tc := range []struct {
		req  func() *http.Request
		name string
	}{
		{name: "unsized", req: func() *http.Request { return httptest.NewRequest(fiber.MethodPost, "/", errorReader(0)) }},
		{name: "sized", req: sized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := newBenchRun(fiber.New(), tc.req(), BenchmarkConfig{})
			require.ErrorIs(t, err, errRead)
		})
	}
}

// A request the server cannot parse fails a handler-only run at setup, while the
// default mode, over a connection, measures the 400 the server answers it with.
func Test_Benchmark_UnparsableRequest(t *testing.T) {
	t.Parallel()
	req := func() *http.Request {
		r := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("hello"))
		r.TransferEncoding = []string{"chunked"}
		r.Header.Set(fiber.HeaderContentLength, "") // an empty Content-Length, which no server parses
		return r
	}
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	_, err := newBenchRun(app, req(), BenchmarkConfig{HandlerOnly: true})
	require.ErrorContains(t, err, "benchmark: parse request")
	r, c := benchRunFor(t, app, req(), BenchmarkConfig{})
	require.Equal(t, fiber.StatusBadRequest, benchResponse(t, r, c, 1).StatusCode)
}

// With DisableHeaderNormalizing a handler sees header names as they were sent, in
// either mode, as through Test.
func Test_Benchmark_HeaderNamesAsSent(t *testing.T) {
	t.Parallel()
	req := func() *http.Request {
		r := apptest.Req(fiber.MethodGet, "/")
		r.Header["x-lower-case"] = []string{"v"}
		return r
	}
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Get("/", func(c fiber.Ctx) error {
				return c.SendString(strconv.FormatBool(strings.Contains(string(c.Request().Header.Header()), "x-lower-case: v")))
			})
			require.Equal(t, "true", apptest.Body(t, apptest.Do(t, app, req())))
			r, c := benchRunFor(t, app, req(), mode.config)
			require.Equal(t, "true", apptest.Body(t, benchResponse(t, r, c, 1)))
		})
	}
}

// A client that has not run yet has no response to return.
func Test_Benchmark_ResponseBeforeRun(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), mode.config)
			_, err := r.response(c)
			require.ErrorIs(t, err, errBenchNoResponse)
		})
	}
}

// A client of a stopped run fails its iteration instead of waiting for a server that is gone.
func Test_Benchmark_StoppedRun(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	r.stop()
	require.ErrorContains(t, c.do(), "benchmark: dial")
	require.ErrorContains(t, r.client().do(), "benchmark: dial")
}

// A response the client cannot read fails the iteration, on a fresh connection and on a
// kept-alive one alike: it is not tried again, which would run the handler twice and hide
// the failure behind the next response.
func Test_Benchmark_UnreadableResponse(t *testing.T) {
	t.Parallel()
	for _, answered := range []int64{0, 1} {
		t.Run(fmt.Sprintf("after %d answered", answered), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				if calls.Add(1) != answered+1 {
					return c.SendString("ok")
				}
				c.RequestCtx().HijackSetNoResponse(true) // the hijacked connection carries only what the handler writes
				c.RequestCtx().Hijack(func(conn net.Conn) {
					if _, err := conn.Write([]byte("not a response\r\n\r\n")); err != nil {
						return
					}
				})
				return nil
			})
			_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
			for range answered {
				require.NoError(t, c.do())
			}
			require.ErrorContains(t, c.do(), "benchmark: read response")
			require.Equal(t, answered+1, calls.Load())
		})
	}
}

// The returned response keeps the Date header a response came off the connection with,
// also one that is present but empty, as a raw response written on a hijacked
// connection can carry: fasthttp itself never writes an empty header.
func Test_Benchmark_KeepsDateAsSent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		c.RequestCtx().HijackSetNoResponse(true) // the hijacked connection carries only what the handler writes
		c.RequestCtx().Hijack(func(conn net.Conn) {
			if _, err := conn.Write([]byte("HTTP/1.1 200 OK\r\nDate: \r\nContent-Length: 2\r\n\r\nok")); err != nil {
				return
			}
		})
		return nil
	})
	r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	got := benchResponse(t, r, c, 1)
	dates, ok := got.Header[fiber.HeaderDate]
	require.True(t, ok, "Date header kept")
	require.Equal(t, []string{""}, dates)
	require.Equal(t, "ok", apptest.Body(t, got))
}

// A last response that cannot be read back fails the benchmark.
//
// conventions:ignore parallel: stubs the package-level readResponse
func Test_Benchmark_ResponseReadError(t *testing.T) {
	previous := readResponse
	t.Cleanup(func() { readResponse = previous })
	readResponse = func(*bufio.Reader, *http.Request) (*http.Response, error) { return nil, errRead }
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	out := benchmarkResult(app, func() *http.Request { return apptest.Req(fiber.MethodGet, "/") }, BenchmarkConfig{}, 0)
	require.True(t, out.failed)
	require.Zero(t, out.result.N)
}

// A benchmark run serves next to a running server without firing the OnListen hooks,
// and leaves the app as it found it.
func Test_Benchmark_LeavesAppUsable(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var listens atomic.Int32
	app.Hooks().OnListen(func(fiber.ListenData) error {
		listens.Add(1)
		return nil
	})
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	require.Equal(t, int32(1), listens.Load())
	r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{})
	require.NoError(t, c.do())
	r.stop()
	require.Equal(t, int32(1), listens.Load(), "a benchmark run must not fire the OnListen hooks")
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
}

// Test_Benchmark_DoesNotAllocate keeps the harness out of the numbers: a request
// the app answers without allocating costs no allocation through a benchmark run.
//
// Not parallel: apptest.FewestAllocs runs testing.AllocsPerRun, which panics in a parallel test.
func Test_Benchmark_DoesNotAllocate(t *testing.T) {
	for _, mode := range benchModes {
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
		_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), mode.config)
		require.NoError(t, c.do())
		require.Zero(t, apptest.FewestAllocs(200, 1, func() {
			if err := c.do(); err != nil {
				t.Error(err)
			}
		}), mode.name)
	}
}

// A handler-only run gives every iteration a clean context, as the server gives every
// request.
func Test_Benchmark_HandlerOnlyResetsLocals(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if c.Locals("seen") != nil {
			return c.SendStatus(fiber.StatusInternalServerError)
		}
		c.Locals("seen", true)
		return c.Next()
	})
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{HandlerOnly: true})
	require.Equal(t, fiber.StatusOK, benchResponse(t, r, c, 2).StatusCode)
}

// Every iteration gets the state the server sets up for each request it reads, in
// either mode: its own ID and start time, no hijack left from the one before, and the
// response header defaults of the config.
func Test_Benchmark_PerRequestState(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableDefaultContentType: true, DisableHeaderNormalizing: true})
			var (
				lastID  uint64
				lastEnd time.Time
			)
			app.Get("/", func(c fiber.Ctx) error {
				var keys []string
				c.Set("x-lower", "1")
				for k := range c.Response().Header.All() {
					keys = append(keys, string(k))
				}
				state := fmt.Sprintf("newID=%t fresh=%t hijacked=%t type=%q keys=%v", c.ID() != lastID,
					!c.StartTime().Before(lastEnd), c.RequestCtx().Hijacked(), c.Response().Header.ContentType(), keys)
				if mode.config.HandlerOnly {
					c.RequestCtx().Hijack(func(net.Conn) {}) // no server runs it, so only the next iteration can tell
				}
				lastID, lastEnd = c.ID(), time.Now()
				return c.SendString(state)
			})
			r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), mode.config)
			require.Equal(t, `newID=true fresh=true hijacked=false type="" keys=[x-lower]`, apptest.Body(t, benchResponse(t, r, c, 2)))
		})
	}
}

// With StreamRequestBody, the handler gets the request body as a stream in either mode
// exactly when Test's server streams it: whenever the request declares a length, an
// empty body included, and not when it declares none.
func Test_Benchmark_StreamRequestBody(t *testing.T) {
	t.Parallel()
	payload := func() io.Reader { return strings.NewReader("payload") }
	for _, method := range []string{fiber.MethodGet, fiber.MethodPost} {
		for _, tc := range []struct {
			body   func() io.Reader
			name   string
			want   string
			expect bool
		}{
			{name: "no length", body: func() io.Reader { return nil }, want: "no stream"},
			{name: "empty body", body: func() io.Reader { return strings.NewReader("") }, want: "stream="},
			{name: "sized body", body: payload, want: "stream=payload"},
			{name: "expect continue", body: payload, want: "stream=payload", expect: true},
		} {
			req := func() *http.Request {
				req := httptest.NewRequest(method, "/", tc.body())
				if tc.expect {
					req.Header.Set(fiber.HeaderExpect, "100-continue")
				}
				return req
			}
			for _, mode := range benchModes {
				t.Run(method+" "+tc.name+"/"+mode.name, func(t *testing.T) {
					t.Parallel()
					app := fiber.New(fiber.Config{StreamRequestBody: true})
					app.All("/", func(c fiber.Ctx) error {
						if !c.Request().IsBodyStream() {
							return c.SendString("no stream")
						}
						body, err := io.ReadAll(c.Request().BodyStream())
						if err != nil {
							return fmt.Errorf("read body stream: %w", err)
						}
						return c.SendString("stream=" + string(body))
					})
					apptest.ExpectBody(t, app, req(), fiber.StatusOK, tc.want)
					r, c := benchRunFor(t, app, req(), mode.config)
					require.Equal(t, tc.want, apptest.Body(t, benchResponse(t, r, c, 2)))
				})
			}
		}
	}
}

// A multipart body reaches the handler in either mode as Test's server hands it over:
// written again from the form the server reads up front by default, and as it was sent
// when DisablePreParseMultipartForm or StreamRequestBody turns that off, on a stream with
// StreamRequestBody unless the server is set to read the form up front all the same. The
// part's own Content-Type is what writing the form again drops.
func Test_Benchmark_MultipartBody(t *testing.T) {
	t.Parallel()
	const form = "--XYZ\r\nContent-Disposition: form-data; name=\"a\"\r\nContent-Type: text/plain\r\n\r\none\r\n--XYZ--\r\n"
	req := func() *http.Request {
		req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(form))
		req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=XYZ")
		return req
	}
	for _, tc := range []struct {
		config   fiber.Config
		name     string
		preParse bool // the server reads the form up front whatever the config says
	}{
		{name: "pre-parsed", config: fiber.Config{}},
		{name: "not pre-parsed", config: fiber.Config{DisablePreParseMultipartForm: true}},
		{name: "streamed", config: fiber.Config{StreamRequestBody: true}},
		{name: "streamed but pre-parsed", config: fiber.Config{StreamRequestBody: true}, preParse: true},
	} {
		for _, mode := range benchModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New(tc.config)
				if tc.preParse {
					app.Server().DisablePreParseMultipartForm = false
				}
				app.Post("/", func(c fiber.Ctx) error {
					if !c.Request().IsBodyStream() {
						return c.SendString("body=" + string(c.Body()))
					}
					body, err := io.ReadAll(c.Request().BodyStream())
					if err != nil {
						return fmt.Errorf("read body stream: %w", err)
					}
					return c.SendString("stream=" + string(body))
				})
				want := apptest.Body(t, apptest.Do(t, app, req()))
				r, c := benchRunFor(t, app, req(), mode.config)
				require.Equal(t, want, apptest.Body(t, benchResponse(t, r, c, 2)))
			})
		}
	}
}

// formFileRequest returns a request whose multipart form holds one file part, f, of size
// bytes.
func formFileRequest(t *testing.T, size int) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("f", "f.bin")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, size))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req := httptest.NewRequest(fiber.MethodPost, "/", &body)
	req.Header.Set(fiber.HeaderContentType, mw.FormDataContentType())
	return req
}

// A handler-only run reads a multipart form up front as the server does, which keeps a
// file part too large for memory in a temporary file; the run removes it once it stops.
func Test_Benchmark_HandlerOnlyRemovesFormFiles(t *testing.T) {
	t.Parallel()
	req := formFileRequest(t, 16<<20+1) // past the 16 MiB fasthttp keeps in memory
	r, err := newBenchRun(fiber.New(), req, BenchmarkConfig{HandlerOnly: true})
	require.NoError(t, err)
	t.Cleanup(r.stop)
	form, err := r.tmpl.MultipartForm()
	require.NoError(t, err)
	f, err := form.File["f"][0].Open()
	require.NoError(t, err)
	file, ok := f.(*os.File)
	require.True(t, ok, "the file part is not on disk")
	path := file.Name()
	require.NoError(t, f.Close())
	r.stop()
	require.NoFileExists(t, path)
}

// A handler that reads a form off a streamed body keeps a file part larger than 8 KiB in
// a temporary file, which the server removes when the request ends. A handler-only run
// removes it when the next iteration starts, and the last iteration's when it stops.
func Test_Benchmark_HandlerOnlyRemovesStreamedFormFiles(t *testing.T) {
	t.Parallel()
	var paths []string // the iterations run on this goroutine
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/", func(c fiber.Ctx) error {
		fh, err := c.FormFile("f")
		if err != nil {
			return fmt.Errorf("form file: %w", err)
		}
		f, err := fh.Open()
		if err != nil {
			return fmt.Errorf("open: %w", err)
		}
		if file, ok := f.(*os.File); ok {
			paths = append(paths, file.Name())
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("close: %w", err)
		}
		return c.SendStatus(fiber.StatusOK)
	})
	r, c := benchRunFor(t, app, formFileRequest(t, 8<<10+1), BenchmarkConfig{HandlerOnly: true})
	require.Equal(t, fiber.StatusOK, benchResponse(t, r, c, 2).StatusCode)
	require.Len(t, paths, 2, "the file parts are not on disk")
	r.stop()
	for _, path := range paths {
		require.NoFileExists(t, path)
	}
}

// The connection a handler-only context sits on has nothing to read, drops what is
// written to it, reports its own address, and keeps no deadline; the context's logger
// drops what fasthttp logs.
func Test_Benchmark_HandlerOnlyConn(t *testing.T) {
	t.Parallel()
	conn := &benchCtxConn{addr: memconn.NewAddr()}
	n, err := conn.Read(make([]byte, 1))
	require.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
	n, err = conn.Write([]byte("early hints"))
	require.NoError(t, err)
	require.Equal(t, len("early hints"), n)
	require.NoError(t, conn.Close())
	require.Equal(t, "0.0.0.0:0", conn.LocalAddr().String())
	require.Same(t, conn.LocalAddr(), conn.RemoteAddr())
	require.NoError(t, conn.SetDeadline(time.Now()))
	require.NoError(t, conn.SetReadDeadline(time.Now()))
	require.NoError(t, conn.SetWriteDeadline(time.Now()))
	(&discardLogger{}).Printf("dropped %d", 1)
}

// A handler-only run drops what a handler writes to the connection itself, such as
// early hints, instead of keeping it for the rest of the run.
//
// conventions:ignore parallel: measures process-wide allocations, which parallel tests would add to
func Test_Benchmark_HandlerOnlyDropsConnectionWrites(t *testing.T) {
	hint := "</" + strings.Repeat("x", 16<<10) + ">; rel=preload"
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		if err := c.SendEarlyHints([]string{hint}); err != nil {
			return err
		}
		return c.SendString("ok")
	})
	_, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{HandlerOnly: true})
	require.NoError(t, c.do())
	const runs = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		require.NoError(t, c.do())
	}
	runtime.ReadMemStats(&after)
	perRun := (after.TotalAlloc - before.TotalAlloc) / runs
	t.Logf("%d bytes allocated per run", perRun)
	require.Less(t, perRun, uint64(len(hint)), "bytes allocated per run")
}

// closingReader is a response body that cannot be read once closed, as a file cannot.
type closingReader struct {
	r      *strings.Reader
	closed atomic.Bool
}

func (c *closingReader) Read(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, os.ErrClosed
	}
	return c.r.Read(p) //nolint:wrapcheck // io.EOF must reach the reader as it is
}

func (c *closingReader) Close() error {
	c.closed.Store(true)
	return nil
}

// A response streamed from a value the handler stored in Locals is read before the value
// is closed, in either mode: the server writes a response before it drops the request's values.
func Test_Benchmark_StreamFromLocals(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				body := &closingReader{r: strings.NewReader("streamed")}
				c.Locals("body", body)
				return c.SendStream(body)
			})
			r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), mode.config)
			require.Equal(t, "streamed", apptest.Body(t, benchResponse(t, r, c, 2)))
		})
	}
}

// A handler that answers with fasthttp's timeout response, as the timeout middleware
// does, and leaves a goroutine using its context gets that response back, and the next
// iteration a context of its own, in either mode, as the server does.
func Test_Benchmark_TimedOutHandler(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			var late sync.WaitGroup
			release := make(chan struct{})
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				ctx := c.RequestCtx()
				ctx.TimeoutError("timed out")
				late.Go(func() {
					<-release
					ctx.Response.SetBodyString("late") // the handler given up on still writes to its context
				})
				return nil
			})
			r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/"), mode.config)
			require.NoError(t, c.do())
			close(release) // the first iteration's handler now writes while the next one runs
			got := benchResponse(t, r, c, 1)
			late.Wait()
			require.Equal(t, fiber.StatusRequestTimeout, got.StatusCode)
			require.Equal(t, "timed out", apptest.Body(t, got))
		})
	}
}

func Test_Benchmark_TimedOutHandlerKeepsBodyStream(t *testing.T) {
	t.Parallel()
	var (
		calls atomic.Int64
		late  sync.WaitGroup
		rest  []byte
	)
	release := make(chan struct{})
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/", func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			stream := c.Request().BodyStream()
			if _, err := io.ReadFull(stream, make([]byte, 3)); err != nil {
				return fmt.Errorf("read body stream: %w", err)
			}
			late.Go(func() {
				<-release
				rest, _ = io.ReadAll(stream) //nolint:errcheck // a bytes.Reader does not fail
			})
		}
		c.RequestCtx().TimeoutError("timed out")
		return nil
	})
	r, c := benchRunFor(t, app, httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("payload")), BenchmarkConfig{HandlerOnly: true})
	require.Equal(t, fiber.StatusRequestTimeout, benchResponse(t, r, c, 2).StatusCode)
	close(release)
	late.Wait()
	require.Equal(t, "load", string(rest), "the next iteration rewound the stream of the handler given up on")
}

// Both modes run an app's custom context.
func Test_Benchmark_CustomCtx(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return &prefixCtx{DefaultCtx: *fiber.NewDefaultCtx(app)} })
			app.Get("/:id", func(c fiber.Ctx) error { return c.SendString(c.Params("id")) })
			r, c := benchRunFor(t, app, apptest.Req(fiber.MethodGet, "/v3"), mode.config)
			require.Equal(t, "prefix_v3", apptest.Body(t, benchResponse(t, r, c, 1)))
		})
	}
}

// benchmarkOutcome is what benchmarkResult reports of a benchmark run.
type benchmarkOutcome struct {
	resp   *http.Response // returned by the last call of Benchmark
	result testing.BenchmarkResult
	failed bool // the benchmark was marked failed
}

// benchmarkResult runs Benchmark on a request newReq builds under testing.Benchmark,
// as go test -bench runs a benchmark function. A positive parallelism is set with
// b.SetParallelism first.
func benchmarkResult(app *fiber.App, newReq func() *http.Request, cfg BenchmarkConfig, parallelism int) benchmarkOutcome {
	var out benchmarkOutcome
	var failed atomic.Bool
	out.result = testing.Benchmark(func(b *testing.B) { //nolint:thelper // the literal is the benchmark function itself, not a helper
		b.Cleanup(func() { failed.Store(b.Failed()) })
		if parallelism > 0 {
			b.SetParallelism(parallelism)
		}
		out.resp = Benchmark(b, app, newReq(), cfg)
	})
	out.failed = failed.Load()
	return out
}

// Benchmark runs either mode, sequentially or in parallel, and returns the response to
// the last iteration.
func Test_Benchmark_Runs(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		for _, parallel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/parallel=%t", mode.name, parallel), func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int64
				app := fiber.New()
				app.Get("/", func(c fiber.Ctx) error {
					calls.Add(1)
					return c.SendString("ok")
				})
				cfg := mode.config
				cfg.Parallel = parallel
				out := benchmarkResult(app, func() *http.Request { return apptest.Req(fiber.MethodGet, "/") }, cfg, 0)
				require.False(t, out.failed)
				require.Positive(t, out.result.N)
				require.Equal(t, fiber.StatusOK, out.resp.StatusCode)
				require.Equal(t, "ok", apptest.Body(t, out.resp))
				if parallel {
					require.GreaterOrEqual(t, calls.Load(), int64(out.result.N))
				} else {
					require.Equal(t, int64(out.result.N), calls.Load())
				}
			})
		}
	}
}

// A benchmark whose request fails stops with the failure and leaves the app usable.
func Test_Benchmark_FailsOnError(t *testing.T) {
	t.Parallel()
	drop := func() *http.Request { return apptest.Req(fiber.MethodGet, "/drop") }
	for _, tc := range []struct {
		req    func() *http.Request
		name   string
		config BenchmarkConfig
	}{
		{name: "no response", req: drop},
		{name: "no response in parallel", req: drop, config: BenchmarkConfig{Parallel: true}},
		{name: "unreadable body", req: func() *http.Request { return httptest.NewRequest(fiber.MethodPost, "/", errorReader(0)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/drop", func(c fiber.Ctx) error { return c.Drop() })
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			out := benchmarkResult(app, tc.req, tc.config, 0)
			require.True(t, out.failed)
			require.Zero(t, out.result.N)
			apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
		})
	}
}

// benchSubprocessEnv names the scenario Benchmark_App_Benchmark_Subprocess runs; unset, it skips.
const benchSubprocessEnv = "FIBER_BENCHMARK_SUBPROCESS"

// A benchmark that fails reports its own error, also when it fails after its first round,
// on a goroutine RunParallel started, or by a handler-only handler leaving the benchmark's
// goroutine. testing.Benchmark discards what a benchmark reports, so each scenario runs in
// a subprocess of this test binary.
func Test_Benchmark_ReportsFailure(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct{ scenario, want string }{
		{scenario: "fails-mid-run", want: errBenchNoResponse.Error()},
		{scenario: "handler-exits", want: fiber.ErrHandlerExited.Error()},
		{scenario: "handler-exits-parallel", want: fiber.ErrHandlerExited.Error()},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^$", "-test.bench=^Benchmark_App_Benchmark_Subprocess$", "-test.benchtime=1000x")
			cmd.Env = append(os.Environ(), benchSubprocessEnv+"="+tc.scenario)
			out, err := cmd.CombinedOutput()
			output := string(out)
			require.Error(t, err, output)
			require.Contains(t, output, tc.want, output)
			require.NotContains(t, output, "body exited without pb.Next", output)
		})
	}
}

// Benchmark_App_Benchmark_Subprocess runs the scenario of Test_Benchmark_ReportsFailure
// that benchSubprocessEnv names, and skips without one.
func Benchmark_App_Benchmark_Subprocess(b *testing.B) {
	var calls atomic.Int64
	app := fiber.New()
	switch scenario := os.Getenv(benchSubprocessEnv); scenario {
	case "fails-mid-run":
		// The first requests are answered, so the first round passes; every later one is dropped.
		app.Get("/", func(c fiber.Ctx) error {
			if calls.Add(1) > 5 {
				return c.Drop()
			}
			return c.SendString("ok")
		})
		Benchmark(b, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{Parallel: true})
	case "handler-exits", "handler-exits-parallel":
		app.Get("/", func(fiber.Ctx) error {
			runtime.Goexit()
			return nil
		})
		Benchmark(b, app, apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{HandlerOnly: true, Parallel: scenario == "handler-exits-parallel"})
	default:
		b.Skip("runs as a subprocess of Test_Benchmark_ReportsFailure")
	}
}

// A handler-only handler that leaves the goroutine it runs on, as runtime.Goexit does,
// fails the benchmark instead of ending it as if it had passed.
func Test_Benchmark_HandlerOnlyHandlerExits(t *testing.T) {
	t.Parallel()
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(fiber.Ctx) error {
				runtime.Goexit()
				return nil
			})
			cfg := BenchmarkConfig{HandlerOnly: true, Parallel: parallel}
			require.True(t, benchmarkResult(app, func() *http.Request { return apptest.Req(fiber.MethodGet, "/") }, cfg, 0).failed)
		})
	}
}

// A parallel benchmark that runs more goroutines than it made clients for up front
// gives each one its own client.
func Test_Benchmark_SetParallelism(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			cfg := mode.config
			cfg.Parallel = true
			out := benchmarkResult(app, func() *http.Request { return apptest.Req(fiber.MethodGet, "/") }, cfg, 4)
			require.False(t, out.failed)
			require.Positive(t, out.result.N)
			require.Equal(t, fiber.StatusOK, out.resp.StatusCode)
		})
	}
}

// benchHelloApp returns the app the Benchmark_App_Benchmark benchmarks measure.
func benchHelloApp() *fiber.App {
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello, World!") })
	return app
}

func Benchmark_App_Benchmark(b *testing.B) {
	Benchmark(b, benchHelloApp(), apptest.Req(fiber.MethodGet, "/"))
}

func Benchmark_App_Benchmark_HandlerOnly(b *testing.B) {
	Benchmark(b, benchHelloApp(), apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{HandlerOnly: true})
}

func Benchmark_App_Benchmark_Parallel(b *testing.B) {
	Benchmark(b, benchHelloApp(), apptest.Req(fiber.MethodGet, "/"), BenchmarkConfig{Parallel: true})
}
