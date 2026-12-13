package fiber

import (
	"bufio"
	"bytes"
	"context"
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

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// benchRunFor starts a benchmark run of req through app, stopped when tb ends, and
// returns it with its first client.
func benchRunFor(tb testing.TB, app *App, req *http.Request, cfg BenchmarkConfig) (*benchRun, benchClient) {
	tb.Helper()
	r, err := app.newBenchRun(req, cfg)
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
func benchEchoApp() *App {
	app := New()
	app.All("/*", func(c Ctx) error {
		echo := fmt.Sprintf("%s %s uri=%s host=%s scheme=%s secure=%t ip=%s body=%q type=%q length=%q custom=%q",
			c.Method(), c.OriginalURL(), c.Request().URI(), c.Host(), c.Scheme(), c.Secure(), c.IP(), c.Body(),
			c.Get(HeaderContentType), c.Get(HeaderContentLength), c.Get("X-Custom"))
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
func Test_App_Benchmark_SeesRequestAsTest(t *testing.T) {
	t.Parallel()
	form := func() *http.Request {
		req := httptest.NewRequest(MethodPost, "/form", strings.NewReader("a=1&b=2"))
		req.Header.Set(HeaderContentType, MIMEApplicationForm)
		return req
	}
	expect := func() *http.Request {
		req := httptest.NewRequest(MethodPost, "/upload", strings.NewReader("payload"))
		req.Header.Set(HeaderExpect, "100-continue")
		return req
	}
	for _, tc := range []struct {
		req  func() *http.Request
		name string
	}{
		{name: "query and header", req: func() *http.Request {
			return apptest.Req(MethodGet, "/path?q=1", apptest.WithHeader("X-Custom", "a"))
		}},
		{name: "sized body", req: form},
		{name: "unsized body", req: func() *http.Request {
			return httptest.NewRequest(MethodPost, "/", io.MultiReader(strings.NewReader("hello")))
		}},
		{name: "https target", req: func() *http.Request { return apptest.Req(MethodGet, "https://example.com/secure") }},
		{name: "host only in the URL", req: func() *http.Request {
			u := &url.URL{Scheme: "http", Host: "example.org", Path: "/u"}
			return &http.Request{Method: MethodGet, URL: u, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Body: http.NoBody}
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

// A request header the app's read buffer holds reaches the handler in either mode, as
// through Test, also when it is larger than a default bufio.Reader.
func Test_App_Benchmark_LargeRequestHeader(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 8000)
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{ReadBufferSize: 16384})
			app.Get("/", func(c Ctx) error { return c.SendString(strconv.Itoa(len(c.Get("X-Big")))) })
			req := func() *http.Request { return apptest.Req(MethodGet, "/", apptest.WithHeader("X-Big", big)) }
			require.Equal(t, "8000", apptest.Body(t, apptest.Do(t, app, req())))
			r, c := benchRunFor(t, app, req(), mode.config)
			require.Equal(t, "8000", apptest.Body(t, benchResponse(t, r, c, 1)))
		})
	}
}

// A benchmark run reads the app's response back as Test reads it.
func Test_App_Benchmark_ReadsResponseAsTest(t *testing.T) {
	t.Parallel()
	ok := func(c Ctx) error { return c.SendString("ok") }
	for _, tc := range []struct {
		config  Config
		handler Handler
		method  string
		name    string
	}{
		{name: "text", method: MethodGet, handler: ok},
		{name: "no default content type", method: MethodGet, config: Config{DisableDefaultContentType: true}, handler: func(c Ctx) error {
			return c.Send([]byte("raw"))
		}},
		{name: "no default date", method: MethodGet, config: Config{DisableDefaultDate: true}, handler: ok},
		{name: "head", method: MethodHead, handler: ok},
		{name: "early hints", method: MethodGet, handler: func(c Ctx) error {
			if err := c.SendEarlyHints([]string{"</style.css>; rel=preload; as=style"}); err != nil {
				return err
			}
			return c.SendString("done")
		}},
		{name: "stream", method: MethodGet, handler: func(c Ctx) error {
			return c.SendStreamWriter(func(w *bufio.Writer) {
				for _, part := range []string{"a", "b"} {
					if _, err := w.WriteString(part); err != nil || w.Flush() != nil {
						return
					}
				}
			})
		}},
		{name: "large body", method: MethodGet, handler: func(c Ctx) error { return c.SendString(strings.Repeat("x", 100<<10)) }},
		{name: "no content", method: MethodGet, handler: func(c Ctx) error { return c.SendStatus(StatusNoContent) }},
	} {
		for _, mode := range benchModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				app := New(tc.config)
				app.Get("/", tc.handler)
				want := apptest.Do(t, app, apptest.Req(tc.method, "/"))
				r, c := benchRunFor(t, app, apptest.Req(tc.method, "/"), mode.config)
				got := benchResponse(t, r, c, 2)
				require.Equal(t, want.StatusCode, got.StatusCode)
				require.Equal(t, want.Header.Values(HeaderContentType), got.Header.Values(HeaderContentType))
				require.Len(t, got.Header.Values(HeaderDate), len(want.Header.Values(HeaderDate)), "Date headers")
				require.Equal(t, want.ContentLength, got.ContentLength)
				require.Equal(t, want.TransferEncoding, got.TransferEncoding)
				require.Equal(t, apptest.Body(t, want), apptest.Body(t, got))
			})
		}
	}
}

func Test_App_Benchmark_NoResponse(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error { return c.Drop() })
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	require.ErrorIs(t, c.do(), errBenchNoResponse)
}

// A request the app drops on a kept-alive connection fails the iteration: the server
// read it, so it is not sent again as on a connection closed between iterations.
func Test_App_Benchmark_DropOnReusedConnection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	app := New()
	app.Get("/", func(c Ctx) error {
		if calls.Add(1) == 2 {
			return c.Drop()
		}
		return c.SendString("ok")
	})
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	require.NoError(t, c.do())
	require.ErrorIs(t, c.do(), errBenchNoResponse)
	require.Equal(t, int64(2), calls.Load(), "handler calls")
}

// A benchmark run keeps one connection alive across iterations, and dials again
// whenever the server closes it.
func Test_App_Benchmark_Connections(t *testing.T) {
	t.Parallel()
	ok := func(c Ctx) error { return c.SendString("ok") }
	closing := func(c Ctx) error {
		c.Set(HeaderConnection, "close")
		return c.SendString("ok")
	}
	for _, tc := range []struct {
		config  Config
		handler Handler
		req     *http.Request
		name    string
		want    int64
	}{
		{name: "kept alive", handler: ok, req: apptest.Req(MethodGet, "/"), want: 1},
		{name: "response closes", handler: closing, req: apptest.Req(MethodGet, "/"), want: 3},
		{name: "request closes", handler: ok, req: apptest.Req(MethodGet, "/", apptest.WithHeader(HeaderConnection, "close")), want: 3},
		{name: "keep-alive disabled", handler: ok, req: apptest.Req(MethodGet, "/"), config: Config{DisableKeepalive: true}, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New(tc.config)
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

// A handler that leaves its goroutine, as b.Fatal or a failed require does, fails the
// iteration with ErrHandlerExited instead of leaving it waiting for a response.
func Test_App_Benchmark_HandlerExits(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(Ctx) error {
		runtime.Goexit()
		return nil
	})
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	done := make(chan error, 1)
	go func() { done <- c.do() }()
	require.ErrorIs(t, apptest.Recv(t, done, 5*time.Second, "the iteration still waits for a response"), ErrHandlerExited)
}

// A kept-alive connection the server closed between iterations is replaced, not
// reported as a failure.
func Test_App_Benchmark_RedialsClosedConnection(t *testing.T) {
	t.Parallel()
	app := New(Config{IdleTimeout: 20 * time.Millisecond})
	closed := make(chan struct{}, 4)
	app.Server().ConnState = func(_ net.Conn, state fasthttp.ConnState) {
		if state == fasthttp.StateClosed {
			closed <- struct{}{}
		}
	}
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	require.NoError(t, c.do())
	apptest.Recv(t, closed, time.Second, "the server did not close the idle connection")
	require.NoError(t, c.do())
}

// A body that cannot be read fails the run at setup, whether it is measured first or
// read by the dump.
func Test_App_Benchmark_DumpError(t *testing.T) {
	t.Parallel()
	sized := func() *http.Request {
		req := httptest.NewRequest(MethodPost, "/", errorReader(0))
		req.ContentLength = 5
		return req
	}
	for _, tc := range []struct {
		req  func() *http.Request
		name string
	}{
		{name: "unsized", req: func() *http.Request { return httptest.NewRequest(MethodPost, "/", errorReader(0)) }},
		{name: "sized", req: sized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New().newBenchRun(tc.req(), BenchmarkConfig{})
			require.ErrorIs(t, err, errErrorReader)
		})
	}
}

// A request the server cannot parse fails a handler-only run at setup, while the
// default mode, over a connection, measures the 400 the server answers it with.
func Test_App_Benchmark_UnparsableRequest(t *testing.T) {
	t.Parallel()
	req := func() *http.Request {
		r := httptest.NewRequest(MethodPost, "/", strings.NewReader("hello"))
		r.TransferEncoding = []string{"chunked"}
		r.Header.Set(HeaderContentLength, "") // dumped next to the measured Content-Length
		return r
	}
	app := New()
	app.Post("/", func(c Ctx) error { return c.SendString("ok") })
	_, err := app.newBenchRun(req(), BenchmarkConfig{HandlerOnly: true})
	require.ErrorContains(t, err, "benchmark: parse request")
	r, c := benchRunFor(t, app, req(), BenchmarkConfig{})
	require.Equal(t, StatusBadRequest, benchResponse(t, r, c, 1).StatusCode)
}

// With DisableHeaderNormalizing a handler sees header names as they were sent, in
// either mode, as through Test.
func Test_App_Benchmark_HeaderNamesAsSent(t *testing.T) {
	t.Parallel()
	req := func() *http.Request {
		r := apptest.Req(MethodGet, "/")
		r.Header["x-lower-case"] = []string{"v"}
		return r
	}
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{DisableHeaderNormalizing: true})
			app.Get("/", func(c Ctx) error {
				return c.SendString(strconv.FormatBool(strings.Contains(string(c.Request().Header.Header()), "x-lower-case: v")))
			})
			require.Equal(t, "true", apptest.Body(t, apptest.Do(t, app, req())))
			r, c := benchRunFor(t, app, req(), mode.config)
			require.Equal(t, "true", apptest.Body(t, benchResponse(t, r, c, 1)))
		})
	}
}

// A client that has not run yet has no response to return.
func Test_App_Benchmark_ResponseBeforeRun(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/", func(c Ctx) error { return c.SendString("ok") })
			r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), mode.config)
			_, err := r.response(c)
			require.ErrorIs(t, err, errBenchNoResponse)
		})
	}
}

// A client of a stopped run fails its iteration instead of waiting for a server that is gone.
func Test_App_Benchmark_StoppedRun(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	r.stop()
	require.ErrorContains(t, c.do(), "benchmark: dial")
	require.ErrorContains(t, r.client().do(), "benchmark: dial")
}

// A response the client cannot read fails the iteration, on a fresh connection and on a
// kept-alive one alike: it is not tried again, which would run the handler twice and hide
// the failure behind the next response.
func Test_App_Benchmark_UnreadableResponse(t *testing.T) {
	t.Parallel()
	for _, answered := range []int64{0, 1} {
		t.Run(fmt.Sprintf("after %d answered", answered), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			app := New()
			app.Get("/", func(c Ctx) error {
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
			_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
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
func Test_App_Benchmark_KeepsDateAsSent(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error {
		c.RequestCtx().HijackSetNoResponse(true) // the hijacked connection carries only what the handler writes
		c.RequestCtx().Hijack(func(conn net.Conn) {
			if _, err := conn.Write([]byte("HTTP/1.1 200 OK\r\nDate: \r\nContent-Length: 2\r\n\r\nok")); err != nil {
				return
			}
		})
		return nil
	})
	r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	got := benchResponse(t, r, c, 1)
	dates, ok := got.Header[HeaderDate]
	require.True(t, ok, "Date header kept")
	require.Equal(t, []string{""}, dates)
	require.Equal(t, "ok", apptest.Body(t, got))
}

// A last response that cannot be read back fails the benchmark.
//
// conventions:ignore parallel: stubs the package-level httpReadResponse
func Test_App_Benchmark_ResponseReadError(t *testing.T) {
	rootMiscBStubReadResponse(t, func(*bufio.Reader, *http.Request) (*http.Response, error) { return nil, errErrorReader })
	app := New()
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	out := benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, BenchmarkConfig{}, 0)
	require.True(t, out.failed)
	require.Zero(t, out.result.N)
}

// A benchmark run serves next to a running server without firing the OnListen hooks,
// and leaves the app as it found it.
func Test_App_Benchmark_LeavesAppUsable(t *testing.T) {
	t.Parallel()
	app := New()
	var listens atomic.Int32
	app.Hooks().OnListen(func(ListenData) error {
		listens.Add(1)
		return nil
	})
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	apptest.Serve(t, app, ListenConfig{DisableStartupMessage: true})
	require.Equal(t, int32(1), listens.Load())
	r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	require.NoError(t, c.do())
	r.stop()
	require.Equal(t, int32(1), listens.Load(), "a benchmark run must not fire the OnListen hooks")
	apptest.ExpectBody(t, app, "/", StatusOK, "ok")
}

// Test_App_Benchmark_DoesNotAllocate keeps the harness out of the numbers: a request
// the app answers without allocating costs no allocation through a benchmark run.
//
// Not parallel: apptest.FewestAllocs runs testing.AllocsPerRun, which panics in a parallel test.
func Test_App_Benchmark_DoesNotAllocate(t *testing.T) {
	for _, mode := range benchModes {
		app := New()
		app.Get("/", func(c Ctx) error { return c.SendString("ok") })
		_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), mode.config)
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
func Test_App_Benchmark_HandlerOnlyResetsLocals(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error {
		if c.Locals("seen") != nil {
			return c.SendStatus(StatusInternalServerError)
		}
		c.Locals("seen", true)
		return c.Next()
	})
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{HandlerOnly: true})
	require.Equal(t, StatusOK, benchResponse(t, r, c, 2).StatusCode)
}

// Every iteration gets the state the server sets up for each request it reads, in
// either mode: its own ID and start time, no hijack left from the one before, and the
// response header defaults of the config.
func Test_App_Benchmark_PerRequestState(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{DisableDefaultContentType: true, DisableHeaderNormalizing: true})
			var (
				lastID  uint64
				lastEnd time.Time
			)
			app.Get("/", func(c Ctx) error {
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
			r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), mode.config)
			require.Equal(t, `newID=true fresh=true hijacked=false type="" keys=[x-lower]`, apptest.Body(t, benchResponse(t, r, c, 2)))
		})
	}
}

// With StreamRequestBody, the handler gets the request body as a stream in either mode
// exactly when Test's server streams it: whenever the request declares a length, an
// empty body included, and not when it declares none.
func Test_App_Benchmark_StreamRequestBody(t *testing.T) {
	t.Parallel()
	payload := func() io.Reader { return strings.NewReader("payload") }
	for _, method := range []string{MethodGet, MethodPost} {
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
					req.Header.Set(HeaderExpect, "100-continue")
				}
				return req
			}
			for _, mode := range benchModes {
				t.Run(method+" "+tc.name+"/"+mode.name, func(t *testing.T) {
					t.Parallel()
					app := New(Config{StreamRequestBody: true})
					app.All("/", func(c Ctx) error {
						if !c.Request().IsBodyStream() {
							return c.SendString("no stream")
						}
						body, err := io.ReadAll(c.Request().BodyStream())
						if err != nil {
							return fmt.Errorf("read body stream: %w", err)
						}
						return c.SendString("stream=" + string(body))
					})
					apptest.ExpectBody(t, app, req(), StatusOK, tc.want)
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
func Test_App_Benchmark_MultipartBody(t *testing.T) {
	t.Parallel()
	const form = "--XYZ\r\nContent-Disposition: form-data; name=\"a\"\r\nContent-Type: text/plain\r\n\r\none\r\n--XYZ--\r\n"
	req := func() *http.Request {
		req := httptest.NewRequest(MethodPost, "/", strings.NewReader(form))
		req.Header.Set(HeaderContentType, "multipart/form-data; boundary=XYZ")
		return req
	}
	for _, tc := range []struct {
		config   Config
		name     string
		preParse bool // the server reads the form up front whatever the config says
	}{
		{name: "pre-parsed", config: Config{}},
		{name: "not pre-parsed", config: Config{DisablePreParseMultipartForm: true}},
		{name: "streamed", config: Config{StreamRequestBody: true}},
		{name: "streamed but pre-parsed", config: Config{StreamRequestBody: true}, preParse: true},
	} {
		for _, mode := range benchModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				app := New(tc.config)
				if tc.preParse {
					app.Server().DisablePreParseMultipartForm = false
				}
				app.Post("/", func(c Ctx) error {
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

// A handler-only run reads a multipart form up front as the server does, which keeps a
// file part too large for memory in a temporary file; the run removes it once it stops.
func Test_App_Benchmark_HandlerOnlyRemovesFormFiles(t *testing.T) {
	t.Parallel()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("f", "big.bin")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, 16<<20+1)) // past the 16 MiB fasthttp keeps in memory
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req := httptest.NewRequest(MethodPost, "/", &body)
	req.Header.Set(HeaderContentType, mw.FormDataContentType())
	r, err := New().newBenchRun(req, BenchmarkConfig{HandlerOnly: true})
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

// A handler-only run drops what a handler writes to the connection itself, such as
// early hints, instead of keeping it for the rest of the run.
//
// conventions:ignore parallel: measures process-wide allocations, which parallel tests would add to
func Test_App_Benchmark_HandlerOnlyDropsConnectionWrites(t *testing.T) {
	hint := "</" + strings.Repeat("x", 16<<10) + ">; rel=preload"
	app := New()
	app.Get("/", func(c Ctx) error {
		if err := c.SendEarlyHints([]string{hint}); err != nil {
			return err
		}
		return c.SendString("ok")
	})
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{HandlerOnly: true})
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
func Test_App_Benchmark_StreamFromLocals(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/", func(c Ctx) error {
				body := &closingReader{r: strings.NewReader("streamed")}
				c.Locals("body", body)
				return c.SendStream(body)
			})
			r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), mode.config)
			require.Equal(t, "streamed", apptest.Body(t, benchResponse(t, r, c, 2)))
		})
	}
}

// A handler that answers with fasthttp's timeout response, as the timeout middleware
// does, and leaves a goroutine using its context gets that response back, and the next
// iteration a context of its own, in either mode, as the server does.
func Test_App_Benchmark_TimedOutHandler(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			var late sync.WaitGroup
			release := make(chan struct{})
			app := New()
			app.Get("/", func(c Ctx) error {
				ctx := c.RequestCtx()
				ctx.TimeoutError("timed out")
				late.Go(func() {
					<-release
					ctx.Response.SetBodyString("late") // the handler given up on still writes to its context
				})
				return nil
			})
			r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), mode.config)
			require.NoError(t, c.do())
			close(release) // the first iteration's handler now writes while the next one runs
			got := benchResponse(t, r, c, 1)
			late.Wait()
			require.Equal(t, StatusRequestTimeout, got.StatusCode)
			require.Equal(t, "timed out", apptest.Body(t, got))
		})
	}
}

func Test_App_Benchmark_TimedOutHandlerKeepsBodyStream(t *testing.T) {
	t.Parallel()
	var (
		calls atomic.Int64
		late  sync.WaitGroup
		rest  []byte
	)
	release := make(chan struct{})
	app := New(Config{StreamRequestBody: true})
	app.Post("/", func(c Ctx) error {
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
	r, c := benchRunFor(t, app, httptest.NewRequest(MethodPost, "/", strings.NewReader("payload")), BenchmarkConfig{HandlerOnly: true})
	require.Equal(t, StatusRequestTimeout, benchResponse(t, r, c, 2).StatusCode)
	close(release)
	late.Wait()
	require.Equal(t, "load", string(rest), "the next iteration rewound the stream of the handler given up on")
}

// Both modes run an app's custom context.
func Test_App_Benchmark_CustomCtx(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := ctxTestACustomApp()
			app.Get("/:id", func(c Ctx) error { return c.SendString(c.Params("id")) })
			r, c := benchRunFor(t, app, apptest.Req(MethodGet, "/v3"), mode.config)
			require.Equal(t, "prefix_v3", apptest.Body(t, benchResponse(t, r, c, 1)))
		})
	}
}

// benchmarkOutcome is what benchmarkResult reports of a benchmark run.
type benchmarkOutcome struct {
	resp   *http.Response // returned by the last call of app.Benchmark
	result testing.BenchmarkResult
	failed bool // the benchmark was marked failed
}

// benchmarkResult runs app.Benchmark on a request newReq builds under testing.Benchmark,
// as go test -bench runs a benchmark function. A positive parallelism is set with
// b.SetParallelism first.
func benchmarkResult(app *App, newReq func() *http.Request, cfg BenchmarkConfig, parallelism int) benchmarkOutcome {
	var out benchmarkOutcome
	var failed atomic.Bool
	out.result = testing.Benchmark(func(b *testing.B) { //nolint:thelper // the literal is the benchmark function itself, not a helper
		b.Cleanup(func() { failed.Store(b.Failed()) })
		if parallelism > 0 {
			b.SetParallelism(parallelism)
		}
		out.resp = app.Benchmark(b, newReq(), cfg)
	})
	out.failed = failed.Load()
	return out
}

// Benchmark runs either mode, sequentially or in parallel, and returns the response to
// the last iteration.
func Test_App_Benchmark_Runs(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		for _, parallel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/parallel=%t", mode.name, parallel), func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int64
				app := New()
				app.Get("/", func(c Ctx) error {
					calls.Add(1)
					return c.SendString("ok")
				})
				cfg := mode.config
				cfg.Parallel = parallel
				out := benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, cfg, 0)
				require.False(t, out.failed)
				require.Positive(t, out.result.N)
				require.Equal(t, StatusOK, out.resp.StatusCode)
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
func Test_App_Benchmark_FailsOnError(t *testing.T) {
	t.Parallel()
	drop := func() *http.Request { return apptest.Req(MethodGet, "/drop") }
	for _, tc := range []struct {
		req    func() *http.Request
		name   string
		config BenchmarkConfig
	}{
		{name: "no response", req: drop},
		{name: "no response in parallel", req: drop, config: BenchmarkConfig{Parallel: true}},
		{name: "unreadable body", req: func() *http.Request { return httptest.NewRequest(MethodPost, "/", errorReader(0)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/drop", func(c Ctx) error { return c.Drop() })
			app.Get("/", func(c Ctx) error { return c.SendString("ok") })
			out := benchmarkResult(app, tc.req, tc.config, 0)
			require.True(t, out.failed)
			require.Zero(t, out.result.N)
			apptest.ExpectBody(t, app, "/", StatusOK, "ok")
		})
	}
}

// benchSubprocessEnv names the scenario Benchmark_App_Benchmark_Subprocess runs; unset, it skips.
const benchSubprocessEnv = "FIBER_BENCHMARK_SUBPROCESS"

// A benchmark that fails reports its own error, also when it fails after its first round,
// on a goroutine RunParallel started, or by a handler-only handler leaving the benchmark's
// goroutine. testing.Benchmark discards what a benchmark reports, so each scenario runs in
// a subprocess of this test binary.
func Test_App_Benchmark_ReportsFailure(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct{ scenario, want string }{
		{scenario: "fails-mid-run", want: errBenchNoResponse.Error()},
		{scenario: "handler-exits", want: ErrHandlerExited.Error()},
		{scenario: "handler-exits-parallel", want: ErrHandlerExited.Error()},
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

// Benchmark_App_Benchmark_Subprocess runs the scenario of Test_App_Benchmark_ReportsFailure
// that benchSubprocessEnv names, and skips without one.
func Benchmark_App_Benchmark_Subprocess(b *testing.B) {
	var calls atomic.Int64
	app := New()
	switch scenario := os.Getenv(benchSubprocessEnv); scenario {
	case "fails-mid-run":
		// The first requests are answered, so the first round passes; every later one is dropped.
		app.Get("/", func(c Ctx) error {
			if calls.Add(1) > 5 {
				return c.Drop()
			}
			return c.SendString("ok")
		})
		app.Benchmark(b, apptest.Req(MethodGet, "/"), BenchmarkConfig{Parallel: true})
	case "handler-exits", "handler-exits-parallel":
		app.Get("/", func(Ctx) error {
			runtime.Goexit()
			return nil
		})
		app.Benchmark(b, apptest.Req(MethodGet, "/"), BenchmarkConfig{HandlerOnly: true, Parallel: scenario == "handler-exits-parallel"})
	default:
		b.Skip("runs as a subprocess of Test_App_Benchmark_ReportsFailure")
	}
}

// A handler-only handler that leaves the goroutine it runs on, as runtime.Goexit does,
// fails the benchmark instead of ending it as if it had passed.
func Test_App_Benchmark_HandlerOnlyHandlerExits(t *testing.T) {
	t.Parallel()
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/", func(Ctx) error {
				runtime.Goexit()
				return nil
			})
			cfg := BenchmarkConfig{HandlerOnly: true, Parallel: parallel}
			require.True(t, benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, cfg, 0).failed)
		})
	}
}

// A parallel benchmark that runs more goroutines than it made clients for up front
// gives each one its own client.
func Test_App_Benchmark_SetParallelism(t *testing.T) {
	t.Parallel()
	for _, mode := range benchModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/", func(c Ctx) error { return c.SendString("ok") })
			cfg := mode.config
			cfg.Parallel = true
			out := benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, cfg, 4)
			require.False(t, out.failed)
			require.Positive(t, out.result.N)
			require.Equal(t, StatusOK, out.resp.StatusCode)
		})
	}
}

// benchHelloApp returns the app the Benchmark_App_Benchmark benchmarks measure.
func benchHelloApp() *App {
	app := New()
	app.Get("/", func(c Ctx) error { return c.SendString("Hello, World!") })
	return app
}

func Benchmark_App_Benchmark(b *testing.B) {
	benchHelloApp().Benchmark(b, apptest.Req(MethodGet, "/"))
}

func Benchmark_App_Benchmark_HandlerOnly(b *testing.B) {
	benchHelloApp().Benchmark(b, apptest.Req(MethodGet, "/"), BenchmarkConfig{HandlerOnly: true})
}

func Benchmark_App_Benchmark_Parallel(b *testing.B) {
	benchHelloApp().Benchmark(b, apptest.Req(MethodGet, "/"), BenchmarkConfig{Parallel: true})
}
