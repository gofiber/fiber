package fiber

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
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
// listener mode measures the 400 the server answers it with.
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

// A response the client cannot read fails the iteration.
func Test_App_Benchmark_UnreadableResponse(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error {
		c.RequestCtx().HijackSetNoResponse(true) // the hijacked connection carries only what the handler writes
		c.RequestCtx().Hijack(func(conn net.Conn) {
			if _, err := conn.Write([]byte("not a response\r\n\r\n")); err != nil {
				return
			}
		})
		return nil
	})
	_, c := benchRunFor(t, app, apptest.Req(MethodGet, "/"), BenchmarkConfig{})
	require.ErrorContains(t, c.do(), "benchmark: read response")
}

// A last response that cannot be read back fails the benchmark.
//
// conventions:ignore parallel: stubs the package-level httpReadResponse
func Test_App_Benchmark_ResponseReadError(t *testing.T) {
	rootMiscBStubReadResponse(t, func(*bufio.Reader, *http.Request) (*http.Response, error) { return nil, errErrorReader })
	app := New()
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	res, _ := benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, BenchmarkConfig{}, 0)
	require.Zero(t, res.N)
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

// benchmarkResult runs app.Benchmark on a request newReq builds under testing.Benchmark,
// as go test -bench runs a benchmark function, and returns the result with the response
// the last run returned. A positive parallelism is set with b.SetParallelism first.
func benchmarkResult(app *App, newReq func() *http.Request, cfg BenchmarkConfig, parallelism int) (testing.BenchmarkResult, *http.Response) {
	var resp *http.Response
	res := testing.Benchmark(func(b *testing.B) { //nolint:thelper // the literal is the benchmark function itself, not a helper
		if parallelism > 0 {
			b.SetParallelism(parallelism)
		}
		resp = app.Benchmark(b, newReq(), cfg)
	})
	return res, resp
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
				res, resp := benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, cfg, 0)
				require.Positive(t, res.N)
				require.Equal(t, StatusOK, resp.StatusCode)
				require.Equal(t, "ok", apptest.Body(t, resp))
				if parallel {
					require.GreaterOrEqual(t, calls.Load(), int64(res.N))
				} else {
					require.Equal(t, int64(res.N), calls.Load())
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
			res, _ := benchmarkResult(app, tc.req, tc.config, 0)
			require.Zero(t, res.N)
			apptest.ExpectBody(t, app, "/", StatusOK, "ok")
		})
	}
}

// benchFailsMidRunEnv lets Benchmark_App_Benchmark_FailsMidRun run instead of skipping.
const benchFailsMidRunEnv = "FIBER_BENCHMARK_FAILS_MID_RUN"

// A parallel benchmark that fails after its first round reports its own error, not
// RunParallel's. testing.Benchmark discards what a benchmark reports, so the benchmark
// runs in a subprocess of this test binary.
func Test_App_Benchmark_ReportsParallelFailure(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^$", "-test.bench=^Benchmark_App_Benchmark_FailsMidRun$", "-test.benchtime=1000x")
	cmd.Env = append(os.Environ(), benchFailsMidRunEnv+"=1")
	out, err := cmd.CombinedOutput()
	output := string(out)
	require.Error(t, err, output)
	require.Contains(t, output, errBenchNoResponse.Error(), output)
	require.NotContains(t, output, "body exited without pb.Next", output)
}

// Benchmark_App_Benchmark_FailsMidRun is the subprocess of the test above: its app answers
// the first requests, so the first round passes, and then closes every connection unanswered.
func Benchmark_App_Benchmark_FailsMidRun(b *testing.B) {
	if os.Getenv(benchFailsMidRunEnv) != "1" {
		b.Skip("runs as the subprocess of Test_App_Benchmark_ReportsParallelFailure")
	}
	var calls atomic.Int64
	app := New()
	app.Get("/", func(c Ctx) error {
		if calls.Add(1) > 5 {
			return c.Drop()
		}
		return c.SendString("ok")
	})
	app.Benchmark(b, apptest.Req(MethodGet, "/"), BenchmarkConfig{Parallel: true})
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
			res, resp := benchmarkResult(app, func() *http.Request { return apptest.Req(MethodGet, "/") }, cfg, 4)
			require.Positive(t, res.N)
			require.Equal(t, StatusOK, resp.StatusCode)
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
