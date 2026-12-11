package fiber

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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
	c, err := r.client()
	require.NoError(tb, err)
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
		echo := fmt.Sprintf("%s %s host=%s scheme=%s secure=%t ip=%s body=%q type=%q length=%q custom=%q",
			c.Method(), c.OriginalURL(), c.Host(), c.Scheme(), c.Secure(), c.IP(), c.Body(),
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
	{name: "listener", config: BenchmarkConfig{}},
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

// A benchmark run reads the app's response back as Test reads it.
func Test_App_Benchmark_ReadsResponseAsTest(t *testing.T) {
	t.Parallel()
	ok := func(c Ctx) error { return c.SendString("ok") }
	for _, tc := range []struct {
		handler Handler
		method  string
		name    string
	}{
		{name: "text", method: MethodGet, handler: ok},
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
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/", tc.handler)
			want := apptest.Do(t, app, apptest.Req(tc.method, "/"))
			r, c := benchRunFor(t, app, apptest.Req(tc.method, "/"), BenchmarkConfig{})
			got := benchResponse(t, r, c, 2)
			require.Equal(t, want.StatusCode, got.StatusCode)
			require.Equal(t, want.Header.Get(HeaderContentType), got.Header.Get(HeaderContentType))
			require.Equal(t, want.ContentLength, got.ContentLength)
			require.Equal(t, want.TransferEncoding, got.TransferEncoding)
			require.Equal(t, apptest.Body(t, want), apptest.Body(t, got))
		})
	}
}

func Test_App_Benchmark_NoResponse(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error { return c.Drop() })
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	require.ErrorIs(t, c.do(), errBenchNoResponse)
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

func Test_App_Benchmark_DumpError(t *testing.T) {
	t.Parallel()
	_, err := New().newBenchRun(httptest.NewRequest(MethodGet, "/", errorReader(0)), BenchmarkConfig{})
	require.ErrorIs(t, err, errErrorReader)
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
