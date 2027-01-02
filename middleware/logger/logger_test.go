//nolint:depguard // Because we test logging :D
package logger

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3/internal/bufpool"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	fiberlog "github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

const (
	pathFooBar = "/?foo=bar"
	httpProto  = "HTTP/1.1"
)

// conventions:ignore bench-loop: helper inherited from main; new benchmarks keep their loop
func benchmarkSetup(b *testing.B, app *fiber.App, uri string) {
	b.Helper()

	h := app.Handler()

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI(uri)

	b.ReportAllocs()

	for b.Loop() {
		h(fctx)
	}
}

// conventions:ignore bench-loop: helper inherited from main; new benchmarks keep their loop
func benchmarkSetupParallel(b *testing.B, app *fiber.App, path string) {
	b.Helper()

	handler := app.Handler()

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		fctx := &fasthttp.RequestCtx{}
		fctx.Request.Header.SetMethod(fiber.MethodGet)
		fctx.Request.SetRequestURI(path)

		for pb.Next() {
			handler(fctx)
		}
	})
}

// loggerTestBuf returns a new buffer for a logger to write to. It does not come
// from the pool: a request that outlives its test, because app.Test timed out,
// could still log into the buffer after it went back.
func loggerTestBuf() *bufpool.Buffer { return &bufpool.Buffer{} }

// loggerTestApp returns an app whose first middleware is the logger configured
// by cfg, plus the buffer it writes to: the copy of cfg the logger gets
// has its Stream replaced by that buffer. appCfg, when given, configures the
// app itself.
func loggerTestApp(t *testing.T, cfg *Config, appCfg ...fiber.Config) (*fiber.App, *bufpool.Buffer) {
	t.Helper()

	buf := loggerTestBuf()
	logCfg := *cfg
	logCfg.Stream = buf
	app := fiber.New(appCfg...)
	app.Use(New(logCfg))
	return app, buf
}

// Test_Logger_TestBuf_LateWrite covers a request that outlives the test that
// sent it: its log line must not race with the release of the test's buffer.
func Test_Logger_TestBuf_LateWrite(t *testing.T) {
	t.Parallel()
	release, logged := make(chan struct{}), make(chan struct{})
	// Registered before the buffer is taken, so it runs after any cleanup of it.
	t.Cleanup(func() { apptest.Recv(t, logged, 5*time.Second, "the late log line") })

	app, _ := loggerTestApp(t, &Config{Format: "late", Done: func(fiber.Ctx, []byte) { close(logged) }})
	app.Get("/", func(c fiber.Ctx) error {
		<-release
		return c.SendStatus(fiber.StatusOK)
	})

	_, err := app.Test(apptest.Req(fiber.MethodGet, "/"), fiber.TestConfig{Timeout: 10 * time.Millisecond, FailOnTimeout: true})
	close(release)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
}

// loggerTestTag returns a LogFunc that writes s.
func loggerTestTag(s string) LogFunc {
	return func(output Buffer, _ fiber.Ctx, _ *Data, _ string) (int, error) { return output.WriteString(s) }
}

// loggerTestLog sends one GET / that its handler answers with 200 through a
// logger configured by cfg and returns what the logger wrote.
func loggerTestLog(t *testing.T, cfg *Config) string {
	t.Helper()

	app, buf := loggerTestApp(t, cfg)
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	apptest.Expect(t, app, "/", fiber.StatusOK)
	return buf.String()
}

// loggerTestLocals returns a handler that stores v under "demo" in the request locals, unless v is nil.
func loggerTestLocals(v any) fiber.Handler {
	return func(c fiber.Ctx) error {
		if v != nil {
			c.Locals("demo", v)
		}
		return c.SendStatus(fiber.StatusOK)
	}
}

// loggerTestStream answers with a chunked event stream of ten messages.
func loggerTestStream(c fiber.Ctx) error {
	c.Set("Connection", "keep-alive")
	c.Set("Transfer-Encoding", "chunked")
	c.RequestCtx().SetBodyStreamWriter(func(w *bufio.Writer) {
		var i int
		for {
			i++
			msg := fmt.Sprintf("%d - the time is %v", i, time.Now())
			fmt.Fprintf(w, "data: Message: %s\n\n", msg)
			err := w.Flush()
			if err != nil {
				break
			}
			if i == 10 {
				break
			}
		}
	})
	return nil
}

// Test_Logger_Output pins the exact line the logger writes for one request,
// one scenario per row. The handler answers every method and path; a row
// without one registers no route, so its request is a 404.
func Test_Logger_Output(t *testing.T) {
	t.Parallel()
	const customTag = "it is a custom tag"
	bytesCfg := Config{Format: "${bytesReceived} ${bytesSent} ${status}"}
	localsCfg := Config{Format: "${locals:demo}"}
	templateErr := errors.New("template failure")
	colors := fiber.DefaultColors
	hello := func(c fiber.Ctx) error { return c.SendString("Hello fiber!") }
	testHeader := apptest.WithHeader("test", "Hello fiber!")
	content := func(c fiber.Ctx) error {
		c.Response().Header.SetContentLength(5)
		return c.SendString("hello")
	}
	postBody := httptest.NewRequest(fiber.MethodPost, "/", bytes.NewReader([]byte("Hello")))
	postBody.Header.Set(fiber.HeaderContentType, fiber.MIMEOctetStream)

	for _, tc := range []struct {
		handler fiber.Handler
		req     *http.Request // overrides target and opts
		name    string
		target  string // defaults to "/"
		want    string
		opts    []apptest.Option
		cfg     Config
		status  int // defaults to 200
	}{
		{
			name:    "error tag",
			cfg:     Config{Format: "${error}"},
			handler: func(_ fiber.Ctx) error { return errors.New("some random error") },
			status:  fiber.StatusInternalServerError,
			want:    "some random error",
		},
		{
			name:   "queryParams tag",
			cfg:    Config{Format: "${queryParams}"},
			target: "/?foo=bar&baz=moz",
			status: fiber.StatusNotFound,
			want:   "foo=bar&baz=moz",
		},
		{
			name:    "reqHeader tag",
			cfg:     Config{Format: "${reqHeader:test}"},
			handler: hello,
			opts:    []apptest.Option{testHeader},
			status:  fiber.StatusOK,
			want:    "Hello fiber!",
		},
		{
			name: "custom tag",
			cfg: Config{
				Format:     "${custom_tag}",
				CustomTags: map[string]LogFunc{"custom_tag": loggerTestTag(customTag)},
			},
			handler: hello,
			opts:    []apptest.Option{testHeader},
			status:  fiber.StatusOK,
			want:    customTag,
		},
		{
			name: "failing tag leaves its error in the line",
			cfg: Config{
				Format: "${fail}",
				CustomTags: map[string]LogFunc{
					"fail": func(_ Buffer, _ fiber.Ctx, _ *Data, _ string) (int, error) { return 0, templateErr },
				},
			},
			status: fiber.StatusNotFound,
			want:   templateErr.Error(),
		},
		{
			name:   "every tag",
			cfg:    Config{Format: "${pid}${reqHeaders}${referer}${scheme}${protocol}${ip}${ips}${host}${url}${ua}${body}${route}${black}${red}${green}${yellow}${blue}${magenta}${cyan}${white}${reset}${error}${reqHeader:test}${query:test}${form:test}${cookie:test}"},
			target: pathFooBar,
			status: fiber.StatusNotFound,
			want:   fmt.Sprintf("%dHost=example.comhttpHTTP/1.10.0.0.0example.com/?foo=bar/%s%s%s%s%s%s%s%s%sNot Found", os.Getpid(), colors.Black, colors.Red, colors.Green, colors.Yellow, colors.Blue, colors.Magenta, colors.Cyan, colors.White, colors.Reset),
		},
		{
			name:   "forced colors",
			cfg:    Config{Format: "${ip}${status}${method}${path}${error}\n", DisableColors: true, ForceColors: true},
			status: fiber.StatusNotFound,
			want:   fmt.Sprintf("0.0.0.0%s404%s%sGET%s/%sNot Found%s\n", colors.Yellow, colors.Reset, colors.Cyan, colors.Reset, colors.Red, colors.Reset),
		},
		{
			name:    "resBody tag, GET",
			cfg:     Config{Format: "${resBody}"},
			handler: func(c fiber.Ctx) error { return c.SendString("Sample response body") },
			want:    "Sample response body",
		},
		{
			name:    "resBody tag, POST",
			cfg:     Config{Format: "${resBody}"},
			handler: func(c fiber.Ctx) error { return c.Send([]byte("Post in test")) },
			req:     apptest.Req(fiber.MethodPost, "/test"),
			want:    "Post in test",
		},
		{name: "bytes tags, request body", cfg: bytesCfg, handler: content, req: postBody, want: "5 5 200"},
		{name: "bytes tags, no content length", cfg: bytesCfg, handler: hello, want: "-2 0 200"},
		{name: "bytes tags, content length", cfg: bytesCfg, handler: content, target: "/content", want: "-2 5 200"},
		// -2 means identity, -1 means chunked
		{name: "bytes tags, stream", cfg: bytesCfg, handler: loggerTestStream, want: "-2 -1 200"},
		{name: "locals tag", cfg: localsCfg, handler: loggerTestLocals("johndoe"), want: "johndoe"},
		{name: "locals tag, int", cfg: localsCfg, handler: loggerTestLocals(55), want: "55"},
		{name: "locals tag, unset", cfg: localsCfg, handler: loggerTestLocals(nil)},
		// Each arm of the type switch behind ${locals:}. The []byte arm has its own scrubbing call, so a []byte local
		// carrying CR/LF must be scrubbed like the string one, or a handler stashing raw request bytes in Locals would
		// reopen the injection the scrubbing closes.
		{name: "locals tag, bytes", cfg: localsCfg, handler: loggerTestLocals([]byte("a\r\nb")), want: "a  b"},
		{name: "locals tag, string", cfg: localsCfg, handler: loggerTestLocals("a\r\nb"), want: "a  b"},
		{
			name: "locals tag, other type", cfg: localsCfg, want: "{a  b}",
			handler: loggerTestLocals(struct{ V string }{"a\r\nb"}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, buf := loggerTestApp(t, &tc.cfg)
			if tc.handler != nil {
				app.All("/*", tc.handler)
			}

			req := tc.req
			if req == nil {
				req = apptest.Req(fiber.MethodGet, cmp.Or(tc.target, "/"), tc.opts...)
			}
			apptest.Expect(t, app, req, cmp.Or(tc.status, fiber.StatusOK))
			require.Equal(t, tc.want, buf.String())
		})
	}
}

func Test_Logger_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

func Test_Logger_Done(t *testing.T) {
	t.Parallel()
	buf := bytes.NewBuffer(nil)
	app := fiber.New()

	app.Use(New(Config{
		Done: func(c fiber.Ctx, logString []byte) {
			if c.Response().StatusCode() == fiber.StatusOK {
				_, err := buf.Write(logString)
				require.NoError(t, err)
			}
		},
	})).Get("/logging", func(ctx fiber.Ctx) error { return ctx.SendStatus(fiber.StatusOK) })

	apptest.Expect(t, app, "/logging", fiber.StatusOK)
	require.Positive(t, buf.Len(), 0)
}

func Test_Logger_TimeUpdaterStopsOnDone(t *testing.T) {
	t.Parallel()
	var timestamp atomic.Value
	timestamp.Store(time.Now().Format(time.RFC3339Nano))

	done := make(chan struct{})
	cfg := Config{
		Format:           "${time}",
		TimeFormat:       time.RFC3339Nano,
		TimeInterval:     5 * time.Millisecond,
		timeZoneLocation: time.Local,
		TimeDone:         done,
	}

	stoppedCh := startTimestampUpdaterWithStop(&timestamp, &cfg)

	initial, ok := timestamp.Load().(string)
	require.True(t, ok)
	// Wait for a tick rather than assume one lands inside a fixed sleep: the
	// updater is a goroutine on a 5ms ticker, and a loaded machine ran the whole
	// sleep before scheduling it.
	require.Eventually(t, func() bool {
		updated, isString := timestamp.Load().(string)
		return isString && updated != initial
	}, time.Second, time.Millisecond, "timestamp was never updated")

	close(done)
	apptest.Recv(t, stoppedCh, time.Second, "timestamp updater did not stop")
	stopped, ok := timestamp.Load().(string)
	require.True(t, ok)
	time.Sleep(20 * time.Millisecond)
	finalValue, ok := timestamp.Load().(string)
	require.True(t, ok)
	require.Equal(t, stopped, finalValue)
}

func Test_Logger_TimestampUpdater_StopsImmediatelyWithoutTimeTag(t *testing.T) {
	t.Parallel()
	var timestamp atomic.Value
	timestamp.Store(time.Now().Format(time.RFC3339Nano))

	stoppedCh := startTimestampUpdaterWithStop(&timestamp, &Config{Format: "${pid}"})

	apptest.Recv(t, stoppedCh, time.Second, "timestamp updater did not stop immediately")
}

func Test_Logger_Filter(t *testing.T) {
	t.Parallel()
	t.Run("Test Not Found", func(t *testing.T) {
		t.Parallel()
		// Return true to skip logging for all requests != 404
		app, logOutput := loggerTestApp(t, &Config{
			Skip: func(c fiber.Ctx) bool { return c.Response().StatusCode() != fiber.StatusNotFound },
		})

		apptest.Expect(t, app, "/nonexistent", fiber.StatusNotFound)
		require.Contains(t, logOutput.String(), "404")
	})

	t.Run("Test OK", func(t *testing.T) {
		t.Parallel()
		// Return true to skip logging for all requests == 200
		app, logOutput := loggerTestApp(t, &Config{
			Skip: func(c fiber.Ctx) bool { return c.Response().StatusCode() == fiber.StatusOK },
		})
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

		apptest.Expect(t, app, "/", fiber.StatusOK)
		require.NotContains(t, logOutput.String(), "200")
	})

	t.Run("Always Skip", func(t *testing.T) {
		t.Parallel()
		app, logOutput := loggerTestApp(t, &Config{Skip: func(_ fiber.Ctx) bool { return true }})
		app.Get("/something", func(c fiber.Ctx) error { return c.Status(fiber.StatusTeapot).SendString("I'm a teapot") })

		apptest.Do(t, app, "/something")
		require.Empty(t, logOutput.String())
	})

	t.Run("Never Skip", func(t *testing.T) {
		t.Parallel()
		app, logOutput := loggerTestApp(t, &Config{Skip: func(_ fiber.Ctx) bool { return false }})
		app.Get("/always", func(c fiber.Ctx) error { return c.Status(fiber.StatusTeapot).SendString("Teapot again") })

		apptest.Do(t, app, "/always")
		require.Contains(t, logOutput.String(), strconv.Itoa(fiber.StatusTeapot))
	})

	t.Run("Skip /healthz", func(t *testing.T) {
		t.Parallel()
		app, logOutput := loggerTestApp(t, &Config{Skip: func(c fiber.Ctx) bool { return c.Path() == "/healthz" }})
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello World!") })
		app.Get("/healthz", func(c fiber.Ctx) error { return c.SendString("OK") })

		apptest.Do(t, app, "/")
		require.Contains(t, logOutput.String(), "200")

		logOutput.Reset()
		apptest.Do(t, app, "/healthz")
		require.Empty(t, logOutput.String())
	})
}

func Test_Logger_ErrorTimeZone(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	app.Use(New(Config{TimeZone: "invalid"}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

// conventions:ignore parallel: redirects the output of the package-global fiberlog logger
func Test_Logger_LoggerToWriter(t *testing.T) {
	app := fiber.New()

	buf := loggerTestBuf()

	logger := fiberlog.DefaultLogger[*log.Logger]()
	stdlogger := logger.Logger()
	stdlogger.SetFlags(0)
	logger.SetOutput(buf)
	t.Cleanup(func() { logger.SetOutput(os.Stderr) })

	testCases := []struct {
		levelStr string
		level    fiberlog.Level
	}{
		{level: fiberlog.LevelTrace, levelStr: "Trace"},
		{level: fiberlog.LevelDebug, levelStr: "Debug"},
		{level: fiberlog.LevelInfo, levelStr: "Info"},
		{level: fiberlog.LevelWarn, levelStr: "Warn"},
		{level: fiberlog.LevelError, levelStr: "Error"},
	}

	for _, tc := range testCases {
		level := strconv.Itoa(int(tc.level))
		t.Run(level, func(t *testing.T) {
			buf.Reset()

			app.Use("/"+level, New(Config{Format: "${error}", Stream: LoggerToWriter(logger, tc.level)}))

			app.Get("/"+level, func(_ fiber.Ctx) error { return errors.New("some random error") })

			apptest.Expect(t, app, "/"+level, fiber.StatusInternalServerError)
			require.Equal(t, "["+tc.levelStr+"] some random error\n", buf.String())
		})

		require.Panics(t, func() { LoggerToWriter(logger, fiberlog.LevelPanic) })

		require.Panics(t, func() { LoggerToWriter(logger, fiberlog.LevelFatal) })

		require.Panics(t, func() { LoggerToWriter[any](nil, fiberlog.LevelFatal) })
	}
}

// loggerTestOutput is a Config.Stream that counts the writes it receives and,
// when err is set, rejects every one of them with it.
type loggerTestOutput struct {
	err    error
	writes int
}

func (o *loggerTestOutput) Write(b []byte) (int, error) {
	o.writes++
	if o.err != nil {
		return 0, o.err
	}
	return len(b), nil
}

// Test_Logger_StreamWrites counts the writes made to Config.Stream for one
// request. A stream that rejects the line is written the error text as well;
// one that takes it is written the line only.
func Test_Logger_StreamWrites(t *testing.T) {
	t.Parallel()
	errFakeOutput := errors.New("fake output")

	for _, tc := range []struct {
		err           error
		name          string
		writes        int
		disableColors bool
	}{
		{name: "error output without color", disableColors: true, err: errFakeOutput, writes: 2},
		{name: "error output", err: errFakeOutput, writes: 2},
		{name: "enable colors", writes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := &loggerTestOutput{err: tc.err}
			app := fiber.New()
			app.Use(New(Config{Stream: out, DisableColors: tc.disableColors}))

			apptest.Expect(t, app, "/", fiber.StatusNotFound)
			require.Equal(t, tc.writes, out.writes)
		})
	}
}

// Test_AppendIntPadded pins the right-align pad loop directly: statuses are
// almost always exactly width 3, so the end-to-end test below cannot
// exercise the padding (and net/http rejects 2-digit status lines).
func Test_AppendIntPadded(t *testing.T) {
	t.Parallel()
	buf := loggerTestBuf()

	testCases := []struct {
		expected string
		v        int
		width    int
	}{
		{"  5", 5, 3},
		{" 99", 99, 3},
		{"404", 404, 3},
		{"1000", 1000, 3},
		{" -1", -1, 3},
	}
	for _, tc := range testCases {
		buf.Reset()
		appendIntPadded(buf, tc.v, tc.width)
		require.Equal(t, tc.expected, buf.String(), "appendIntPadded(%d, %d)", tc.v, tc.width)
	}
}

// Test_Logger_DefaultFormat_WithoutColor pins the byte layout of the
// non-color default line, in particular the width-3 right-aligned status
// field that is appended digit-wise without an intermediate string.
func Test_Logger_DefaultFormat_WithoutColor(t *testing.T) {
	t.Parallel()
	app, buf := loggerTestApp(t, &Config{DisableColors: true})
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNotFound) })

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
	require.Contains(t, buf.String(), " | 404 | ", "status field must be width-3 with separators")
	require.Contains(t, buf.String(), " | GET     | ", "method field must be width-7, left aligned")
}

func Test_Logger_UnknownTagPanicsWithTypedError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		format   string
		wantTag  string
		wantPara string
	}{
		{name: "parametric tag", format: "${missing:value}", wantTag: "missing:value", wantPara: "value"},
		{name: "bare tag", format: "${missing}", wantTag: "missing"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				r := recover()
				require.NotNil(t, r, "New must panic for unknown tag")

				err, ok := r.(error)
				require.True(t, ok, "panic value must be an error, got %T", r)
				require.ErrorIs(t, err, ErrUnknownTag)

				var typed *UnknownTagError
				require.ErrorAs(t, err, &typed)
				require.Equal(t, tt.wantTag, typed.Tag)
				require.Equal(t, tt.wantPara, typed.Param)
				require.EqualError(t, err, `logger: unknown template tag: "`+tt.wantTag+`"`)
			}()

			New(Config{Format: tt.format})
		})
	}
}

// Test_Logger_NamedFormats pins the layout of the exported format constants.
// The timestamp is matched, not compared, because it moves with the clock.
func Test_Logger_NamedFormats(t *testing.T) {
	t.Parallel()
	const (
		method    = fiber.MethodGet
		status    = fiber.StatusNotFound
		ip        = "0.0.0.0"
		bytesSent = 0
		referer   = "http://example.com"
		ua        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/74.0.3729.169 Safari/537.36"
	)
	msg := fmt.Sprintf("%s %s responded with %d", method, pathFooBar, status)

	for _, tc := range []struct {
		name    string
		format  string
		pattern string
		opts    []apptest.Option
	}{
		{
			name:    "CLF",
			format:  CommonFormat,
			pattern: fmt.Sprintf(`0\.0\.0\.0 - - \[\d{2}:\d{2}:\d{2}\] "%s %s %s" %d %d`, method, regexp.QuoteMeta(pathFooBar), httpProto, status, bytesSent),
		},
		{
			name:    "combined CLF",
			format:  CombinedFormat,
			opts:    []apptest.Option{apptest.WithHeader("Referer", referer), apptest.WithHeader("User-Agent", ua)},
			pattern: fmt.Sprintf(`0\.0\.0\.0 - - \[\d{2}:\d{2}:\d{2}\] "%s %s %s" %d %d "%s" "%s"`, method, regexp.QuoteMeta(pathFooBar), httpProto, status, bytesSent, regexp.QuoteMeta(referer), regexp.QuoteMeta(ua)), //nolint:gocritic // double quoting for regex and string is not needed
		},
		{
			name:    "JSON",
			format:  JSONFormat,
			pattern: fmt.Sprintf(`\{"time":"\d{2}:\d{2}:\d{2}","ip":"%s","method":%q,"url":"%s","status":%d,"bytesSent":%d\}`, regexp.QuoteMeta(ip), method, regexp.QuoteMeta(pathFooBar), status, bytesSent), //nolint:gocritic // double quoting for regex and string is not needed
		},
		{
			name:    "ECS",
			format:  ECSFormat,
			pattern: fmt.Sprintf(`\{"@timestamp":"\d{2}:\d{2}:\d{2}","ecs":\{"version":"1.6.0"\},"client":\{"ip":"%s"\},"http":\{"request":\{"method":%q,"url":"%s","protocol":%q\},"response":\{"status_code":%d,"body":\{"bytes":%d\}\}\},"log":\{"level":"INFO","logger":"fiber"\},"message":"%s"\}`, regexp.QuoteMeta(ip), method, regexp.QuoteMeta(pathFooBar), httpProto, status, bytesSent, regexp.QuoteMeta(msg)), //nolint:gocritic // double quoting for regex and string is not needed
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, buf := loggerTestApp(t, &Config{Format: tc.format})

			apptest.Expect(t, app, apptest.Req(method, pathFooBar, tc.opts...), status)
			require.Regexp(t, tc.pattern, buf.String())
		})
	}
}

func getLatencyTimeUnits() []struct {
	unit string
	div  time.Duration
} {
	// windows does not support µs sleep precision
	// https://github.com/golang/go/issues/29485
	if runtime.GOOS == "windows" {
		return []struct {
			unit string
			div  time.Duration
		}{
			{unit: "ms", div: time.Millisecond},
			{unit: "s", div: time.Second},
		}
	}
	return []struct {
		unit string
		div  time.Duration
	}{
		{unit: "µs", div: time.Microsecond},
		{unit: "ms", div: time.Millisecond},
		{unit: "s", div: time.Second},
	}
}

// Test_Logger_WithLatency checks that the latency is rendered in the unit that
// fits its magnitude, both through the ${latency} tag and in the default format.
// The latency is injected through LoggerFunc, so no request has to be slow.
func Test_Logger_WithLatency(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		// latency extracts the rendered latency from what was logged.
		latency func(logged []byte) []byte
		name    string
		format  string
		timeout time.Duration
	}{
		{
			name:    "latency tag",
			format:  "${latency}",
			timeout: 3 * time.Second,
			latency: func(logged []byte) []byte { return logged },
		},
		{
			// The latency is the third column of the default line.
			name:    "default format",
			timeout: 2 * time.Second,
			latency: func(logged []byte) []byte { return bytes.Split(logged, []byte(" | "))[2] },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var latencyDuration time.Duration
			fixedStart := time.Unix(0, 0)
			app, buff := loggerTestApp(t, &Config{
				Format: tc.format,
				LoggerFunc: func(c fiber.Ctx, data *Data, cfg *Config) error {
					data.Start = fixedStart
					data.Stop = fixedStart.Add(latencyDuration)
					return defaultLoggerInstance(c, data, cfg)
				},
			})

			app.Get("/test", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			for _, tu := range getLatencyTimeUnits() {
				latencyDuration = tu.div

				resp := apptest.Do(t, app, "/test", fiber.TestConfig{Timeout: tc.timeout, FailOnTimeout: true})
				require.Equal(t, fiber.StatusOK, resp.StatusCode)

				latency := tc.latency(buff.Bytes())
				require.True(t, bytes.HasSuffix(latency, []byte(tu.unit)), "Expected latency to be in %s, got %s", tu.unit, latency)

				buff.Reset()
			}
		})
	}
}

func Test_Logger_ReqHeaders_Order(t *testing.T) {
	t.Parallel()
	app, buf := loggerTestApp(t, &Config{Format: "${reqHeaders}\n"})

	// A map is read in a new order every time, so one request could pass by chance.
	for range 20 {
		buf.Reset()
		req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-C", "1"), apptest.WithHeader("X-A", "1"),
			apptest.WithHeader("X-D", "1"), apptest.WithHeader("X-B", "1"))
		apptest.Expect(t, app, req, fiber.StatusNotFound)
		require.Equal(t, "Host=example.com&X-A=1&X-B=1&X-C=1&X-D=1\n", buf.String())
	}
}

func Test_Logger_ReqHeaders_DeepName(t *testing.T) {
	t.Parallel()
	app, buf := loggerTestApp(t, &Config{Format: "${reqHeaders} | ${method} ${path}\n"})

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(strings.Repeat("a.", 64)+"a", "1"))
	apptest.Expect(t, app, req, fiber.StatusNotFound)

	require.Contains(t, buf.String(), "A"+strings.Repeat(".a", 64)+"=1")
	require.True(t, strings.HasSuffix(buf.String(), " | GET /\n"), buf.String())
}

func Test_Logger_Data_Race(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	app.Use(New(ConfigDefault))
	app.Use(New(Config{
		Format: "${time} | ${pid} | ${locals:requestid} | ${status} | ${latency} | ${method} | ${path}\n",
	}))

	app.Get("/", func(c fiber.Ctx) error { return c.SendString("hello") })

	var (
		resp1, resp2 *http.Response
		err1, err2   error
	)
	wg := &sync.WaitGroup{}
	wg.Go(func() { resp1, err1 = app.Test(httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)) })
	resp2, err2 = app.Test(httptest.NewRequest(fiber.MethodGet, "/", http.NoBody))
	wg.Wait()

	require.NoError(t, err1)
	require.Equal(t, fiber.StatusOK, resp1.StatusCode)
	require.NoError(t, err2)
	require.Equal(t, fiber.StatusOK, resp2.StatusCode)
}

func Test_Logger_TimeUpdatesAfterInterval(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer

	app := fiber.New()
	app.Use(New(Config{
		Format:       "${time}",
		TimeFormat:   time.RFC3339Nano,
		TimeInterval: 10 * time.Millisecond,
		Stream:       &buf,
	}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })

	apptest.Expect(t, app, "/", fiber.StatusNoContent)
	first := buf.String()
	require.NotEmpty(t, first)

	var second string
	require.Eventually(t, func() bool {
		buf.Reset()

		apptest.Expect(t, app, "/", fiber.StatusNoContent)

		second = buf.String()
		return second != "" && second != first
	}, 200*time.Millisecond, 5*time.Millisecond)
}

func Test_Logger_SharedTimestampState(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("test/zone", 3600)
	first := sharedTimestamp(time.RFC3339, loc, 10*time.Millisecond)
	second := sharedTimestamp(time.RFC3339, loc, 10*time.Millisecond)
	third := sharedTimestamp(time.RFC3339Nano, loc, 10*time.Millisecond)

	require.Same(t, first, second)
	require.NotSame(t, first, third)
	loaded, ok := first.Load().(string)
	require.True(t, ok)
	require.NotEmpty(t, loaded)
}

func Test_Response_Header(t *testing.T) {
	t.Parallel()
	buf := loggerTestBuf()

	app := fiber.New()

	app.Use(func(c fiber.Ctx) error {
		c.Response().Header.Set(fiber.HeaderXRequestID, "Hello fiber!")
		return c.Next()
	})
	app.Use(New(Config{Format: "${respHeader:X-Request-ID}", Stream: buf}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello fiber!") })

	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, "Hello fiber!", buf.String())
}

// Test_Logger_RegisteredTag renders a tag registered with RegisterTag, which a custom tag of the
// same name in the config overrides. Each row registers a tag name of its own.
func Test_Logger_RegisteredTag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		custom map[string]LogFunc
		name   string
		tag    string
		want   string
	}{
		{name: "registered", tag: "registered-test-tag", want: "registered"},
		{
			name:   "custom tag overrides registered tag",
			tag:    "registered-override-test-tag",
			custom: map[string]LogFunc{"registered-override-test-tag": loggerTestTag("override")},
			want:   "override",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, RegisterTag(tc.tag, loggerTestTag("registered")))

			app, buf := loggerTestApp(t, &Config{Format: "${" + tc.tag + "}", CustomTags: tc.custom})
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			apptest.Expect(t, app, "/", fiber.StatusOK)
			require.Equal(t, tc.want, buf.String())
		})
	}
}

func Test_Logger_RegisterTagRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, RegisterTag("", loggerTestTag("ignored")), ErrTagInvalid)
	require.ErrorIs(t, RegisterTag("missing", nil), ErrTagInvalid)
}

func Test_Logger_MustRegisterTagPanicsOnInvalidInput(t *testing.T) {
	t.Parallel()
	require.PanicsWithError(t, ErrTagInvalid.Error(), func() { MustRegisterTag("", loggerTestTag("ignored")) })
}

func Test_Logger_DataLegacyTemplateChains(t *testing.T) {
	t.Parallel()
	buf := loggerTestBuf()

	app := fiber.New()
	app.Use(New(Config{
		DisableColors: true,
		Format:        "${method} ${path}",
		LoggerFunc: func(c fiber.Ctx, data *Data, _ *Config) error {
			if len(data.TemplateChain) != len(data.LogFuncChain) {
				return fmt.Errorf("template/log func chain length mismatch: template=%d logfunc=%d", len(data.TemplateChain), len(data.LogFuncChain))
			}
			for i, logFunc := range data.LogFuncChain {
				switch {
				case logFunc == nil:
					if _, err := buf.Write(data.TemplateChain[i]); err != nil {
						return fmt.Errorf("write template chain: %w", err)
					}
				case data.TemplateChain[i] == nil:
					if _, err := logFunc(buf, c, data, ""); err != nil {
						return err
					}
				default:
					if _, err := logFunc(buf, c, data, string(data.TemplateChain[i])); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello fiber!") })

	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, "GET /", buf.String())
}

// runLoggerBenchmarks runs one sub-benchmark per logger setup: it builds the app of the setup and hands it
// to run with the path to request. Every logger writes to io.Discard unless its row names a Stream.
func runLoggerBenchmarks(b *testing.B, run func(b *testing.B, app *fiber.App, path string)) {
	b.Helper()

	hello := func(c fiber.Ctx) error { return c.SendString("Hello, World!") }
	helloWithHeader := func(c fiber.Ctx) error {
		c.Set("test", "test")
		return c.SendString("Hello, World!")
	}
	fiberLogger := fiberlog.DefaultLogger[*log.Logger]()
	fiberLogger.SetOutput(io.Discard)

	for _, bc := range []struct {
		handler fiber.Handler
		cfg     *Config // nil: no logger at all
		name    string
		path    string // defaults to "/"
	}{
		{name: "NoMiddleware", handler: hello},
		{name: "WithBytesAndStatus", cfg: &Config{Format: "${bytesReceived} ${bytesSent} ${status}"}, handler: helloWithHeader},
		{name: "DefaultFormat", cfg: &Config{}, handler: hello},
		{name: "DefaultFormatDisableColors", cfg: &Config{DisableColors: true}, handler: hello},
		{name: "DefaultFormatForceColors", cfg: &Config{ForceColors: true}, handler: hello},
		{name: "DefaultFormatWithFiberLog", cfg: &Config{Stream: LoggerToWriter(fiberLogger, fiberlog.LevelDebug)}, handler: hello},
		{name: "CommonFormat", cfg: &Config{Format: CommonFormat}, handler: hello},
		{
			name:    "WithTagParameter",
			cfg:     &Config{Format: "${bytesReceived} ${bytesSent} ${status} ${reqHeader:test}"},
			handler: helloWithHeader,
		},
		{name: "WithLocals", cfg: &Config{Format: "${locals:demo}"}, handler: func(c fiber.Ctx) error {
			c.Locals("demo", "johndoe")
			return c.SendStatus(fiber.StatusOK)
		}},
		{name: "WithLocalsInt", cfg: &Config{Format: "${locals:demo}"}, path: "/int", handler: func(c fiber.Ctx) error {
			c.Locals("demo", 55)
			return c.SendStatus(fiber.StatusOK)
		}},
		{
			name: "WithCustomDone",
			cfg: &Config{Done: func(c fiber.Ctx, logString []byte) {
				if c.Response().StatusCode() == fiber.StatusOK {
					io.Discard.Write(logString) //nolint:errcheck // ignore error
				}
			}},
			path:    "/logging",
			handler: func(ctx fiber.Ctx) error { return ctx.SendStatus(fiber.StatusOK) },
		},
		{
			name: "WithAllTags",
			cfg: &Config{
				Format: "${pid}${reqHeaders}${referer}${scheme}${protocol}${ip}${ips}${host}${url}${ua}${body}${route}${black}${red}${green}${yellow}${blue}${magenta}${cyan}${white}${reset}${error}${reqHeader:test}${query:test}${form:test}${cookie:test}",
			},
			handler: hello,
		},
		{name: "Streaming", cfg: &Config{Format: "${bytesReceived} ${bytesSent} ${status}"}, handler: loggerTestStream},
		{name: "WithBody", cfg: &Config{Format: "${resBody}"}, handler: func(c fiber.Ctx) error { return c.SendString("Sample response body") }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			app := fiber.New()
			if bc.cfg != nil {
				cfg := *bc.cfg
				if cfg.Stream == nil {
					cfg.Stream = io.Discard
				}
				app.Use(New(cfg))
			}
			path := cmp.Or(bc.path, "/")
			app.Get(path, bc.handler)
			run(b, app, path)
		})
	}
}

func Benchmark_Logger(b *testing.B) {
	runLoggerBenchmarks(b, benchmarkSetup)
}

func Benchmark_Logger_Parallel(b *testing.B) {
	runLoggerBenchmarks(b, benchmarkSetupParallel)
}

// failingBuffer is a Buffer whose WriteString starts failing after failAfter
// successful calls, so the error paths of writeSanitizedColored can be reached
// without a real failing sink.
type failingBuffer struct {
	*bufpool.Buffer
	failAfter int
	calls     int
}

var errWriteFailed = errors.New("write failed")

func (b *failingBuffer) WriteString(s string) (int, error) {
	if b.calls >= b.failAfter {
		return 0, errWriteFailed
	}
	b.calls++
	n, err := b.Buffer.WriteString(s)
	if err != nil {
		return n, fmt.Errorf("failingBuffer write string: %w", err)
	}
	return n, nil
}

// WriteByte fails after failAfter successful writes, counting against the
// same budget as WriteString, so the byte-at-a-time scratch writer can be
// made to fail mid-column.
func (b *failingBuffer) WriteByte(c byte) error {
	if b.calls >= b.failAfter {
		return errWriteFailed
	}
	b.calls++
	if err := b.Buffer.WriteByte(c); err != nil {
		return fmt.Errorf("failingBuffer write byte: %w", err)
	}
	return nil
}

func (b *failingBuffer) Write(p []byte) (int, error) {
	if b.calls >= b.failAfter {
		return 0, errWriteFailed
	}
	b.calls++
	n, err := b.Buffer.Write(p)
	if err != nil {
		return n, fmt.Errorf("failingBuffer write: %w", err)
	}
	return n, nil
}

// loggerTestAllWrites is a failAfter that no scenario comes close to using up,
// for the cases where every write is meant to succeed.
const loggerTestAllWrites = 99

// loggerTestWriteCase is one scenario for loggerTestWriteErrors: the sink takes
// failAfter writes and rejects every later one, and the function under test must
// then report wantN bytes written and leave exactly wantOut in the sink. Unless
// succeeds is set it must also return errWriteFailed. note says why those are
// the right values and is part of the failure message.
type loggerTestWriteCase struct {
	name      string
	wantOut   string
	note      string
	failAfter int
	wantN     int
	succeeds  bool
}

// loggerTestWriteErrors runs call against a failingBuffer once per case, in
// parallel subtests named after the cases. The contract it pins is the one a
// sink that fails partway through a column needs: the sequence stops at the
// failure, the error surfaces, and the returned byte count covers only what
// actually reached the sink. call receives the subtest's t for scenarios that
// need a fixture of their own.
func loggerTestWriteErrors(t *testing.T, call func(t *testing.T, sink Buffer) (int, error), cases []loggerTestWriteCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buf := &failingBuffer{Buffer: loggerTestBuf(), failAfter: tc.failAfter}

			n, err := call(t, buf)
			if tc.succeeds {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errWriteFailed)
			}
			require.Equal(t, tc.wantN, n, tc.note)
			require.Equal(t, tc.wantOut, buf.String(), tc.note)
		})
	}
}

// Test_writeSanitizedColored_PropagatesWriteErrors pins the short-circuits in
// writeSanitizedColored. A sink that fails partway must stop the sequence and
// surface the error rather than writing a reset escape with no matching color
// (or silently dropping the failure), and the byte count returned must reflect
// only what actually reached the sink.
func Test_writeSanitizedColored_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	const color, value, reset = "<c>", "va\nlue", "<r>"

	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return writeSanitizedColored(sink, color, value, reset)
	}, []loggerTestWriteCase{
		{name: "color write fails", failAfter: 0, note: "nothing may reach the sink once the color fails"},
		{name: "value write fails", failAfter: 1, wantN: len(color), wantOut: color, note: "only the color made it out, and the reset must not be written after a failure"},
		{name: "reset write fails", failAfter: 2, wantN: len(color) + len(value), wantOut: "<c>va lue", note: "the color and value made it out, the reset did not"},
		{
			name: "all writes succeed", failAfter: loggerTestAllWrites, succeeds: true,
			wantN: len(color) + len(value) + len(reset), wantOut: "<c>va lue<r>",
			note: "the value is scrubbed but the color escapes pass through verbatim",
		},
	})
}

// Buffer is a public type — Config.LoggerFunc is handed one — so a sink that
// fails partway through a column is reachable by anything a user plugs in. The
// tests below pin the same contract Test_writeSanitizedColored_PropagatesWriteErrors
// pins for the sanitized writer: the column stops at the failure, the error
// surfaces, and the returned byte count covers only what actually reached the
// sink.

// Test_appendIntTag_PropagatesWriteErrors covers the padded integer column the
// colored ${status} tag writes through. 7 in a width of 3 needs two padding
// spaces, so the padding and the digit can fail independently.
func Test_appendIntTag_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return appendIntTag(sink, 7, 3)
	}, []loggerTestWriteCase{
		{name: "padding write fails", failAfter: 0},
		{name: "digit write fails", failAfter: 2, wantN: 2, wantOut: "  ", note: "both padding spaces made it out, the digit did not"},
		{name: "all writes succeed", failAfter: loggerTestAllWrites, succeeds: true, wantN: 3, wantOut: "  7"},
	})
}

// Test_appendInt_PropagatesWriteErrors covers the unpadded integer the
// uncolored ${status}, ${bytesSent} and ${bytesReceived} tags write.
func Test_appendInt_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return appendInt(sink, 200)
	}, []loggerTestWriteCase{
		{name: "second digit write fails", failAfter: 1, wantN: 1, wantOut: "2", note: "only the first digit made it out"},
	})
}

// Test_appendDurationTag_PropagatesWriteErrors covers the ${latency} column.
// Its padding is counted in runes, so a duration rendering "µs" still has to
// stop and report in bytes.
func Test_appendDurationTag_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	const (
		width  = 13
		padded = "        145µs"
	)
	d := 145 * time.Microsecond // "145µs": 5 runes, 6 bytes

	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return appendDurationTag(sink, d, width)
	}, []loggerTestWriteCase{
		{name: "padding write fails", failAfter: 0},
		// Eight spaces pad "145µs" to 13 columns; the ninth write is the
		// first byte of the duration itself.
		{name: "duration write fails", failAfter: 8, wantN: 8, wantOut: "        ", note: "the padding made it out, the duration did not"},
		{
			name: "all writes succeed", failAfter: loggerTestAllWrites, succeeds: true,
			wantN: len(padded), wantOut: padded,
			note: "padded to 13 columns, which is 14 bytes because of the two-byte micro sign",
		},
	})
	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return appendDurationTag(sink, d, 2)
	}, []loggerTestWriteCase{
		{
			name: "value wider than the column", failAfter: loggerTestAllWrites, succeeds: true,
			wantN: len("145µs"), wantOut: "145µs",
			note: "a latency past the column width is written whole, with no padding",
		},
	})
}

// Test_writeColored_PropagatesWriteErrors covers the colored ${method} tag.
func Test_writeColored_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	const color, value, reset = "<c>", "GET", "<r>"

	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return writeColored(sink, color, value, reset)
	}, []loggerTestWriteCase{
		{name: "color write fails", failAfter: 0},
		{name: "value write fails", failAfter: 1, wantN: len(color), wantOut: color, note: "the reset must not follow a failed value"},
		{name: "reset write fails", failAfter: 2, wantN: len(color) + len(value), wantOut: color + value},
		{
			name: "all writes succeed", failAfter: loggerTestAllWrites, succeeds: true,
			wantN: len(color) + len(value) + len(reset), wantOut: color + value + reset,
			note: "the method is written verbatim, as the uncolored branch writes it",
		},
	})
}

// Test_writeColoredInt_PropagatesWriteErrors covers the colored ${status} tag,
// which wraps the padded integer column in the two color escapes.
func Test_writeColoredInt_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	const color, reset = "<c>", "<r>"

	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return writeColoredInt(sink, color, 200, 3, reset)
	}, []loggerTestWriteCase{
		{name: "color write fails", failAfter: 0},
		{name: "status write fails", failAfter: 1, wantN: len(color), wantOut: color, note: "the reset must not follow a failed status"},
		// One WriteString for the color, then three WriteByte calls for the
		// digits; the fifth write is the reset.
		{name: "reset write fails", failAfter: 4, wantN: len(color) + 3, wantOut: color + "200"},
		{
			name: "all writes succeed", failAfter: loggerTestAllWrites, succeeds: true,
			wantN: len(color) + 3 + len(reset), wantOut: color + "200" + reset,
		},
	})
	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return writeColoredInt(sink, color, 200, 1, reset)
	}, []loggerTestWriteCase{
		{
			name: "value wider than the column", failAfter: loggerTestAllWrites, succeeds: true,
			wantN: len(color) + 3 + len(reset), wantOut: color + "200" + reset,
			note: "a status past the column width is written whole, with no padding",
		},
	})
}

// Test_writeJSONString_PropagatesWriteErrors covers a value split at a tab, which is written in parts.
func Test_writeJSONString_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	loggerTestWriteErrors(t, func(_ *testing.T, sink Buffer) (int, error) {
		return writeJSONString(sink, "a\tb")
	}, []loggerTestWriteCase{
		{name: "value write fails", failAfter: 0},
		{name: "tab write fails", failAfter: 1, wantN: 1, wantOut: "a"},
		{name: "rest write fails", failAfter: 2, wantN: 3, wantOut: `a\t`},
		{name: "all writes succeed", failAfter: loggerTestAllWrites, succeeds: true, wantN: 4, wantOut: `a\tb`},
	})
}

// Test_Logger_SanitizesControlBytes ensures user-controlled values cannot
// inject CR/LF (or other C0/DEL bytes) into a log line and forge log entries.
// See https://github.com/gofiber/fiber/issues/4341.
func Test_Logger_SanitizesControlBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		build        func() *http.Request
		name         string
		format       string
		expected     string
		unescapePath bool
	}{
		{
			name:   "query",
			format: "${query:q}",
			build: func() *http.Request {
				return httptest.NewRequest(fiber.MethodGet, "/?q=a%0d%0a200+GET+/legit", http.NoBody)
			},
			expected: "a  200 GET /legit",
		},
		{
			name:   "body",
			format: "${body}",
			build: func() *http.Request {
				req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("a\r\nb\x00c"))
				req.Header.Set(fiber.HeaderContentType, fiber.MIMETextPlain)
				return req
			},
			expected: "a  b c",
		},
		{
			name:     "tab is preserved",
			format:   "${query:q}",
			build:    func() *http.Request { return httptest.NewRequest(fiber.MethodGet, "/?q=a%09b", http.NoBody) },
			expected: "a\tb",
		},
		{
			// The decoded-path case: with UnescapePath enabled c.Path() carries
			// the percent-decoded bytes, so ${path} would otherwise emit raw CRLF.
			name:         "decoded path",
			format:       "${path}",
			unescapePath: true,
			build:        func() *http.Request { return httptest.NewRequest(fiber.MethodGet, "/admin%0d%0a200", http.NoBody) },
			expected:     "/admin  200",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app, buf := loggerTestApp(t, &Config{Format: tt.format}, fiber.Config{UnescapePath: tt.unescapePath})
			app.Add([]string{fiber.MethodGet, fiber.MethodPost}, "/", func(c fiber.Ctx) error {
				return c.SendString("ok")
			})

			apptest.Do(t, app, tt.build())
			require.Equal(t, tt.expected, buf.String())
		})
	}
}

// Test_Logger_DefaultFormat_SanitizesControlBytes covers the default logger
// configuration, which takes defaultLoggerInstance's hand-written fast path
// instead of the tag map. Without scrubbing there, plain logger.New() — by far
// the most common setup — still lets a request forge extra log lines (#4341).
func Test_Logger_DefaultFormat_SanitizesControlBytes(t *testing.T) {
	t.Parallel()
	for _, colors := range []bool{false, true} {
		t.Run(fmt.Sprintf("colors=%v", colors), func(t *testing.T) {
			t.Parallel()
			app, buf := loggerTestApp(t, &Config{ForceColors: colors, DisableColors: !colors}, fiber.Config{UnescapePath: true})
			app.Get("/*", func(_ fiber.Ctx) error { return errors.New("boom\r\nFORGED-ERROR-LINE") })

			apptest.Do(t, app, "/admin%0d%0aFORGED-PATH-LINE")

			out := buf.String()
			require.NotContains(t, out, "\r")
			require.Equal(t, 1, strings.Count(out, "\n"), "log entry must stay on one line: %q", out)
			require.Contains(t, out, "FORGED-PATH-LINE")
			require.Contains(t, out, "FORGED-ERROR-LINE")
		})
	}
}

// Test_SanitizeValue covers the exported helper the docs point custom tags,
// context tags and LoggerFunc implementations at. It has to apply exactly what
// the built-in tags apply, or the guidance is wrong.
func Test_SanitizeValue(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name string
		in   string
		want string
	}{
		{name: "clean passes through", in: "plain-value", want: "plain-value"},
		{name: "empty", in: "", want: ""},
		{name: "CRLF is neutralized", in: "a\r\nb", want: "a  b"},
		{name: "tab is preserved", in: "a\tb", want: "a\tb"},
		{name: "NUL and DEL", in: "a\x00b\x7fc", want: "a b c"},
		{name: "escape sequence", in: "a\x1b[31mb", want: "a [31mb"},
		// Documented limitation: only ASCII controls are replaced, so C1
		// controls (including NEL U+0085) survive.
		{name: "C1 NEL passes through", in: "a\u0085b", want: "a\u0085b"},
		{name: "multibyte is untouched", in: "h\u00e9llo", want: "h\u00e9llo"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, SanitizeValue(tc.in))
			// The exported helper must not diverge from the internal one the
			// built-in tags use.
			require.Equal(t, sanitizeLogValue(tc.in), SanitizeValue(tc.in))
		})
	}
}

// Test_Logger_IPs asserts ${ips} logs the chain the framework acted on: every
// X-Forwarded-For field line, whatever case the field name arrived in.
func Test_Logger_IPs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		want    string
		lines   []string
		disable bool
	}{
		// ${ips} logs every X-Forwarded-For field line, not just the first.
		//
		// A recipient may combine repeated field lines into the comma-joined form
		// (RFC 9110 §5.2), and Fiber's proxy-header accessors do exactly that — so
		// reading only the first here logged a shorter chain than the one c.IP() and
		// c.IPs() parsed, and the access log did not explain what was actually
		// enforced.
		{
			name:  "normalized, two lines, three addresses",
			lines: []string{"X-Forwarded-For: 1.1.1.1", "X-Forwarded-For: 2.2.2.2, 3.3.3.3"},
			want:  "1.1.1.1,2.2.2.2,3.3.3.3",
		},
		// The tag logs the chain the framework acted on, whatever case the field
		// name arrived in.
		//
		// Reading the header here rather than asking c.IPs() meant reading it a
		// second way, and PeekAll compares stored names byte for byte — so under
		// DisableHeaderNormalizing a lower-case "x-forwarded-for:" matched nothing
		// and the tag logged an empty chain, while c.IPs() went on parsing it and the
		// trust decisions went on using it.
		{name: "normalized, one line", lines: []string{"X-Forwarded-For: 1.1.1.1, 2.2.2.2"}, want: "1.1.1.1,2.2.2.2"},
		{
			name:    "raw, lower-case name",
			lines:   []string{"x-forwarded-for: 1.1.1.1, 2.2.2.2"},
			disable: true,
			want:    "1.1.1.1,2.2.2.2",
		},
		{
			name:  "normalized, two lines",
			lines: []string{"X-Forwarded-For: 1.1.1.1", "X-Forwarded-For: 2.2.2.2"},
			want:  "1.1.1.1,2.2.2.2",
		},
		{
			name:    "raw, mixed-case names",
			lines:   []string{"x-forwarded-for: 1.1.1.1", "X-Forwarded-For: 2.2.2.2"},
			disable: true,
			want:    "1.1.1.1,2.2.2.2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, buf := loggerTestApp(t, &Config{Format: "${ips}"}, fiber.Config{
				TrustProxy:               true,
				DisableHeaderNormalizing: tc.disable,
			})
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("hi") })

			parts := []string{"GET / HTTP/1.1\r\nHost: example.com\r\n"}
			for _, l := range tc.lines {
				parts = append(parts, l+"\r\n")
			}
			raw := strings.Join(append(parts, "\r\n"), "")

			req := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(req)
			if tc.disable {
				req.Header.DisableNormalizing()
			}
			require.NoError(t, req.Read(bufio.NewReader(strings.NewReader(raw))))

			fctx := &fasthttp.RequestCtx{}
			fctx.Init(req, nil, nil)
			app.Handler()(fctx)

			require.Equal(t, tc.want, buf.String(),
				"every field line must be logged, as the chain the framework parsed and the trust decisions used")
		})
	}
}

// Test_Logger_RegisterContextTag_Sanitizes pins that a value rendered by a
// registered context tag cannot close the log line it is written on.
//
// Every built-in tag passes through the sanitizer; this path did not, so a CR
// or LF in whatever the application pulled out of the context — in practice
// request data — started a second entry the reader has no way to tell from a
// real one.
func Test_Logger_RegisterContextTag_Sanitizes(t *testing.T) {
	t.Parallel()
	// Both registries are mutex-guarded and re-registering replaces rather
	// than fails, so this runs in parallel like every other registry test in
	// the package. The name has to be its own, though: registration is global
	// and outlives the test whether or not it is parallel.
	RegisterContextTag("sanitize-probe", func(_ any) string { return "before\r\nGET /forged HTTP/1.1\nafter" })

	line := loggerTestLog(t, &Config{Format: "${sanitize-probe}\n"})
	require.NotContains(t, line, "\r", "a CR must not reach the log")
	require.Equal(t, 1, strings.Count(line, "\n"), "the entry must occupy one line: %q", line)
	require.Contains(t, line, "before")
	require.Contains(t, line, "after")
}

// Test_TagIPs_PropagatesWriteErrors pins the short-circuits in the ${ips} tag.
// A sink that fails partway must stop and surface the error rather than
// carrying on, and the count returned must reflect only what reached the sink.
func Test_TagIPs_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	// A trusted proxy, so c.IPs() returns the forwarded chain rather than
	// nothing at all — the tag needs more than one entry to reach the
	// separator between them.
	app := fiber.New(fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Loopback: true}})
	tag := createTagMap(&ConfigDefault)[TagIPs]

	loggerTestWriteErrors(t, func(t *testing.T, sink Buffer) (int, error) {
		t.Helper()

		fctx := &fasthttp.RequestCtx{}
		fctx.Request.Header.SetMethod(fiber.MethodGet)
		fctx.Request.SetRequestURI("/")
		fctx.Request.Header.Set(fiber.HeaderXForwardedFor, "1.1.1.1, 2.2.2.2")
		return tag(sink, apptest.CtxFor(t, app, fctx), &Data{}, "")
	}, []loggerTestWriteCase{
		{name: "the whole chain is written", failAfter: loggerTestAllWrites, succeeds: true, wantN: len("1.1.1.1,2.2.2.2"), wantOut: "1.1.1.1,2.2.2.2"},
		{name: "the first entry fails", failAfter: 0},
		// One successful write for the first address, then the "," fails.
		{name: "the separator fails", failAfter: 1, wantN: len("1.1.1.1"), wantOut: "1.1.1.1", note: "only the first address reached the sink"},
		// The first address and the separator succeed; the second fails.
		{name: "the second entry fails", failAfter: 2, wantN: len("1.1.1.1,"), wantOut: "1.1.1.1,"},
	})
}

func Test_Logger_ResBody_DoesNotDrainStream(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	app := fiber.New()
	app.Use(New(Config{Format: "[${resBody}]", Stream: &logged}))
	app.Get("/events", func(c fiber.Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) {
			w.WriteString("data: one\n\n") //nolint:errcheck // nothing to do with a stream-writer error here
			w.Flush()                      //nolint:errcheck // same
		})
	})

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/events")
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	app.Handler()(fctx)

	require.True(t, fctx.Response.IsBodyStream(), "logging must leave a streamed response streamed")
	require.Equal(t, "[]", logged.String(), "and it logs nothing rather than the buffered stream")

	logged.Reset()
	buffered := fiber.New()
	buffered.Use(New(Config{Format: "[${resBody}]", Stream: &logged}))
	buffered.Get("/", func(c fiber.Ctx) error { return c.SendString("hello") })

	apptest.Expect(t, buffered, "/", fiber.StatusOK)
	require.Equal(t, "[hello]", logged.String())
}

func Test_Logger_Body_LeavesResponseAlone(t *testing.T) {
	t.Parallel()
	// Ctx.Body answers these codings with 415 and 501 of its own.
	for _, coding := range []string{"x", "compress"} {
		t.Run(coding, func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &Config{Format: "${status} [${body}] ${status}"})
			app.Get("/events", func(c fiber.Ctx) error {
				return c.SendStreamWriter(func(w *bufio.Writer) {
					w.WriteString("data: one\n\n") //nolint:errcheck // nothing to do with a stream-writer error here
					w.Flush()                      //nolint:errcheck // same
				})
			})
			app.Get("/hello", func(c fiber.Ctx) error { return c.SendString("hello") })
			app.Get("/empty", func(c fiber.Ctx) error {
				c.Status(fiber.StatusAccepted)
				return nil
			})

			serve := func(target string) *fasthttp.RequestCtx {
				logged.Reset()
				fctx := &fasthttp.RequestCtx{}
				fctx.Request.SetRequestURI(target)
				fctx.Request.Header.SetMethod(fiber.MethodGet)
				fctx.Request.Header.Set(fiber.HeaderContentEncoding, coding)
				app.Handler()(fctx)
				return fctx
			}

			fctx := serve("/events")
			require.True(t, fctx.Response.IsBodyStream(), "logging must leave a streamed response streamed")
			require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())

			fctx = serve("/hello")
			require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
			require.Equal(t, "hello", string(fctx.Response.Body()))
			require.Regexp(t, `^200 \[.+\] 200$`, logged.String())

			fctx = serve("/empty")
			require.Equal(t, fiber.StatusAccepted, fctx.Response.StatusCode())
			require.Empty(t, fctx.Response.Body())
			require.Regexp(t, `^202 \[.+\] 202$`, logged.String())
		})
	}
}

// Tags reading the request log nothing while the timed-out handler may still read or change it.
func Test_Logger_TimedOutRequestLeavesRequestToHandler(t *testing.T) {
	t.Parallel()
	const format = "${method} ${url}|${ip}|${host}|${scheme}|${cookie:theme}|${query:a}|${queryParams}|${reqHeader:x-req}|" +
		"${referer}|${ua}|${ips}|${form:f}|${locals:user}|${reqHeaders}|${body}|${route}|${bytesReceived}"
	for name, tc := range map[string]struct {
		cfg  fiber.Config
		want string
	}{
		"direct": {want: "POST /?a=1|0.0.0.0|example.com|http|||||||||||||"},
		"trusted proxy": {
			cfg: fiber.Config{
				TrustProxy:       true,
				ProxyHeader:      fiber.HeaderXForwardedFor,
				TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
			},
			want: "POST /?a=1||||||||||||||||",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &Config{Format: format}, tc.cfg)
			plain, colored := loggerTestBuf(), loggerTestBuf()
			app.Use(New(Config{Format: DefaultFormat, Stream: plain}))
			app.Use(New(Config{Format: DefaultFormat, Stream: colored, ForceColors: true}))
			read := make(chan struct{})
			app.Post("/", timeout.New(func(c fiber.Ctx) error {
				defer close(read)
				<-c.Context().Done()
				c.Locals("user", "late")
				c.Request().Header.SetContentLength(9)
				if err := c.Next(); err != nil {
					return err
				}
				return c.SendString(c.Cookies("theme") + c.Query("a") + c.FormValue("f") + string(c.Body()) +
					c.IP() + strings.Join(c.IPs(), ",") + c.Hostname() + c.Scheme() + c.Get("x-other"))
			}, timeout.Config{Timeout: 20 * time.Millisecond}))
			app.Post("/", func(fiber.Ctx) error { return nil })

			req := httptest.NewRequest(fiber.MethodPost, "/?a=1", strings.NewReader("f=2"))
			req.Host = "example.com:8080"
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
			req.Header.Set(fiber.HeaderCookie, "theme=dark")
			req.Header.Set(fiber.HeaderReferer, "http://example.com/")
			req.Header.Set(fiber.HeaderXForwardedFor, "10.0.0.1")
			req.Header.Set(fiber.HeaderXForwardedHost, "proxied.example")
			req.Header.Set("X-Req", "r1")
			apptest.Expect(t, app, req, fiber.StatusServiceUnavailable)
			<-read
			require.Equal(t, tc.want, logged.String())
			require.NotContains(t, plain.String(), "10.0.0.1")
			require.NotContains(t, colored.String(), "10.0.0.1")
		})
	}
}

type loggerTestResponseCtx struct {
	response *fasthttp.Response
	fiber.DefaultCtx
}

func (c *loggerTestResponseCtx) Response() *fasthttp.Response { return c.response }

// The tags read the response a custom context returns.
func Test_Logger_CustomCtxResponse(t *testing.T) {
	t.Parallel()
	logged, response := loggerTestBuf(), new(fasthttp.Response)
	response.SetStatusCode(fiber.StatusAccepted)
	response.Header.Set("X-A", "own")
	app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
		return &loggerTestResponseCtx{DefaultCtx: *fiber.NewDefaultCtx(app), response: response}
	})
	app.Use(New(Config{Format: "${status} ${respHeader:X-A}", DisableColors: true, Stream: logged}))
	app.Get("/", func(fiber.Ctx) error { return nil })
	apptest.Do(t, app, "/")
	require.Equal(t, "202 own", logged.String())
}

// A LoggerFunc may hand the tags a Data of its own.
func Test_Logger_LoggerFuncWithItsOwnData(t *testing.T) {
	t.Parallel()
	logged := loggerTestBuf()
	app := fiber.New()
	app.Use(New(Config{
		Format:        "${status} ${bytesSent} ${respHeader:X-A}",
		DisableColors: true,
		LoggerFunc: func(c fiber.Ctx, data *Data, _ *Config) error {
			for i, tag := range data.LogFuncChain {
				if tag == nil {
					_, err := logged.Write(data.TemplateChain[i])
					require.NoError(t, err)
					continue
				}
				_, err := tag(logged, c, &Data{}, string(data.TemplateChain[i]))
				require.NoError(t, err)
			}
			return nil
		},
	}))
	app.Get("/", func(c fiber.Ctx) error {
		c.Set("X-A", "1")
		return c.SendStatus(fiber.StatusCreated)
	})
	apptest.Expect(t, app, "/", fiber.StatusCreated)
	require.Equal(t, "201 0 1", logged.String())
}

func Test_Logger_TimedOutResponse(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler { return New(Config{Stream: io.Discard}) }})
}

func Test_Logger_TimedOutRequestLogsTimeoutResponse(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		want string
		cfg  Config
	}{
		"tags":            {cfg: Config{Format: "${status} ${bytesSent} [${respHeader:X-Late}] [${resBody}]"}, want: "503 0 [] [Service Unavailable]"},
		"default":         {cfg: Config{Format: DefaultFormat}, want: "| 503 |"},
		"default colored": {cfg: Config{Format: DefaultFormat, ForceColors: true}, want: " 503 "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &tc.cfg)
			written := make(chan struct{})
			app.Get("/", timeout.New(func(c fiber.Ctx) error {
				defer close(written)
				<-c.Context().Done()
				c.Set("X-Late", "1")
				return c.SendString("late")
			}, timeout.Config{Timeout: 20 * time.Millisecond}))

			apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
			<-written
			require.Contains(t, logged.String(), tc.want)
		})
	}
}

func Test_Logger_TimedOutRequestIsNotStored(t *testing.T) {
	t.Parallel()
	key := apptest.WithHeader("X-Idempotency-Key", "00000000-0000-4000-8000-000000000001")
	for name, tc := range map[string]struct {
		mw     fiber.Handler
		method string
	}{
		"cache":       {mw: cache.New(), method: fiber.MethodGet},
		"idempotency": {mw: idempotency.New(), method: fiber.MethodPost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(tc.mw)
			app.Use(New(Config{Stream: io.Discard}))
			var slow atomic.Bool
			slow.Store(true)
			app.All("/", timeout.New(func(c fiber.Ctx) error {
				if slow.Load() {
					<-c.Context().Done()
					return c.Context().Err()
				}
				return c.SendString("report")
			}, timeout.Config{Timeout: 200 * time.Millisecond}))

			apptest.Expect(t, app, apptest.Req(tc.method, "/", key), fiber.StatusServiceUnavailable)
			slow.Store(false)
			apptest.ExpectBody(t, app, apptest.Req(tc.method, "/", key), fiber.StatusOK, "report")
		})
	}
}

// Under -race this also catches compress reading the headers the timed-out handler still sets.
func Test_Logger_TimedOutRequestReturnsTimeoutError(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	chainErr := make(chan error, 1)
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		chainErr <- err
		return err
	})
	app.Use(compress.New())
	app.Use(New(Config{Stream: io.Discard}))
	written := make(chan struct{})
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		defer close(written)
		<-c.Context().Done()
		c.Set("X-Late", "1")
		return c.SendString(strings.Repeat("late ", 100))
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip"))
	apptest.Expect(t, app, req, fiber.StatusServiceUnavailable)
	<-written
	require.ErrorIs(t, <-chainErr, fiber.ErrServiceUnavailable)
}

// Test_LatencyColumns_MatchFmt pins the two latency renderers against the
// fmt-based forms they replaced, over random durations spread across every
// magnitude Duration.String distinguishes. appendDurationTag, behind
// ${latency}, must match "%13v": fmt pads by runes, so a sub-millisecond
// value's two-byte 'µ' takes one column. appendDurationPadded, behind the
// default format, must match the byte-counted fixedWidth(d.String(), 13,
// true) it replaced, so that column is unchanged byte for byte.
func Test_LatencyColumns_MatchFmt(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(0x1a7e, 0xc0de))
	durations := []time.Duration{
		0, 1, -1, 999, 1000, 1001, 999999, 1000000, 1000001,
		time.Second - 1, time.Second, time.Second + 1, time.Minute, time.Hour, 61 * time.Minute,
		145 * time.Microsecond, -145 * time.Microsecond, 1500 * time.Microsecond, 999 * time.Millisecond,
		math.MaxInt64, math.MinInt64, math.MinInt64 + 1,
	}
	for range 20000 {
		// A random bit width first, so nanoseconds and hours are equally likely.
		bits := 1 + r.IntN(63)
		d := time.Duration(r.Uint64() & (1<<uint(bits) - 1))
		if r.IntN(8) == 0 {
			d = -d
		}
		durations = append(durations, d)
	}

	tagBuf := loggerTestBuf()
	padBuf := loggerTestBuf()

	for _, d := range durations {
		tagBuf.Reset()
		n, err := appendDurationTag(tagBuf, d, 13)
		require.NoError(t, err)
		want := fmt.Sprintf("%13v", d)
		require.Equal(t, want, tagBuf.String(), "appendDurationTag(%d)", int64(d))
		require.Equal(t, len(want), n, "appendDurationTag(%d) byte count", int64(d))

		padBuf.Reset()
		appendDurationPadded(padBuf, d, 13)
		s := d.String()
		want = strings.Repeat(" ", max(0, 13-len(s))) + s
		require.Equal(t, want, padBuf.String(), "appendDurationPadded(%d)", int64(d))

		// The colored default format's column counts runes like "%13v" does.
		padBuf.Reset()
		appendDurationColumns(padBuf, d, 13)
		require.Equal(t, fmt.Sprintf("%13v", d), padBuf.String(), "appendDurationColumns(%d)", int64(d))
	}
}

// Test_Logger_DefaultFormat_WithColor_MatchesFmt pins the colored default
// line, byte for byte, to the Fprintf call it was written with until that call
// was replaced by in-place writes. The old format string is kept here as the
// oracle, so every detail of fmt's output — rune-counted padding for the
// latency and path columns, the colors wrapping " NNN " and " GET     " with
// their spaces inside, the error padding parsed from the format — stays what
// it was. The cases cover the two places bytes and columns differ: a
// sub-millisecond latency ("µs") and a non-ASCII path.
func Test_Logger_DefaultFormat_WithColor_MatchesFmt(t *testing.T) {
	t.Parallel()
	fixedStart := time.Unix(0, 0)
	testCases := []struct {
		err     error
		name    string
		target  string
		latency time.Duration
		status  int
	}{
		{name: "ascii path, ms latency", target: "/api/v1/users", latency: 1500 * time.Microsecond, status: fiber.StatusOK},
		{name: "micro latency is one column wide", target: "/x", latency: 145 * time.Microsecond, status: fiber.StatusNotFound},
		{name: "non-ascii path pads by runes", target: "/caf%C3%A9/%C3%A9t%C3%A9", latency: 3 * time.Millisecond, status: fiber.StatusOK},
		{name: "chain error", target: "/boom", latency: 2 * time.Second, err: errors.New("kaboom")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var want string
			app, buf := loggerTestApp(t, &Config{
				ForceColors: true,
				LoggerFunc: func(c fiber.Ctx, data *Data, cfg *Config) error {
					data.Start = fixedStart
					data.Stop = fixedStart.Add(tc.latency)

					colors := c.App().Config().ColorScheme
					formatErr := ""
					if data.ChainErr != nil {
						formatErr = colors.Red + " | " + sanitizeLogValue(data.ChainErr.Error()) + colors.Reset
					}
					want = fmt.Sprintf(
						"%s |%s %3d %s| %13v | %15s |%s %-7s %s| %-"+data.ErrPaddingStr+"s %s\n",
						data.Timestamp,
						statusColor(c.Res().StatusCode(), &colors), c.Res().StatusCode(), colors.Reset,
						data.Stop.Sub(data.Start),
						sanitizeLogValue(c.IP()),
						methodColor(c.Method(), &colors), c.Method(), colors.Reset,
						sanitizeLogValue(c.Path()),
						formatErr,
					)
					return defaultLoggerInstance(c, data, cfg)
				},
			}, fiber.Config{UnescapePath: true})
			app.Get("/*", func(c fiber.Ctx) error {
				if tc.err != nil {
					return tc.err
				}
				return c.SendStatus(tc.status)
			})

			apptest.Do(t, app, tc.target)
			require.NotEmpty(t, want, "the logger must have run")
			require.Equal(t, want, buf.String())
		})
	}
}

func Test_Logger_StreamedBody_KeepsHandlerResponse(t *testing.T) {
	t.Parallel()
	const limit = 1024
	streaming := fiber.Config{StreamRequestBody: true, BodyLimit: limit}
	reject := func(c fiber.Ctx) error { return c.Status(fiber.StatusUnauthorized).SendString("no") }
	overLimit := "x=" + strings.Repeat("a", 4*limit)
	for _, tc := range []struct {
		name, format, target, body, logged string
	}{
		{"body", "${body}", "/", "x=b", "x=b"},
		{"form", "${form:x}", "/", "x=b", "b"},
		{"body over the limit", "${body}", "/", overLimit, fasthttp.ErrBodyTooLarge.Error()},
		{"form over the limit, in the query", "${form:x}", "/?x=q", overLimit, "q"},
		{"form over the limit", "${form:x}", "/", overLimit, ""},
	} {
		for _, ct := range []string{fiber.MIMEApplicationForm, "Application/X-WWW-Form-Urlencoded"} {
			for _, chunked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, chunked=%v", tc.name, ct, chunked), func(t *testing.T) {
					t.Parallel()
					app, buf := loggerTestApp(t, &Config{Format: tc.format}, streaming)
					app.Post("/", reject)

					req := httptest.NewRequest(fiber.MethodPost, tc.target, strings.NewReader(tc.body))
					req.Header.Set(fiber.HeaderContentType, ct)
					if chunked {
						req.TransferEncoding = []string{"chunked"}
					}
					apptest.ExpectBody(t, app, req, fiber.StatusUnauthorized, "no")
					require.Equal(t, tc.logged, buf.String())
				})
			}
		}
	}
}

// A handler can answer from the upload, whose stream is then left to the response.
func Test_Logger_StreamedBody_LeftToTheResponse(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"${body}", "${form:x}"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			app, _ := loggerTestApp(t, &Config{Format: format}, fiber.Config{StreamRequestBody: true})
			app.Post("/", func(c fiber.Ctx) error { return c.SendStream(c.Req().BodyStream()) })
			req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("x=b"))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
			req.TransferEncoding = []string{"chunked"}
			apptest.ExpectBody(t, app, req, fiber.StatusOK, "x=b")
		})
	}
}

func Test_Logger_Form_LeavesNonFormStreamUnread(t *testing.T) {
	t.Parallel()
	buf := loggerTestBuf()
	var unread atomic.Bool
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 1024})
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		unread.Store(c.Request().IsBodyStream())
		return err
	})
	app.Use(New(Config{Format: "${form:x}", Stream: buf}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusUnauthorized) })

	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(`{"x":"b"}`))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.TransferEncoding = []string{"chunked"}
	apptest.Expect(t, app, req, fiber.StatusUnauthorized)
	require.True(t, unread.Load())
	require.Empty(t, buf.String())
}

// Test_Logger_AfterEnd pins that the line has the response that c.End has sent, and not what the handler left after that. Behind
// FiberApp it is the one that the client gets as well.
func Test_Logger_AfterEnd(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]fiber.Handler{
		"an error":         func(fiber.Ctx) error { return errors.New("late") },
		"another response": func(c fiber.Ctx) error { return c.Status(fiber.StatusTeapot).SendString("late") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			app := fiber.New()
			app.Use(New(Config{Format: "${status} ${resBody}", Stream: &buf}))
			app.Get("/", func(c fiber.Ctx) error {
				return errors.Join(c.Status(fiber.StatusAccepted).SendString("sent"), c.End(), after(c))
			})
			apptest.ExpectBody(t, app, "/", fiber.StatusAccepted, "sent")
			require.Equal(t, "202 sent", buf.String())

			buf.Reset()
			rec := httptest.NewRecorder()
			adaptor.FiberApp(app)(rec, httptest.NewRequest(fiber.MethodGet, "/", http.NoBody))
			require.Equal(t, fmt.Sprintf("%d %s", rec.Code, rec.Body), buf.String())
		})
	}
}

// The request line of a timed-out request is logged as it reached the logger: the handler may still rewrite it.
func Test_Logger_TimedOutRequestLogsRequestLineAsReceived(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		want string
		cfg  Config
	}{
		"tags":            {cfg: Config{Format: "${method} ${path} ${url} ${protocol} ${host}"}, want: "GET /old /old?a=b HTTP/1.1 example.com"},
		"default":         {cfg: Config{Format: DefaultFormat}, want: "| GET     | /old "},
		"default colored": {cfg: Config{Format: DefaultFormat, ForceColors: true}, want: "| /old "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &tc.cfg)
			written, release := make(chan struct{}), make(chan struct{})
			rewrite := func(c fiber.Ctx, method, target, host string) {
				c.Method(method)
				c.Path(target)
				c.Request().SetRequestURI(target + "?late=1")
				c.Request().SetHost(host)
				c.Request().Header.SetProtocol("HTTP/1.0")
			}
			app.Get("/old", timeout.New(func(c fiber.Ctx) error {
				defer close(written)
				rewrite(c, fiber.MethodPut, "/other", "other.example")
				<-c.Context().Done()
				rewrite(c, fiber.MethodPatch, "/another", "another.example")
				<-release // returned at the deadline, it could win the race with it
				return nil
			}, timeout.Config{Timeout: 20 * time.Millisecond}))

			apptest.Expect(t, app, "/old?a=b", fiber.StatusServiceUnavailable)
			close(release)
			<-written
			require.Contains(t, logged.String(), tc.want)
			require.NotContains(t, logged.String(), "other")
		})
	}
}

// Context tags read the Locals, which the timed-out handler may still change.
func Test_Logger_TimedOutRequestSkipsContextTags(t *testing.T) {
	t.Parallel()
	const tagName = "timed-out-ctx-tag"
	RegisterContextTag(tagName, func(ctx any) string {
		v, ok := fiber.ValueFromContext[string](ctx, tagName)
		if !ok {
			return ""
		}
		return v
	})
	app, logged := loggerTestApp(t, &Config{Format: "${status} [${" + tagName + "}]\n"})
	app.Use(func(c fiber.Ctx) error {
		fiber.StoreInContext(c, tagName, "value")
		return c.Next()
	})
	written, release := make(chan struct{}), make(chan struct{})
	app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
		defer close(written)
		<-c.Context().Done()
		c.Locals("late", "1")
		<-release // returned at the deadline, it could win the race with it
		return nil
	}, timeout.Config{Timeout: 20 * time.Millisecond}))
	app.Get("/fast", func(c fiber.Ctx) error { return c.SendString("ok") })

	apptest.Expect(t, app, "/fast", fiber.StatusOK)
	apptest.Expect(t, app, "/slow", fiber.StatusServiceUnavailable)
	close(release)
	<-written
	require.Equal(t, "200 [value]\n503 []\n", logged.String())
}

// A tag between quotes in the format, as in JSONFormat or CombinedFormat, cannot end its field.
func Test_Logger_EscapesQuotesAndBackslashes(t *testing.T) {
	t.Parallel()
	app, logged := loggerTestApp(t, &Config{Format: `{"ua":"${ua}","referer":"${referer}"}` + "\n"})
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	const ua, referer = `x","ip":"1.2.3.4\`, `a\"b`

	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderUserAgent, ua),
		apptest.WithHeader(fiber.HeaderReferer, referer)), fiber.StatusOK)
	var entry map[string]string
	require.NoError(t, json.Unmarshal(logged.Bytes(), &entry))
	require.Equal(t, map[string]string{"ua": ua, "referer": referer}, entry)
}

// JSONFormat and ECSFormat write JSON as RFC 8259 defines it, whatever the request holds.
func Test_Logger_JSONFormatsWriteValidJSON(t *testing.T) {
	t.Parallel()
	proxied := fiber.Config{
		ProxyHeader: fiber.HeaderXForwardedFor, TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
	}
	tests := []struct {
		name string
		want string
		uri  string
		ip   string
		cfg  Config
	}{
		{name: "section 7 tab", ip: "a\tb", want: `"a\tb"`},
		{name: "section 8.1 invalid UTF-8", uri: "/caf\xe9", want: "/caf\uFFFD"},
		{name: "valid UTF-8", uri: "/café", want: "/café"},
		{name: "section 10 colors", cfg: Config{ForceColors: true}, want: `:200,`},
	}
	for name, format := range map[string]string{"JSON": JSONFormat, "ECS": ECSFormat} {
		for _, tc := range tests {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				cfg := tc.cfg
				cfg.Format = format
				app, logged := loggerTestApp(t, &cfg, proxied)
				app.Get("/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(fiber.HeaderXForwardedFor, tc.ip))
				if tc.uri != "" {
					req.URL.Opaque = tc.uri // written to the request line as is
				}
				apptest.Expect(t, app, req, fiber.StatusOK)
				line := logged.String()
				require.True(t, utf8.ValidString(line), "%q", line)
				require.True(t, json.Valid([]byte(line)), "%q", line)
				require.Contains(t, line, tc.want)
			})
		}
	}
}

// A logger registered in several apps answers an error with the ErrorHandler of the app serving the request.
func Test_Logger_SharedByApps_ErrorHandler(t *testing.T) {
	t.Parallel()
	shared := New(Config{Stream: io.Discard})
	newApp := func(body string) *fiber.App {
		app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
			return c.Status(fiber.StatusInternalServerError).SendString(body)
		}})
		app.Use(shared)
		app.Get("/", func(fiber.Ctx) error { return errors.New("failed") })
		return app
	}
	first, second := newApp("first"), newApp("second")

	apptest.ExpectBody(t, first, "/", fiber.StatusInternalServerError, "first")
	apptest.ExpectBody(t, second, "/", fiber.StatusInternalServerError, "second")
}

// The logger runs the ErrorHandler itself, so one that restarts the routing gets back to it. That has to end, but not
// before a handler has tried a second page. Each logger writes one line for the request.
func Test_Logger_ErrorHandlerRestartsRouting(t *testing.T) {
	t.Parallel()
	restartTo := func(path string) fiber.ErrorHandler {
		return func(c fiber.Ctx, _ error) error { c.Path(path); return c.RestartRouting() }
	}
	secondPage := func(c fiber.Ctx, err error) error {
		switch c.Path() {
		case "/first":
			return restartTo("/second")(c, err)
		case "/second":
			return c.Status(fiber.StatusServiceUnavailable).SendString("fallback")
		default:
			return restartTo("/first")(c, err)
		}
	}
	for _, tc := range []struct {
		handler fiber.ErrorHandler
		name    string
		method  string
		target  string
		body    string
		status  int
	}{
		{name: "to a page", handler: restartTo("/error"), method: fiber.MethodGet, target: "/fail", status: fiber.StatusOK, body: "sorry"},
		{name: "to a second page", handler: secondPage, method: fiber.MethodPost, target: "/fail", status: fiber.StatusServiceUnavailable, body: "fallback"},
		{name: "without end", handler: restartTo("/error"), method: fiber.MethodPost, target: "/fail", status: fiber.StatusInternalServerError, body: "Internal Server Error"},
		{name: "without end after Abandon", handler: restartTo("/error"), method: fiber.MethodPost, target: "/abandon", status: fiber.StatusInternalServerError, body: "Internal Server Error"},
		{name: "without end in a mounted app", handler: restartTo("/sub/error"), method: fiber.MethodPost, target: "/sub/fail", status: fiber.StatusInternalServerError, body: "Internal Server Error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fail := func(fiber.Ctx) error { return errors.New("failed") }
			var logged, second bytes.Buffer
			app, sub := fiber.New(fiber.Config{ErrorHandler: tc.handler}), fiber.New(fiber.Config{ErrorHandler: tc.handler})
			app.Use(New(Config{Stream: &logged, Format: "${status}\n"}), New(Config{Stream: &second, Format: "${status}\n"}))
			app.All("/fail", fail)
			app.All("/abandon", func(c fiber.Ctx) error { c.Abandon(); return fail(c) })
			app.Get("/error", func(c fiber.Ctx) error { return c.SendString("sorry") })
			sub.All("/fail", fail)
			app.Use("/sub", sub)

			apptest.ExpectBody(t, app, apptest.Req(tc.method, tc.target), tc.status, tc.body)
			require.Equal(t, strconv.Itoa(tc.status)+"\n", logged.String())
			require.Equal(t, logged.String(), second.String())
		})
	}
}

// A handler that restarts the routing gets the error of the restarted handlers, as it does without the logger, so that
// a middleware in between, such as cache, does not take the error page for the handler's response.
func Test_Logger_HandlerRestartsRouting(t *testing.T) {
	t.Parallel()
	app, logged := loggerTestApp(t, &Config{Format: "${status} ${path} ${error}\n"})
	var seen []error
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen = append(seen, err)
		return err
	})
	app.Get("/moved", func(c fiber.Ctx) error { c.Path("/new"); return c.RestartRouting() })
	app.Get("/new", func(c fiber.Ctx) error { return c.SendString("new") })
	app.Get("/gone", func(c fiber.Ctx) error { c.Path("/fail"); return c.RestartRouting() })
	app.Get("/fail", func(fiber.Ctx) error { return fiber.ErrGone })

	apptest.ExpectBody(t, app, "/moved", fiber.StatusOK, "new")
	apptest.ExpectBody(t, app, "/gone", fiber.StatusGone, "Gone")
	require.Equal(t, "200 /new -\n410 /fail Gone\n", logged.String())
	require.Equal(t, []error{nil, nil, fiber.ErrGone, fiber.ErrGone}, seen)
}

// Once the line is written, a restart by a middleware in front of the logger gets another one, also after a handler that
// kept the context, as that of sse does. A restart by a handler that has timed out gets none.
func Test_Logger_RestartAfterTheLine(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if err := c.Next(); err != nil || c.Path() == "/new" {
			return err
		}
		c.Path("/new")
		return c.RestartRouting()
	}, New(Config{Stream: &logged, Format: "${path}\n"}))
	app.Get("/old", func(fiber.Ctx) error { return nil })
	app.Get("/new", func(fiber.Ctx) error { return nil })
	app.Get("/kept", func(c fiber.Ctx) error { c.Abandon(); return nil })
	answered, done := make(chan struct{}), make(chan struct{})
	app.Get("/late", timeout.New(func(c fiber.Ctx) error {
		defer close(done)
		<-answered
		c.Path("/new")
		return c.RestartRouting()
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	apptest.Expect(t, app, "/old", fiber.StatusOK)
	apptest.Expect(t, app, "/kept", fiber.StatusOK)
	apptest.Expect(t, app, "/late", fiber.StatusServiceUnavailable)
	close(answered)
	apptest.Recv(t, done, 5*time.Second, "the handler that timed out did not finish")
	require.Equal(t, "/old\n/new\n/kept\n/new\n/late\n", logged.String())
}

// Fiber answers a request the server refused with the ErrorHandler, after the middleware has run without the route.
func Test_Logger_RefusedRequest(t *testing.T) {
	t.Parallel()
	restart := func(c fiber.Ctx, err error) error {
		return errors.Join(c.RestartRouting(), fiber.DefaultErrorHandler(c, err))
	}
	for _, tc := range []struct {
		handler      fiber.Handler // the last one registered with Use
		errorHandler fiber.ErrorHandler
		name         string
		err          string
	}{
		{name: "passes", handler: func(c fiber.Ctx) error { return c.Next() }, err: "-"},
		{name: "fails", handler: func(fiber.Ctx) error { return fiber.ErrUnauthorized }, err: "Unauthorized"},
		{name: "answers", handler: func(c fiber.Ctx) error { return c.Status(fiber.StatusNotFound).SendString("no page") }, err: "-"},
		{name: "runs again", handler: func(c fiber.Ctx) error { return c.Next() }, errorHandler: restart, err: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				logged  bytes.Buffer
				handled []error
			)
			app := fiber.New(fiber.Config{BodyLimit: 4, ErrorHandler: func(c fiber.Ctx, err error) error {
				handled = append(handled, err)
				if tc.errorHandler != nil {
					return tc.errorHandler(c, err)
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(New(Config{Stream: &logged, Format: "${status} ${error} [${resBody}] ${bytesSent}\n"}), tc.handler)
			app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

			_, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("too large")))
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
			require.Equal(t, "413 "+tc.err+" [] 0\n", logged.String())
			require.Equal(t, []error{fiber.ErrRequestEntityTooLarge}, handled)
		})
	}
}

// The client gets what a middleware has sent with c.End, also for a request that the server refused.
func Test_Logger_RefusedRequest_End(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	app := fiber.New(fiber.Config{BodyLimit: 4})
	app.Use(New(Config{Stream: &logged, Format: "${status} ${error} [${resBody}] ${bytesSent}\n"}), func(c fiber.Ctx) error {
		return errors.Join(c.Status(fiber.StatusNotFound).SendString("no page"), c.End())
	})
	apptest.ExpectBody(t, app, httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("too large")), fiber.StatusNotFound, "no page")
	require.Equal(t, "404 - [no page] 7\n", logged.String())
}

// The logger reuses its data, which must not keep the refusal of an earlier request.
func Test_Logger_AfterRefusedRequest(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	app := fiber.New(fiber.Config{BodyLimit: 4})
	app.Use(New(Config{Stream: &logged, Format: "${status}\n"}))
	app.Post("/", func(fiber.Ctx) error { return nil })

	for range 10 {
		_, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("too large")))
		require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
		apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/"), fiber.StatusOK)
	}
	require.Equal(t, strings.Repeat("413\n200\n", 10), logged.String())
}

// The handler of an error page that timed out may still write the response. The error is that of the timeout, whatever the
// ErrorHandler returns.
func Test_Logger_ErrorPageTimesOut(t *testing.T) {
	t.Parallel()
	for name, returns := range map[string]func(pageErr error) error{
		"the error of the page": func(pageErr error) error { return pageErr },
		"no error":              func(error) error { return nil },
		"another error":         func(error) error { return fiber.ErrNotFound },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logged bytes.Buffer
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
				c.Path("/error")
				return returns(c.RestartRouting())
			}})
			cfg := Config{Stream: &logged, Format: "${status} ${error}\n"}
			app.Use(New(cfg), New(cfg)) // the first one logs the error the second one returns
			written := make(chan struct{})
			app.Get("/error", timeout.New(func(c fiber.Ctx) error {
				defer close(written)
				<-c.Context().Done()
				return c.SendString("late")
			}, timeout.Config{Timeout: 20 * time.Millisecond}))

			apptest.Expect(t, app, "/missing", fiber.StatusServiceUnavailable)
			apptest.Recv(t, written, 5*time.Second, "the handler of the error page did not finish")
			require.Equal(t, strings.Repeat("503 Service Unavailable\n", 2), logged.String())
		})
	}
}

// retainingLogger keeps the messages it is handed, as a logger that writes them out later does.
type retainingLogger struct {
	fiberlog.AllLogger[*log.Logger]
	messages []any
}

func (l *retainingLogger) Trace(v ...any) { l.messages = append(l.messages, v...) }
func (l *retainingLogger) Debug(v ...any) { l.messages = append(l.messages, v...) }
func (l *retainingLogger) Info(v ...any)  { l.messages = append(l.messages, v...) }
func (l *retainingLogger) Warn(v ...any)  { l.messages = append(l.messages, v...) }
func (l *retainingLogger) Error(v ...any) { l.messages = append(l.messages, v...) }

// The middleware renders each line in a pooled buffer the next request writes over.
func Test_Logger_LoggerToWriter_MessageOutlivesBuffer(t *testing.T) {
	t.Parallel()
	for _, level := range []fiberlog.Level{fiberlog.LevelTrace, fiberlog.LevelDebug, fiberlog.LevelInfo, fiberlog.LevelWarn, fiberlog.LevelError} {
		t.Run(strconv.Itoa(int(level)), func(t *testing.T) {
			t.Parallel()
			kept := &retainingLogger{}
			w := LoggerToWriter[*log.Logger](kept, level)
			line := []byte("GET /first 200\n")
			n, err := w.Write(line)
			require.NoError(t, err)
			require.Equal(t, len(line), n)

			copy(line, "GET /other 404\n")
			require.Equal(t, []any{"GET /first 200\n"}, kept.messages)
		})
	}
}

func Test_Logger_UnsentResponseLogs444(t *testing.T) {
	t.Parallel()
	colors := fiber.DefaultColors
	column := func(color, text string) string { return "|" + color + text + colors.Reset + "|" }
	for endName, end := range map[string]fiber.Handler{
		"drop":          func(c fiber.Ctx) error { return c.Drop() },
		"adaptor abort": adaptor.HTTPHandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
	} {
		for name, tc := range map[string]struct {
			want string
			cfg  Config
		}{
			"tag":             {cfg: Config{Format: "${status}"}, want: "444"},
			"default":         {cfg: Config{Format: DefaultFormat}, want: "| 444 |"},
			"default colored": {cfg: Config{Format: DefaultFormat, ForceColors: true}, want: column(colors.Yellow, " 444 ")},
		} {
			t.Run(endName+"/"+name, func(t *testing.T) {
				t.Parallel()
				app, logged := loggerTestApp(t, &tc.cfg)
				app.Get("/", end)
				_, err := app.Test(apptest.Req(fiber.MethodGet, "/"))
				require.ErrorIs(t, err, fiber.ErrTestGotEmptyResponse)
				require.Contains(t, logged.String(), tc.want)
			})
		}
	}
}

// Test_Logger_NetHTTPSendsNothingLogs444 pins that a hijack is logged as a request without a response if net/http's server has the
// connection, which nobody can take over then, and over HTTP/2 and HTTP/1.0 a response with an interim status, for which it ends the
// exchange.
func Test_Logger_NetHTTPSendsNothingLogs444(t *testing.T) {
	t.Parallel()
	interim := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusSwitchingProtocols) }
	for name, tc := range map[string]struct {
		handler fiber.Handler
		proto   string
	}{
		"hijack": {proto: "HTTP/1.1", handler: func(c fiber.Ctx) error {
			c.Hijack(func(net.Conn) {})
			return c.SendStatus(fiber.StatusCreated)
		}},
		"interim status":           {proto: "HTTP/2.0", handler: interim},
		"interim status, HTTP/1.0": {proto: "HTTP/1.0", handler: interim},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &Config{Format: "${status}"})
			app.Get("/", tc.handler)
			r := apptest.Req(fiber.MethodGet, "/")
			r.Proto = tc.proto
			r.ProtoMajor, r.ProtoMinor, _ = http.ParseHTTPVersion(tc.proto)
			require.PanicsWithValue(t, http.ErrAbortHandler, func() { adaptor.FiberApp(app)(httptest.NewRecorder(), r) })
			require.Equal(t, "444", logged.String())
		})
	}
}

func Test_Logger_HijackAfterResponseKeepsStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []int{fiber.StatusSwitchingProtocols, fiber.StatusCreated} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &Config{Format: DefaultFormat})
			app.Get("/", func(c fiber.Ctx) error {
				c.Hijack(func(net.Conn) {})
				return c.SendStatus(status)
			})
			apptest.Expect(t, app, "/", status)
			require.Contains(t, logged.String(), fmt.Sprintf("| %d |", status))
		})
	}
}

func Test_Logger_HijackWithoutResponseKeepsStatus(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		next fiber.Handler
		want string
	}{
		"native": {want: "| 101 |", next: func(c fiber.Ctx) error {
			c.Status(fiber.StatusSwitchingProtocols)
			return nil
		}},
		"before an adaptor handler": {want: "| 201 |", next: adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
		})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, logged := loggerTestApp(t, &Config{Format: DefaultFormat})
			app.Get("/", func(c fiber.Ctx) error {
				c.RequestCtx().HijackSetNoResponse(true)
				c.Hijack(func(net.Conn) {})
				return c.Next()
			}, tc.next)
			_, err := app.Test(apptest.Req(fiber.MethodGet, "/"))
			require.ErrorIs(t, err, fiber.ErrTestGotEmptyResponse)
			require.Contains(t, logged.String(), tc.want)
		})
	}
}

func Test_Logger_AdaptorHijackKeepsStatus(t *testing.T) {
	t.Parallel()
	logged := make(chan string, 1)
	app := fiber.New()
	app.Use(New(Config{Format: "${status}", Stream: io.Discard, Done: func(_ fiber.Ctx, logString []byte) {
		logged <- string(logString)
	}}))
	app.Get("/ws", adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		//nolint:errcheck // the client reads what arrived
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		rw.Flush()   //nolint:errcheck // the client reads what arrived
		conn.Close() //nolint:errcheck // the client reads what arrived
	}))
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	conn := apptest.Dial(t, ln)
	_, err := conn.Write([]byte("GET /ws HTTP/1.1\r\nHost: app.example\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
	require.Equal(t, "200", apptest.Recv(t, logged, 5*time.Second, "the request was not logged"))
}

func Test_Logger_ConfigDefault_TimeInterval(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label string
		dur   time.Duration
		want  time.Duration
	}{
		{label: "zero defaults", dur: 0, want: ConfigDefault.TimeInterval},
		{label: "negative defaults", dur: -time.Second, want: ConfigDefault.TimeInterval},
		{label: "negative beyond int32 defaults", dur: -3 * time.Second, want: ConfigDefault.TimeInterval},
		{label: "positive beyond int32 preserved", dur: 3 * time.Second, want: 3 * time.Second},
		{label: "one hour preserved", dur: time.Hour, want: time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			cfg := configDefault(Config{TimeInterval: tc.dur})
			require.Equal(t, tc.want, cfg.TimeInterval)
		})
	}
}
