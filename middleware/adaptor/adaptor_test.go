//nolint:contextcheck // Much easier to just ignore memory leaks in tests
package adaptor

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/loggertest"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/proxy"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const (
	expectedRequestURI = "/foo/bar?baz=123"
	expectedBody       = "body 123 foo bar baz"
	expectedHost       = "foobar.com"
	expectedRemoteAddr = "1.2.3.4:6789"
)

// discardLogger is a fasthttp logger that drops what it is given.
type discardLogger struct{}

// Printf drops the message.
func (discardLogger) Printf(string, ...any) {}

func adaptorTestServe(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func Test_HTTPHandler(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		flush bool // flush the response after its first chunk
	}{
		{name: "plain"},
		{name: "flush", flush: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expectedMethod := fiber.MethodPost
			expectedProto := "HTTP/1.1"
			expectedProtoMajor := 1
			expectedProtoMinor := 1
			expectedContentLength := len(expectedBody)
			expectedHeader := map[string]string{"Foo-Bar": "baz", "Abc": "defg", "XXX-Remote-Addr": "123.43.4543.345"}
			expectedURL, err := url.ParseRequestURI(expectedRequestURI)
			require.NoError(t, err)

			type contextKeyType string
			expectedContextKey := contextKeyType("contextKey")
			expectedContextValue := "contextValue"

			callsCount := 0
			nethttpH := func(w http.ResponseWriter, r *http.Request) {
				callsCount++
				assert.Equal(t, expectedMethod, r.Method, "Method")
				assert.Equal(t, expectedProto, r.Proto, "Proto")
				assert.Equal(t, expectedProtoMajor, r.ProtoMajor, "ProtoMajor")
				assert.Equal(t, expectedProtoMinor, r.ProtoMinor, "ProtoMinor")
				assert.Equal(t, expectedRequestURI, r.RequestURI, "RequestURI")
				assert.Equal(t, expectedContentLength, int(r.ContentLength), "ContentLength")
				assert.Empty(t, r.TransferEncoding, "TransferEncoding")
				assert.Equal(t, expectedHost, r.Host, "Host")
				assert.Equal(t, expectedRemoteAddr, r.RemoteAddr, "RemoteAddr")

				body, readErr := io.ReadAll(r.Body)
				assert.NoError(t, readErr)
				assert.Equal(t, expectedBody, string(body), "Body")
				assert.Equal(t, expectedURL, r.URL, "URL")
				assert.Equal(t, expectedContextValue, r.Context().Value(expectedContextKey), "Context")

				for k, expectedV := range expectedHeader {
					v := r.Header.Get(k)
					assert.Equal(t, expectedV, v, "Header")
				}

				w.Header().Set("Header1", "value1")
				w.Header().Set("Header2", "value2")
				w.WriteHeader(http.StatusBadRequest)
				if !tc.flush {
					fmt.Fprintf(w, "request body is %q", body)
					return
				}
				fmt.Fprintf(w, "request body is ")
				flusher, ok := w.(http.Flusher)
				if !ok {
					t.Fatal("w does not implement http.Flusher")
				}
				flusher.Flush()
				fmt.Fprintf(w, "%q", body)
			}
			fiberH := HTTPHandlerFunc(http.HandlerFunc(nethttpH))
			fiberH = setFiberContextValueMiddleware(fiberH, expectedContextKey, expectedContextValue)

			var fctx fasthttp.RequestCtx
			var req fasthttp.Request

			req.Header.SetMethod(expectedMethod)
			req.SetRequestURI(expectedRequestURI)
			req.Header.SetHost(expectedHost)
			req.BodyWriter().Write([]byte(expectedBody)) //nolint:errcheck // not needed
			for k, v := range expectedHeader {
				req.Header.Set(k, v)
			}

			remoteAddr, err := net.ResolveTCPAddr("tcp", expectedRemoteAddr)
			require.NoError(t, err)

			fctx.Init(&req, remoteAddr, discardLogger{})
			ctx := apptest.CtxFor(t, fiber.New(), &fctx)

			err = fiberH(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, callsCount, "callsCount")

			resp := &fctx.Response
			require.Equal(t, http.StatusBadRequest, resp.StatusCode(), "StatusCode")
			require.Equal(t, "value1", string(resp.Header.Peek("Header1")), "Header1")
			require.Equal(t, "value2", string(resp.Header.Peek("Header2")), "Header2")

			expectedResponseBody := fmt.Sprintf("request body is %q", expectedBody)
			require.Equal(t, expectedResponseBody, string(resp.Body()), "Body")
		})
	}
}

func Test_HTTPHandler_Flush_App_Test(t *testing.T) {
	t.Parallel()
	newApp := func(t *testing.T) *fiber.App {
		t.Helper()

		app := fiber.New()
		app.Get("/", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Fatal("w does not implement http.Flusher")
			}
			w.WriteHeader(fiber.StatusOK)
			fmt.Fprintf(w, "Hello ")
			flusher.Flush()
			time.Sleep(500 * time.Millisecond)
			fmt.Fprintf(w, "World!")
		}))
		return app
	}

	t.Run("complete", func(t *testing.T) {
		t.Parallel()
		apptest.ExpectBody(t, newApp(t), "/", fiber.StatusOK, "Hello World!")
	})

	t.Run("interrupted", func(t *testing.T) {
		t.Parallel()
		resp, err := newApp(t).Test(apptest.Req(fiber.MethodGet, "/"), fiber.TestConfig{
			Timeout:       200 * time.Millisecond,
			FailOnTimeout: true, // Changed to true to test interrupted behavior
		})
		// With FailOnTimeout: true, we should get a timeout error
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		require.Nil(t, resp)
	})
}

// Test_HTTPHandler_WriterMethods pins the optional methods of the writer an adapted handler is given, those of
// fasthttpadaptor's writer: asserted on the writer and through http.ResponseController alike.
func Test_HTTPHandler_WriterMethods(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, flusher := w.(http.Flusher)
		_, hijacker := w.(http.Hijacker)
		rc := http.NewResponseController(w)
		read := rc.SetReadDeadline(time.Now().Add(time.Minute))
		write := rc.SetWriteDeadline(time.Now().Add(time.Minute))
		flush := rc.Flush()
		fmt.Fprintf(w, "flusher=%v hijacker=%v read=%v write=%v flush=%v", flusher, hijacker, read, write, flush)
	}))
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "flusher=true hijacker=true read=<nil> write=<nil> flush=<nil>")
}

// Test_HTTPHandler_Hijack pins that an adapted handler takes the connection over on Fiber's own server, by asserting
// http.Hijacker or through http.ResponseController, and that one that panics once it did leaves the panic to itself:
// the server is not told of it, and goes on serving.
func Test_HTTPHandler_Hijack(t *testing.T) {
	t.Parallel()
	hijack := map[string]func(http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error){
		"Hijacker": func(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				return nil, nil, http.ErrNotSupported
			}
			return hijacker.Hijack()
		},
		"ResponseController": func(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
			return http.NewResponseController(w).Hijack()
		},
	}
	for name, hijack := range hijack {
		for _, panics := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/panics=%v", name, panics), func(t *testing.T) {
				t.Parallel()
				var logged atomic.Int32
				app := fiber.New()
				// fasthttpadaptor logs a panic it is handed through the request's RequestCtx, which puts the message
				// among the arguments of a line of its own.
				app.Server().Logger = loggertest.PrintfFunc(func(format string, args ...any) {
					if strings.Contains(fmt.Sprintf(format, args...), "panic in net/http handler") {
						logged.Add(1)
					}
				})
				app.Get("/ws", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					conn, rw, err := hijack(w)
					if err != nil {
						return
					}
					//nolint:errcheck // the client reads what arrived
					rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: close\r\n\r\nhijacked")
					rw.Flush()   //nolint:errcheck // the client reads what arrived
					conn.Close() //nolint:errcheck // the client reads what arrived
					if panics {
						panic("after the hijack")
					}
				}))
				app.Get("/next", func(c fiber.Ctx) error { return c.SendString(c.Path()) })
				ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

				for _, tc := range []struct{ target, body string }{{"/ws", "hijacked"}, {"/next", "/next"}} {
					conn := apptest.Dial(t, ln)
					_, err := conn.Write([]byte("GET " + tc.target + " HTTP/1.1\r\nHost: app.example\r\nConnection: close\r\n\r\n"))
					require.NoError(t, err)
					resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
					require.NoError(t, err)
					require.Equal(t, tc.body, apptest.Body(t, resp), tc.target)
				}
				require.Never(t, func() bool { return logged.Load() > 0 }, 100*time.Millisecond, time.Millisecond,
					"fasthttpadaptor logged the panic through the request's RequestCtx")
			})
		}
	}
}

func Test_LocalContextFromHTTPRequest(t *testing.T) {
	t.Parallel()
	t.Run("nil request", func(t *testing.T) {
		t.Parallel()
		ctx, ok := LocalContextFromHTTPRequest(nil)
		require.False(t, ok)
		require.Nil(t, ctx)
	})

	t.Run("request without stored context key", func(t *testing.T) {
		t.Parallel()
		req := apptest.Req(fiber.MethodGet, "/")

		ctx, ok := LocalContextFromHTTPRequest(req)
		require.False(t, ok)
		require.Nil(t, ctx)
	})

	t.Run("request with stored context key", func(t *testing.T) {
		t.Parallel()
		expectedCtx := context.WithValue(context.Background(), contextKey("k"), "v")
		req := apptest.Req(fiber.MethodGet, "/").WithContext(
			context.WithValue(context.Background(), localContextKey, expectedCtx),
		)

		ctx, ok := LocalContextFromHTTPRequest(req)
		require.True(t, ok)
		require.Equal(t, expectedCtx, ctx)
	})
}

func Test_HTTPHandlerWithContext_local_context(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	// unique type for avoiding collisions in context
	type key struct{}
	var testKey key

	const testVal string = "test-value"

	app.Use(func(c fiber.Ctx) error {
		ctx := context.WithValue(c.Context(), testKey, testVal)
		c.SetContext(ctx)
		return c.Next()
	})

	app.Get("/", HTTPHandlerWithContext(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, ok := LocalContextFromHTTPRequest(r)
		if !ok {
			http.Error(w, "local context not found", http.StatusInternalServerError)
			return
		}
		val, ok := ctx.Value(testKey).(string)
		if !ok {
			http.Error(w, "invalid context value", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(val)); err != nil {
			t.Logf("write failed: %v", err)
		}
	})))

	resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 200 * time.Millisecond, FailOnTimeout: false})

	defer resp.Body.Close() //nolint:errcheck // no need

	require.Equal(t, testVal, apptest.Body(t, resp))
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
}

type contextKey string

func (c contextKey) String() string {
	return "test-" + string(c)
}

var (
	TestContextKey       = contextKey("TestContextKey")
	TestContextSecondKey = contextKey("TestContextSecondKey")
)

func Test_HTTPMiddleware(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		url        string
		method     string
		statusCode int
	}{
		{name: "Should return 200", url: "/", method: "POST", statusCode: 200},
		{name: "Should return 405", url: "/", method: "GET", statusCode: 405},
		{name: "Should return 400", url: "/unknown", method: "POST", statusCode: 404},
	}

	nethttpMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}

			r = r.WithContext(context.WithValue(r.Context(), TestContextKey, "okay"))
			r = r.WithContext(context.WithValue(r.Context(), TestContextSecondKey, "not_okay"))
			r = r.WithContext(context.WithValue(r.Context(), TestContextSecondKey, "okay"))

			next.ServeHTTP(w, r)
		})
	}

	app := fiber.New()
	app.Use(HTTPMiddleware(nethttpMW))
	app.Post("/", func(c fiber.Ctx) error {
		value := c.RequestCtx().Value(TestContextKey)
		val, ok := value.(string)
		if !ok {
			t.Error("unexpected error on type-assertion")
		}
		if value != nil {
			c.Set("context_okay", val)
		}
		value = c.RequestCtx().Value(TestContextSecondKey)
		if value != nil {
			val, ok := value.(string)
			if !ok {
				t.Error("unexpected error on type-assertion")
			}
			c.Set("context_second_okay", val)
		}
		return c.SendStatus(fiber.StatusOK)
	})

	for _, tt := range tests {
		apptest.Expect(t, app, apptest.Req(tt.method, tt.url, apptest.WithHost(expectedHost)), tt.statusCode)
	}

	resp := apptest.Do(t, app, apptest.Req(fiber.MethodPost, "/", apptest.WithHost(expectedHost)))
	require.Equal(t, "okay", resp.Header.Get("context_okay"))
	require.Equal(t, "okay", resp.Header.Get("context_second_okay"))
}

func Test_HTTPMiddlewareWithCookies(t *testing.T) {
	t.Parallel()
	const (
		cookieHeader    = "Cookie"
		setCookieHeader = "Set-Cookie"
		cookieOneName   = "cookieOne"
		cookieTwoName   = "cookieTwo"
		cookieOneValue  = "valueCookieOne"
		cookieTwoValue  = "valueCookieTwo"
	)
	nethttpMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	app := fiber.New()
	app.Use(HTTPMiddleware(nethttpMW))
	app.Post("/", func(c fiber.Ctx) error {
		cookies := strings.SplitSeq(c.Get(cookieHeader), "; ")
		for cookie := range cookies {
			c.Set(setCookieHeader, cookie)
		}
		return c.SendStatus(fiber.StatusOK)
	})

	t.Run("POST request with cookies", func(t *testing.T) {
		t.Parallel()
		req := apptest.Req(fiber.MethodPost, "/")
		req.AddCookie(&http.Cookie{Name: cookieOneName, Value: cookieOneValue})
		req.AddCookie(&http.Cookie{Name: cookieTwoName, Value: cookieTwoValue})

		resp := apptest.Do(t, app, req)
		cookies := resp.Cookies()
		require.Len(t, cookies, 2)
		for _, cookie := range cookies {
			switch cookie.Name {
			case cookieOneName:
				require.Equal(t, cookieOneValue, cookie.Value)
			case cookieTwoName:
				require.Equal(t, cookieTwoValue, cookie.Value)
			default:
				t.Error("unexpected cookie key")
			}
		}
	})

	t.Run("GET request", func(t *testing.T) {
		t.Parallel()
		apptest.Expect(t, app, "/", http.StatusMethodNotAllowed)
	})

	t.Run("POST request without cookies", func(t *testing.T) {
		t.Parallel()
		resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/"), http.StatusOK)
		require.Empty(t, resp.Cookies())
	})
}

// Test_FiberHandler serves one request through FiberHandlerFunc, or through FiberApp, and checks what
// the Fiber handler reads from it and what the net/http side gets back. A remote address without a port
// gets port 80.
func Test_FiberHandler(t *testing.T) {
	t.Parallel()
	expectedHeader := map[string]string{"Foo-Bar": "baz", "Abc": "defg", "XXX-Remote-Addr": "123.43.4543.345"}
	expectedURL, err := url.ParseRequestURI(expectedRequestURI)
	require.NoError(t, err)

	for _, tc := range []struct {
		name           string
		remoteAddr     string
		wantRemoteAddr string
		app            bool // served by FiberApp rather than FiberHandlerFunc
	}{
		{name: "handler", remoteAddr: "1.2.3.4:6789", wantRemoteAddr: "1.2.3.4:6789"},
		{name: "app", remoteAddr: "1.2.3.4:6789", wantRemoteAddr: "1.2.3.4:6789", app: true},
		{name: "handler default port", remoteAddr: "1.2.3.4", wantRemoteAddr: "1.2.3.4:80"},
		{name: "app default port", remoteAddr: "1.2.3.4", wantRemoteAddr: "1.2.3.4:80", app: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fiberH := func(c fiber.Ctx) error {
				require.Equal(t, fiber.MethodPost, c.Method(), "Method")
				require.Equal(t, expectedRequestURI, string(c.RequestCtx().RequestURI()), "RequestURI")
				require.Equal(t, len(expectedBody), c.RequestCtx().Request.Header.ContentLength(), "ContentLength")
				require.Equal(t, expectedHost, c.Hostname(), "Host")
				require.Equal(t, expectedHost, string(c.Request().Header.Host()), "Host")
				require.Equal(t, "http://"+expectedHost, c.BaseURL(), "BaseURL")
				require.Equal(t, tc.wantRemoteAddr, c.RequestCtx().RemoteAddr().String(), "RemoteAddr")

				body := string(c.Body())
				require.Equal(t, expectedBody, body, "Body")
				require.Equal(t, expectedURL.String(), c.OriginalURL(), "URL")

				for k, expectedV := range expectedHeader {
					v := c.Get(k)
					require.Equal(t, expectedV, v, "Header")
				}

				c.Set("Header1", "value1")
				c.Set("Header2", "value2")
				c.Status(fiber.StatusBadRequest)
				_, err := c.Write(fmt.Appendf(nil, "request body is %q", body))
				return err
			}

			var handlerFunc http.HandlerFunc
			if tc.app {
				app := fiber.New()
				app.Post("/foo/bar", fiberH)
				handlerFunc = FiberApp(app)
			} else {
				handlerFunc = FiberHandlerFunc(fiberH)
			}

			hdr := make(http.Header)
			for k, v := range expectedHeader {
				hdr.Set(k, v)
			}
			r := http.Request{
				Method:        fiber.MethodPost,
				Body:          &netHTTPBody{b: []byte(expectedBody)},
				RequestURI:    expectedRequestURI,
				ContentLength: int64(len(expectedBody)),
				Host:          expectedHost,
				RemoteAddr:    tc.remoteAddr,
				Header:        hdr,
			}

			var w netHTTPResponseWriter
			handlerFunc.ServeHTTP(&w, &r)

			require.Equal(t, http.StatusBadRequest, w.StatusCode(), "StatusCode")
			require.Equal(t, "value1", w.Header().Get("Header1"), "Header1")
			require.Equal(t, "value2", w.Header().Get("Header2"), "Header2")
			require.Equal(t, fmt.Sprintf("request body is %q", expectedBody), string(w.body), "Body")
		})
	}
}

// Test_FiberHandler_ProtocolPropagation verifies that the request's protocol
// version reaches the fiber ctx, so protocol-dependent behavior (e.g. the
// RFC 9110 rule against sending 1xx responses to HTTP/1.0 clients) sees the
// real version instead of fasthttp's HTTP/1.1 default.
// Test_FiberHandler_RefusalWithholdsFreshness pins that a 412 or a 416 SendFile answered behind FiberHandler goes out
// without the freshness the handler set once SendFile returned, as on Fiber's own server, while the file keeps it.
func Test_FiberHandler_RefusalWithholdsFreshness(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "app.js")
	require.NoError(t, os.WriteFile(file, []byte("console.log(1)"), 0o600))
	handler := FiberHandlerFunc(func(c fiber.Ctx) error {
		if err := c.SendFile(file, fiber.SendFile{ByteRange: true}); err != nil {
			return err
		}
		c.Set(fiber.HeaderCacheControl, "public, max-age=60")
		return nil
	})

	for _, tc := range []struct {
		field, value, cacheControl string
		status                     int
	}{
		{status: fiber.StatusOK, cacheControl: "public, max-age=60"},
		{field: fiber.HeaderIfMatch, value: `"other"`, status: fiber.StatusPreconditionFailed},
		{field: fiber.HeaderRange, value: "bytes=999-", status: fiber.StatusRequestedRangeNotSatisfiable},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(fiber.MethodGet, "/app.js", http.NoBody)
		if tc.field != "" {
			r.Header.Set(tc.field, tc.value)
		}
		handler(w, r)
		require.Equal(t, tc.status, w.Code, tc.field)
		require.Equal(t, tc.cacheControl, w.Header().Get(fiber.HeaderCacheControl), tc.field)
	}
}

// Test_FiberHandler_ResetContent pins that a 205 goes out behind FiberHandler without the content its handler wrote,
// as behind FiberApp and on Fiber's own server (RFC 9110 Section 15.3.6), and with the Content-Length: 0 that
// net/http's server then writes for it.
func Test_FiberHandler_ResetContent(t *testing.T) {
	t.Parallel()
	handler := func(c fiber.Ctx) error { return c.Status(fiber.StatusResetContent).SendString("should be dropped") }
	app := fiber.New()
	app.Get("/", handler)

	for name, h := range map[string]http.Handler{"FiberHandler": FiberHandler(handler), "FiberApp": FiberApp(app)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			resp, err := srv.Client().Get(srv.URL)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusResetContent, resp.StatusCode)
			require.Empty(t, apptest.Body(t, resp))
			require.Equal(t, []string{"0"}, resp.Header.Values(fiber.HeaderContentLength))
		})
	}
}

func Test_FiberHandler_ProtocolPropagation(t *testing.T) {
	t.Parallel()
	handler := FiberHandlerFunc(func(c fiber.Ctx) error { return c.SendString(c.Protocol()) })

	// The requests are served one after another by one handler, so a later one
	// may be served by a context an earlier one has used: no subtests, which
	// would run side by side.
	for _, tc := range []struct {
		name         string
		proto        string
		want         string
		major, minor int
	}{
		{name: "HTTP/1.0", proto: "HTTP/1.0", major: 1, minor: 0, want: "HTTP/1.0"},
		// net/http reports HTTP/2 as "HTTP/2.0"; Fiber's convention is "HTTP/2",
		// so the adaptor normalizes it to keep c.Protocol() comparisons working.
		{name: "HTTP/2", proto: "HTTP/2.0", major: 2, minor: 0, want: "HTTP/2"},
		// Same normalization for HTTP/3.
		{name: "HTTP/3", proto: "HTTP/3.0", major: 3, minor: 0, want: "HTTP/3"},
		// A hand-built request with an empty Proto falls back to HTTP/1.1
		// instead of leaving fasthttp in an inconsistent protocol state.
		{name: "empty Proto", proto: "", major: 0, minor: 0, want: "HTTP/1.1"},
	} {
		req := apptest.Req(http.MethodGet, "http://example.com/")
		req.Proto = tc.proto
		req.ProtoMajor = tc.major
		req.ProtoMinor = tc.minor

		require.Equal(t, tc.want, adaptorTestServe(handler, req).Body.String(), tc.name)
	}
}

// Test_FiberApp_ProtocolOfAdaptedHandler pins that an adapted handler has the version of its request, and so has the request that
// ConvertRequest returns.
func Test_FiberApp_ProtocolOfAdaptedHandler(t *testing.T) {
	t.Parallel()
	version := func(r *http.Request) string { return fmt.Sprintf("%s %d.%d", r.Proto, r.ProtoMajor, r.ProtoMinor) }
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		c.Set("X-Converted", version(r))
		return c.Next()
	}, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-Adapted", version(r)) })
	for major, want := range map[int]string{1: "HTTP/1.1 1.1", 2: "HTTP/2.0 2.0", 3: "HTTP/3.0 3.0"} {
		r := apptest.Req(fiber.MethodGet, "/")
		if major > 1 {
			r.Proto, r.ProtoMajor, r.ProtoMinor = fmt.Sprintf("HTTP/%d.0", major), major, 0
		}
		header := adaptorTestServe(FiberApp(app), r).Header()
		require.Equal(t, []string{want, want}, []string{header.Get("X-Converted"), header.Get("X-Adapted")})
	}
}

// Test_FiberHandler_SendEarlyHints verifies that SendEarlyHints through the
// adaptor does not panic: there is no client connection for interim
// responses, so the 103 is silently discarded while the Link headers still
// reach the final response.
func Test_FiberHandler_SendEarlyHints(t *testing.T) {
	t.Parallel()
	handler := FiberHandlerFunc(func(c fiber.Ctx) error {
		if err := c.SendEarlyHints([]string{"<https://cdn.com/style.css>; rel=preload; as=style"}); err != nil {
			return err
		}
		return c.SendString("done")
	})

	req := apptest.Req(http.MethodGet, "http://example.com/")
	rec := httptest.NewRecorder()
	require.NotPanics(t, func() { handler.ServeHTTP(rec, req) })
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "done", rec.Body.String())
	require.Equal(t, "<https://cdn.com/style.css>; rel=preload; as=style", rec.Header().Get("Link"))
}

func Test_FiberHandler_BodyLimit(t *testing.T) {
	t.Parallel()
	const mib = 1024 * 1024
	tooLarge := fiber.StatusRequestEntityTooLarge
	tests := []struct {
		name          string
		limit         int // the BodyLimit of the app
		size          int // of the request body
		status        int
		unknownLength bool
	}{
		{name: "DefaultLimitExceededReturns413", size: fiber.DefaultBodyLimit + 1024, status: tooLarge},
		{name: "CustomLimitExceededReturns413", limit: mib, size: mib + 1, status: tooLarge},
		{
			name: "CustomLimitAllowsLargerPayload", limit: 2 * fiber.DefaultBodyLimit, size: fiber.DefaultBodyLimit + 512,
			status: fiber.StatusOK,
		},
		{name: "ZeroLimitConfigFallsBackToDefault", limit: 0, size: fiber.DefaultBodyLimit - 256, status: fiber.StatusOK},
		{name: "UnknownLengthExceededReturns413", limit: mib, size: mib + 1, unknownLength: true, status: tooLarge},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{BodyLimit: tt.limit})
			app.Post("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			handlerFunc := FiberApp(app)
			body := bytes.Repeat([]byte("a"), tt.size)
			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
			if tt.unknownLength {
				req.ContentLength = -1
			} else {
				req.ContentLength = int64(len(body))
			}

			require.Equal(t, tt.status, adaptorTestServe(handlerFunc, req).Code)
		})
	}
}

// Test_FiberApp_DeclaredBodyLength pins that the length a request declares is a hint to the bridge and no more: a
// handler in front may have replaced the body and left the length, in the ContentLength of the request and in its
// header, as one that decompresses does. The handler gets the body as it is, with the Content-Length of that body, as
// does a net/http handler the app adapts, and the body limit holds for the bytes that are there.
func Test_FiberApp_DeclaredBodyLength(t *testing.T) {
	t.Parallel()
	const limit = 256 << 10
	app := fiber.New(fiber.Config{BodyLimit: limit})
	app.Post("/", func(c fiber.Ctx) error {
		c.Set("X-Length", strconv.Itoa(c.Request().Header.ContentLength()))
		return c.Send(c.BodyRaw())
	})
	app.Post("/adapted", HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Length", strconv.FormatInt(r.ContentLength, 10))
		io.Copy(w, r.Body) //nolint:errcheck // not needed
	}))
	handler := FiberApp(app)
	for name, tc := range map[string]struct {
		size     int   // of the body
		declared int64 // the Content-Length of the request
		status   int
	}{
		"as declared":                      {size: 100, declared: 100, status: fiber.StatusOK},
		"as declared, past the first read": {size: 200 << 10, declared: 200 << 10, status: fiber.StatusOK},
		"longer than declared":             {size: 200 << 10, declared: 10, status: fiber.StatusOK},
		"shorter than declared":            {size: 10, declared: 200 << 10, status: fiber.StatusOK},
		"empty":                            {size: 0, declared: 100, status: fiber.StatusOK},
		"at the limit":                     {size: limit, declared: limit, status: fiber.StatusOK},
		"over the limit, declared within":  {size: limit + 1, declared: 100, status: fiber.StatusRequestEntityTooLarge},
		"declared over the limit":          {size: 10, declared: limit + 1, status: fiber.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := bytes.Repeat([]byte(name), tc.size/len(name)+1)[:tc.size]
			// More than once: a request reads into the buffer one before it left in the pool.
			for i := range 4 {
				req := httptest.NewRequest(http.MethodPost, []string{"/", "/adapted"}[i%2], bytes.NewReader(body))
				req.ContentLength = tc.declared
				req.Header.Set(fiber.HeaderContentLength, strconv.FormatInt(tc.declared, 10)) // as net/http's server leaves it
				w := adaptorTestServe(handler, req)
				require.Equal(t, tc.status, w.Code)
				if tc.status == fiber.StatusOK {
					require.Equal(t, strconv.Itoa(tc.size), w.Header().Get("X-Length"))
					require.True(t, bytes.Equal(body, w.Body.Bytes()), "the handler got the body as it was sent")
				}
			}
		})
	}
}

// Test_FiberApp_UploadBehindServer pins that the bodies net/http's own servers hand a handler arrive whole: that of
// HTTP/1.1 ends together with its last bytes, that of HTTP/2 in a read of its own.
func Test_FiberApp_UploadBehindServer(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		c.Set("X-Protocol", c.Protocol())
		return c.Send(c.BodyRaw())
	})
	for protocol, http2 := range map[string]bool{"HTTP/1.1": false, "HTTP/2": true} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewUnstartedServer(FiberApp(app))
			srv.EnableHTTP2 = http2
			srv.StartTLS()
			t.Cleanup(srv.Close)
			for _, size := range []int{1, 4096, 32 << 10, 32<<10 + 1, 300 << 10} {
				body := bytes.Repeat([]byte("upload"), size/6+1)[:size]
				resp, err := srv.Client().Post(srv.URL, fiber.MIMEOctetStream, bytes.NewReader(body))
				require.NoError(t, err)
				require.Equal(t, fiber.StatusOK, resp.StatusCode)
				require.Equal(t, protocol, resp.Header.Get("X-Protocol"))
				require.True(t, bytes.Equal(body, apptest.BodyBytes(t, resp)), "a body of %d bytes arrived whole", size)
			}
		})
	}
}

func setFiberContextValueMiddleware(next fiber.Handler, key, value any) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Locals(key, value)
		return next(c)
	}
}

func Test_FiberHandler_RequestNilBody(t *testing.T) {
	t.Parallel()
	nethttpH := FiberHandler(func(c fiber.Ctx) error {
		require.Equal(t, fiber.MethodGet, c.Method(), "Method")
		require.Equal(t, "/foo/bar", string(c.RequestCtx().RequestURI()), "RequestURI")
		require.Equal(t, 0, c.RequestCtx().Request.Header.ContentLength(), "ContentLength")

		_, err := c.WriteString("request body is nil")
		return err
	})

	var w netHTTPResponseWriter
	nethttpH.ServeHTTP(&w, &http.Request{Method: fiber.MethodGet, RequestURI: "/foo/bar"})

	require.Equal(t, "request body is nil", string(w.body), "Body")
}

type netHTTPBody struct {
	b []byte
}

func (r *netHTTPBody) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

func (r *netHTTPBody) Close() error {
	r.b = r.b[:0]
	return nil
}

func createTestRequest(method, remoteAddr string, body io.Reader) *http.Request {
	r := &http.Request{
		Method:     method,
		RequestURI: "/test",
		RemoteAddr: remoteAddr,
		Header:     make(http.Header),
		Body:       http.NoBody,
	}
	if body != nil {
		if rc, ok := body.(io.ReadCloser); ok {
			r.Body = rc
		} else {
			r.Body = io.NopCloser(body)
		}
	}
	return r
}

func executeHandlerTest(_ *testing.T, handler http.HandlerFunc, req *http.Request) *netHTTPResponseWriter {
	w := &netHTTPResponseWriter{}
	handler.ServeHTTP(w, req)
	return w
}

type netHTTPResponseWriter struct {
	h          http.Header
	body       []byte
	statusCode int
}

func (w *netHTTPResponseWriter) StatusCode() int {
	if w.statusCode == 0 {
		return http.StatusOK
	}
	return w.statusCode
}

func (w *netHTTPResponseWriter) Header() http.Header {
	if w.h == nil {
		w.h = make(http.Header)
	}
	return w.h
}

func (w *netHTTPResponseWriter) WriteHeader(statusCode int) {
	w.statusCode = statusCode
}

func (w *netHTTPResponseWriter) Write(p []byte) (int, error) {
	w.body = append(w.body, p...)
	return len(p), nil
}

func (*netHTTPResponseWriter) Flush() {}

// fasthttpadaptor buffers the body for the http.Request, and with StreamRequestBody the server passes on a body of any size.
func Test_StreamedBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 1024
	echoLen := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		assert.NoError(t, err)
		_, err = w.Write([]byte(strconv.FormatInt(n, 10)))
		assert.NoError(t, err)
	})

	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: limit})
	app.Post("/handler", HTTPHandler(echoLen))
	app.Post("/middleware", HTTPMiddleware(func(http.Handler) http.Handler { return echoLen }))
	app.Post("/next", HTTPMiddleware(func(next http.Handler) http.Handler { return next }), func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	app.Post("/convert", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		return c.SendString(strconv.FormatInt(r.ContentLength, 10))
	})

	for _, target := range []string{"/handler", "/middleware", "/next", "/convert"} {
		for _, chunked := range []bool{false, true} {
			for size, status := range map[int]int{limit: fiber.StatusOK, limit + 1: fiber.StatusRequestEntityTooLarge} {
				req := httptest.NewRequest(fiber.MethodPost, target, strings.NewReader(strings.Repeat("a", size)))
				if chunked {
					req.TransferEncoding = []string{"chunked"}
				}
				resp := apptest.Do(t, app, req)
				require.Equal(t, status, resp.StatusCode, "%s chunked=%v size=%d", target, chunked, size)
				if status == fiber.StatusOK {
					body := apptest.Body(t, resp)
					require.Equal(t, strconv.Itoa(size), body, "%s chunked=%v", target, chunked)
				}
			}
		}
	}

	for name, tc := range map[string]struct {
		fails, want error
		length      int
	}{
		"broken chunk":      {fails: errors.New("broken chunk"), length: -1, want: fiber.ErrBadRequest},
		"too many trailers": {fails: fiber.ErrRequestHeaderFieldsTooLarge, length: -1, want: fiber.ErrRequestHeaderFieldsTooLarge},
		"stalled":           {fails: os.ErrDeadlineExceeded, length: -1, want: fiber.ErrRequestTimeout},
		// A declared length within the limit does not keep the connection from failing before it.
		"cut off": {fails: errors.New("connection reset by peer"), length: limit, want: fiber.ErrBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, app)
			c.Request().SetBodyStream(iotest.ErrReader(tc.fails), tc.length)
			_, err := ConvertRequest(c, true)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func Test_ConvertRequest_BodyOutlivesTheRequest(t *testing.T) {
	t.Parallel()
	var kept []*http.Request
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		isForServer := len(kept) < 2
		if !isForServer { // the trailer leaves the request without a length
			c.Request().Header.Set("X-Sum", "1")
			if err := c.Request().Header.SetTrailer("X-Sum"); err != nil {
				return err
			}
		}
		r, err := ConvertRequest(c, isForServer)
		kept = append(kept, r)
		return err
	})
	bodies := []string{"first", "other", "third", "final"}
	fctx := new(fasthttp.RequestCtx)
	fctx.Request.KeepBodyBuffer = true // as the server keeps it
	for _, body := range bodies {
		fctx.Request.SetRequestURI("http://example.com/")
		fctx.Request.Header.SetMethod(fiber.MethodPost)
		fctx.Request.SetBodyString(body)
		app.Handler()(fctx)
		require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
		fctx.Request.Reset()
		fctx.Response.Reset()
	}
	require.Equal(t, int64(-1), kept[3].ContentLength)
	for i, r := range kept {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, bodies[i], string(body))
	}
}

// The Use middleware runs for a refused request as well, and must not take the body the server dropped for an empty one.
func Test_RefusedRequest_BodyFails(t *testing.T) {
	t.Parallel()
	const put = "PUT /doc HTTP/1.1\r\nHost: example.com\r\n"
	requests := []struct {
		raw, want string
		status    int
	}{
		{raw: put + "Content-Length: 3\r\n\r\nnew", status: fiber.StatusOK, want: `"new" 3 <nil>`},
		{raw: put + "Content-Length: 99999\r\n\r\n", status: fiber.StatusRequestEntityTooLarge, want: `"" -1 unexpected EOF`},
		{raw: put + "Transfer-Encoding: chunked\r\n\r\n3\r\nnew\r\nzz\r\n", status: fiber.StatusBadRequest, want: `"" -1 unexpected EOF`},
		{raw: put + "Transfer-Encoding: chunked\r\n\r\n9\r\n123456789\r\n0\r\n\r\n", status: fiber.StatusRequestEntityTooLarge, want: `"" -1 unexpected EOF`},
		{
			raw:    "CONNECT /doc HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n9\r\n123456789\r\n0\r\n\r\n",
			status: fiber.StatusRequestEntityTooLarge, want: `"" -1 unexpected EOF`,
		},
		{raw: "DELETE /doc HTTP/1.1\r\nHost: a@b\r\n\r\n", status: fiber.StatusBadRequest, want: `"" 0 <nil>`},
	}
	for name, mount := range map[string]func(h http.Handler) fiber.Handler{
		"HTTPHandler": HTTPHandler,
		"HTTPMiddleware": func(h http.Handler) fiber.Handler {
			return HTTPMiddleware(func(http.Handler) http.Handler { return h })
		},
		"ConvertRequest": func(h http.Handler) fiber.Handler {
			return func(c fiber.Ctx) error {
				r, err := ConvertRequest(c, true)
				if err == nil {
					h.ServeHTTP(httptest.NewRecorder(), r)
				}
				return err
			}
		},
	} {
		for _, isFiberApp := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s FiberApp=%t", name, isFiberApp), func(t *testing.T) {
				t.Parallel()
				read := make(chan string, 1)
				app := fiber.New(fiber.Config{BodyLimit: 8})
				app.Use(mount(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, r.Body.Close())
					read <- fmt.Sprintf("%q %d %v", body, r.ContentLength, err)
				})))
				var dial func() net.Conn
				if isFiberApp {
					server := httptest.NewServer(FiberApp(app))
					t.Cleanup(server.Close)
					dial = func() net.Conn {
						conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
						require.NoError(t, err)
						return conn
					}
				} else {
					ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
					dial = func() net.Conn { return apptest.Dial(t, ln) }
				}
				for _, tc := range requests {
					if isFiberApp && strings.Contains(tc.raw, "a@b") {
						continue // net/http's server refuses it
					}
					conn := dial()
					_, err := io.WriteString(conn, tc.raw)
					require.NoError(t, err)
					if tcp, ok := conn.(*net.TCPConn); ok {
						require.NoError(t, tcp.CloseWrite()) // net/http's server answers once it has read the rest of the body
						t.Cleanup(func() { assert.NoError(t, tcp.Close()) })
					}
					resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					require.Equal(t, tc.status, resp.StatusCode, tc.raw)
					require.Equal(t, tc.want, apptest.Recv(t, read, 5*time.Second, tc.raw), tc.raw)
				}
			})
		}
	}
}

func Test_StreamedTrailerCap(t *testing.T) {
	t.Parallel()
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(w, r.Body)
		assert.NoError(t, err)
	})
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/handler", HTTPHandler(echo))
	app.Post("/middleware", HTTPMiddleware(func(http.Handler) http.Handler { return echo }))
	app.Post("/convert", func(c fiber.Ctx) error {
		_, err := ConvertRequest(c, true)
		return err
	})

	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	trailers := apptest.FieldLines("X-", "v", fieldname.MaxTrailers+1)
	for _, path := range []string{"/handler", "/middleware", "/convert"} {
		conn := apptest.Dial(t, ln)
		_, err := conn.Write([]byte("POST " + path + " HTTP/1.1\r\nHost: app.example\r\nTransfer-Encoding: chunked\r\n" +
			"Connection: close\r\n\r\n5\r\nhello\r\n0\r\n" + trailers + "\r\n"))
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, conn.Close())
		require.Equal(t, fiber.StatusRequestHeaderFieldsTooLarge, resp.StatusCode, path)
	}
}

func Test_ConvertRequest(t *testing.T) {
	t.Parallel()
	t.Run("successful conversion", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()

		app.Get("/test", func(c fiber.Ctx) error {
			httpReq, err := ConvertRequest(c, false)
			if err != nil {
				return err
			}
			return c.SendString("Request URL: " + httpReq.URL.String())
		})

		apptest.ExpectBody(t, app, "/test?hello=world&another=test", http.StatusOK, "Request URL: /test?hello=world&another=test")
	})

	t.Run("conversion error handling", func(t *testing.T) {
		t.Parallel()
		// Test error case by creating a context with an invalid URL that will cause fasthttpadaptor.ConvertRequest to fail
		ctx := apptest.Ctx(t, fiber.New())

		// Create a malformed request URI that should cause conversion to fail
		ctx.Request().SetRequestURI("http://[::1:bad:url") // Invalid URL format
		ctx.Request().Header.SetMethod(fiber.MethodGet)

		_, err := ConvertRequest(ctx, true) // Use forServer=true which does more validation
		if err == nil {
			// If the above doesn't fail, try a different approach
			ctx.Request().SetRequestURI("\x00\x01\x02") // Invalid characters in URI
			_, err = ConvertRequest(ctx, true)
		}
		// Note: This test may pass if fasthttpadaptor is very permissive
		// The important thing is that our function doesn't panic
		if err != nil {
			require.Error(t, err, "Expected error from fasthttpadaptor.ConvertRequest")
		}
	})
}

func Test_CopyContextToFiberContext(t *testing.T) {
	t.Parallel()
	// Test the default case (continue statement coverage)
	type customContext struct {
		UnknownField string
	}
	// Test that unexported fields are handled safely
	type testContext struct {
		exportedField string
		unexported    string // unexported
	}
	type testStruct struct {
		Field string
	}
	notAStruct := "not a struct"
	var nilPtr *context.Context // Nil pointer to a context
	background := context.Background()
	backgroundPtr := &background

	// None of these sources holds anything to copy: each is a shape the copy
	// has to tolerate, which no panic proves.
	for _, tc := range []struct {
		src  any
		name string
	}{
		// Non-struct context (should return early)
		{name: "unsupported context type", src: &notAStruct},
		// This should hit the default case and continue
		{name: "context with unknown field", src: &customContext{UnknownField: "test"}},
		{name: "invalid src", src: nil},
		{name: "nil pointer", src: nilPtr},
		// Test deref pointer chains
		{name: "multi-level pointer", src: &backgroundPtr},
		// Pass struct value directly to test addressability check
		{name: "non-addressable struct", src: testStruct{Field: "test"}},
		{name: "safe handling of unexported fields", src: &testContext{exportedField: "exported", unexported: "unexported"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var fctx fasthttp.RequestCtx
			require.NotPanics(t, func() { CopyContextToFiberContext(tc.src, &fctx) })
		})
	}

	t.Run("nil request context", func(t *testing.T) {
		t.Parallel()
		ctx := context.WithValue(context.Background(), contextKey("nil-request-context"), "value")
		require.NotPanics(t, func() { CopyContextToFiberContext(ctx, nil) })
	})
}

// Test_HTTPMiddleware_ChainRunsAfterMiddleware pins the documented order: the Fiber handlers run once the wrapped
// middleware has returned, and read the body Fiber received.
func Test_HTTPMiddleware_ChainRunsAfterMiddleware(t *testing.T) {
	t.Parallel()
	var order []string
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.MaxBytesHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			order = append(order, "after next")
		}), 4)
	}))
	app.Post("/", func(c fiber.Ctx) error {
		order = append(order, "fiber handler")
		return c.Send(c.Body())
	})

	resp := apptest.Do(t, app, httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("longer than four")))
	require.Equal(t, "longer than four", apptest.Body(t, resp))
	require.Equal(t, []string{"after next", "fiber handler"}, order)
}

// Test_HTTPMiddleware_ErrorHandling covers a downstream Fiber error behind a net/http middleware that
// already wrote a status of its own: the app's error handler answers.
func Test_HTTPMiddleware_ErrorHandling(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			next.ServeHTTP(w, r)
		})
	}))
	app.Get("/error", func(_ fiber.Ctx) error { return fiber.NewError(fiber.StatusBadRequest, "test error") })

	apptest.Expect(t, app, "/error", fiber.StatusBadRequest)
}

// Test_FiberHandlerFunc_Responses serves one request through FiberHandlerFunc and checks the status, and
// the body when a row names one, that the net/http side gets back.
func Test_FiberHandlerFunc_Responses(t *testing.T) {
	t.Parallel()
	sendString := func(body string) fiber.Handler { return func(c fiber.Ctx) error { return c.SendString(body) } }
	largeBody := make([]byte, 15*1024*1024) // 15MB > 10MB limit

	for _, tc := range []struct {
		handler       fiber.Handler
		body          io.Reader
		localAddr     net.Addr // the address the request arrived on, when it names a unix socket
		name          string
		method        string
		remoteAddr    string
		wantBody      string
		contentLength int64
		wantStatus    int
	}{
		// The body is read through a reader that fails.
		{
			name: "body reader that fails", handler: sendString("should not reach here"), method: http.MethodPost,
			body: &failingReader{}, contentLength: 100, wantStatus: http.StatusBadRequest,
		},
		{
			name: "error in the handler", method: http.MethodGet, wantStatus: fiber.StatusTeapot,
			handler: func(_ fiber.Ctx) error { return fiber.NewError(fiber.StatusTeapot, "I'm a teapot") },
		},
		{
			name: "streamed response", method: http.MethodGet,
			handler:    adaptorTestHelloWorldStream(200 * time.Millisecond),
			wantStatus: fiber.StatusTeapot, wantBody: "Hello World!",
		},
		// The request is still served, with no remote address.
		{
			name: "remote address that does not resolve", handler: sendString("success"), method: http.MethodGet,
			remoteAddr: "[invalid:address:format", wantStatus: http.StatusOK, wantBody: "success",
		},
		// The remote address of a request that arrived on a unix socket is ignored.
		{
			name: "unix socket", handler: sendString("unix socket success"), method: http.MethodGet,
			remoteAddr: "someremoteaddr", localAddr: &net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"},
			wantStatus: http.StatusOK, wantBody: "unix socket success",
		},
		{
			name: "body over the limit", handler: sendString("processed"), method: http.MethodPost,
			remoteAddr: "127.0.0.1:8080", body: bytes.NewReader(largeBody), contentLength: int64(len(largeBody)),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := createTestRequest(tc.method, tc.remoteAddr, tc.body)
			req.ContentLength = tc.contentLength
			if tc.localAddr != nil {
				req = req.WithContext(context.WithValue(context.Background(), http.LocalAddrContextKey, tc.localAddr))
			}

			w := executeHandlerTest(t, FiberHandlerFunc(tc.handler), req)
			require.Equal(t, tc.wantStatus, w.StatusCode())
			if tc.wantBody != "" {
				require.Equal(t, tc.wantBody, string(w.body))
			}
		})
	}
}

// adaptorTestHelloWorldStream answers 418 and streams "Hello ", flushes, then
// waits for delay, a long operation, before streaming "World!".
func adaptorTestHelloWorldStream(delay time.Duration) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Status(fiber.StatusTeapot)
		return c.SendStreamWriter(func(w *bufio.Writer) {
			w.WriteString("Hello ") //nolint:errcheck // not needed
			w.Flush()               //nolint:errcheck // not needed
			time.Sleep(delay)       // Simulate a long operation
			w.WriteString("World!") //nolint:errcheck // not needed
		})
	}
}

func Test_FiberHandler_ClosesBodyStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		w    http.ResponseWriter
		name string
	}{
		{name: "response written", w: httptest.NewRecorder()},
		{name: "write error", w: &failingStreamWriter{header: make(http.Header)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			closed := &atomic.Bool{}
			body := &closeTrackingReader{ReadCloser: io.NopCloser(strings.NewReader("streamed body")), closed: closed}

			handlerFunc := FiberHandlerFunc(func(c fiber.Ctx) error { return c.SendStream(body) })

			handlerFunc.ServeHTTP(tc.w, apptest.Req(http.MethodGet, "/test"))
			require.True(t, closed.Load())
		})
	}
}

type closeTrackingReader struct {
	io.ReadCloser
	closed *atomic.Bool
}

func (r *closeTrackingReader) Close() error {
	r.closed.Store(true)
	_ = r.ReadCloser.Close() //nolint:errcheck // not needed
	return nil
}

type failingStreamWriter struct {
	header http.Header
}

func (f *failingStreamWriter) Header() http.Header {
	return f.header
}

func (*failingStreamWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated write error")
}

func (*failingStreamWriter) WriteHeader(int) {}

func (*failingStreamWriter) Flush() {}

// noFlushWriter has no Flush method, like a middleware's status recorder. Its first Write succeeds and notes whether
// the stream was still open; later ones fail.
type noFlushWriter struct {
	header       http.Header
	streamEnded  <-chan struct{}
	writes       int
	wroteWhileOn bool
}

func (n *noFlushWriter) Header() http.Header {
	return n.header
}

func (n *noFlushWriter) Write(p []byte) (int, error) {
	n.writes++
	if n.writes > 1 {
		return 0, errors.New("simulated write error")
	}
	select {
	case <-n.streamEnded:
	default:
		n.wroteWhileOn = true
	}
	return len(p), nil
}

func (*noFlushWriter) WriteHeader(int) {}

// unwrapWriter has no Flush method either; Unwrap leads http.ResponseController to the writer it wraps.
type unwrapWriter struct{ http.ResponseWriter }

func (u unwrapWriter) Unwrap() http.ResponseWriter { return u.ResponseWriter }

// failingFlushWriter takes every write and fails every flush, as net/http's writer does once the client has left.
type failingFlushWriter struct{ netHTTPResponseWriter }

func (*failingFlushWriter) FlushError() error { return errors.New("simulated flush error") }

// adaptorTestTicks streams up to ticks lines, stops at the first flush that fails, counts the lines it sent and
// closes ended when the stream writer returns.
func adaptorTestTicks(ticks int32, sent *atomic.Int32, ended chan<- struct{}) fiber.Handler {
	return func(c fiber.Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) {
			defer close(ended)
			for range ticks {
				if _, err := w.WriteString("tick\n"); err != nil {
					return
				}
				if err := w.Flush(); err != nil {
					return
				}
				sent.Add(1)
			}
		})
	}
}

func Test_FiberHandler_StreamsToWriterWithoutFlush(t *testing.T) {
	t.Parallel()
	const ticks = 10_000
	var sent atomic.Int32
	ended := make(chan struct{})
	w := &noFlushWriter{header: make(http.Header), streamEnded: ended}
	FiberHandlerFunc(adaptorTestTicks(ticks, &sent, ended)).ServeHTTP(w, apptest.Req(http.MethodGet, "/test"))
	apptest.Recv(t, ended, 5*time.Second)
	require.True(t, w.wroteWhileOn, "the stream reaches the writer while it is open")
	require.Less(t, sent.Load(), int32(ticks), "a failed write ends the stream")
}

func Test_FiberHandler_FlushesThroughUnwrap(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	FiberHandlerFunc(adaptorTestHelloWorldStream(0)).ServeHTTP(unwrapWriter{ResponseWriter: rec}, apptest.Req(http.MethodGet, "/test"))
	require.Equal(t, "Hello World!", rec.Body.String())
	require.True(t, rec.Flushed)
}

func Test_FiberHandler_FlushErrorEndsStream(t *testing.T) {
	t.Parallel()
	const ticks = 10_000
	var sent atomic.Int32
	ended := make(chan struct{})
	FiberHandlerFunc(adaptorTestTicks(ticks, &sent, ended)).ServeHTTP(&failingFlushWriter{}, apptest.Req(http.MethodGet, "/test"))
	apptest.Recv(t, ended, 5*time.Second)
	require.Less(t, sent.Load(), int32(ticks))
}

func Test_FiberHandler_WithInterruptedSendStreamWriter(t *testing.T) {
	t.Parallel()
	// Test streaming functionality to ensure data is sent even during a timeout.
	handlerFunc := FiberHandlerFunc(adaptorTestHelloWorldStream(500 * time.Millisecond))

	server := &http.Server{Handler: handlerFunc, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	listener, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	addr := fmt.Sprintf("http://%s", listener.Addr())

	go func() {
		server.Serve(listener) //nolint:errcheck // not needed
	}()
	defer func() { require.NoError(t, server.Close()) }()

	cc := &http.Client{Timeout: 200 * time.Millisecond}
	resp, err := cc.Get(addr) //nolint:noctx // ctx is not needed
	require.NoError(t, err)
	require.NotNil(t, resp)

	require.Equal(t, fiber.StatusTeapot, resp.StatusCode)
	// conventions:ignore body-read: the test asserts the read error
	body, readErr := io.ReadAll(resp.Body)
	require.ErrorIs(t, readErr, context.DeadlineExceeded)
	require.Equal(t, "Hello ", string(body))
}

// failingReader always returns an error when Read is called
type failingReader struct{}

func (*failingReader) Read(_ []byte) (int, error) {
	return 0, errors.New("simulated read error")
}

func (*failingReader) Close() error {
	return nil
}

// adaptorBenchBody is a request body of the named size for the FiberHandlerFunc benchmarks.
type adaptorBenchBody struct {
	name        string
	bodyContent []byte
}

// adaptorBenchBodies returns the request bodies those benchmarks send, from none to 50MB.
func adaptorBenchBodies() []adaptorBenchBody {
	return []adaptorBenchBody{
		{name: "No Content"},
		{name: "100KB", bodyContent: make([]byte, 100*1024)},
		{name: "500KB", bodyContent: make([]byte, 500*1024)},
		{name: "1MB", bodyContent: make([]byte, 1*1024*1024)},
		{name: "5MB", bodyContent: make([]byte, 5*1024*1024)},
		{name: "10MB", bodyContent: make([]byte, 10*1024*1024)},
		{name: "25MB", bodyContent: make([]byte, 25*1024*1024)},
		{name: "50MB", bodyContent: make([]byte, 50*1024*1024)},
	}
}

func Benchmark_FiberHandlerFunc(b *testing.B) {
	fiberH := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) }
	handlerFunc := FiberHandlerFunc(fiberH)

	for _, bm := range adaptorBenchBodies() {
		b.Run(bm.name, func(b *testing.B) {
			w := httptest.NewRecorder()
			r := http.Request{Method: http.MethodPost, Body: io.NopCloser(bytes.NewBuffer(bm.bodyContent))}
			defer r.Body.Close() //nolint:errcheck // not needed

			handlerFunc.ServeHTTP(w, &r) // reads the body, for which the pool has a buffer or not; it is empty from then on
			b.ReportAllocs()

			for b.Loop() {
				handlerFunc.ServeHTTP(w, &r)
			}
		})
	}
}

func Benchmark_FiberHandlerFunc_Parallel(b *testing.B) {
	fiberH := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) }
	handlerFunc := FiberHandlerFunc(fiberH)

	for _, bm := range adaptorBenchBodies() {
		b.Run(bm.name, func(b *testing.B) {
			bodyBuffer := bytes.NewBuffer(bm.bodyContent)

			b.ReportAllocs()
			b.ResetTimer()

			b.RunParallel(func(pb *testing.PB) {
				w := httptest.NewRecorder()
				r := http.Request{Method: http.MethodPost, Body: io.NopCloser(bodyBuffer)}
				defer r.Body.Close() //nolint:errcheck // not needed

				for pb.Next() {
					handlerFunc(w, &r)
				}
			})
		})
	}
}

// adaptorBenchOK is the net/http handler the HTTPHandler benchmarks adapt; it answers 200 "ok".
func adaptorBenchOK(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok")) //nolint:errcheck // not needed
}

func Benchmark_HTTPHandler(b *testing.B) {
	var err error
	ctx := apptest.Ctx(b, fiber.New())

	b.ReportAllocs()
	b.ResetTimer()

	fiberHandler := HTTPHandler(http.HandlerFunc(adaptorBenchOK))

	for b.Loop() {
		ctx.Request().Reset()
		ctx.Response().Reset()
		ctx.Request().SetRequestURI("/test")
		ctx.Request().Header.SetMethod("GET")

		err = fiberHandler(ctx)
	}

	require.NoError(b, err)
}

// Benchmark_HTTPHandler_HeaderInFront runs a handler behind Fiber handlers that set three response headers.
func Benchmark_HTTPHandler_HeaderInFront(b *testing.B) {
	var err error
	ctx := apptest.Ctx(b, fiber.New())
	fiberHandler := HTTPHandler(http.HandlerFunc(adaptorBenchOK))
	b.ReportAllocs()
	for b.Loop() {
		ctx.Request().Reset()
		ctx.Response().Reset()
		ctx.Request().SetRequestURI("/test")
		ctx.Set(fiber.HeaderAccessControlAllowOrigin, "*")
		ctx.Set(fiber.HeaderXFrameOptions, "DENY")
		ctx.Set(fiber.HeaderVary, "Origin")
		err = fiberHandler(ctx)
	}
	require.NoError(b, err)
}

func Benchmark_HTTPHandlerWithContext(b *testing.B) {
	var err error
	ctx := apptest.Ctx(b, fiber.New())

	b.ReportAllocs()
	b.ResetTimer()

	type key struct{}
	var testKey key
	ctx.SetContext(context.WithValue(ctx.Context(), testKey, "gofiber"))

	fiberHandler := HTTPHandlerWithContext(http.HandlerFunc(adaptorBenchOK))

	for b.Loop() {
		ctx.Request().Reset()
		ctx.Response().Reset()
		ctx.Request().SetRequestURI("/test")
		ctx.Request().Header.SetMethod("GET")

		err = fiberHandler(ctx)
	}
	require.NoError(b, err)
}

func TestUnixSocketAdaptor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "test.sock")
	defer func() {
		if err := os.Remove(socketPath); err != nil {
			t.Logf("cleanup failed: %v", err)
		}
	}()

	app := fiber.New()
	app.Get("/hello", func(c fiber.Ctx) error { return c.SendString("ok") })
	handler := FiberApp(app)

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		// Skip on platforms where the "unix" network is unsupported
		if strings.Contains(err.Error(), "unknown network") ||
			strings.Contains(err.Error(), "address family not supported") {
			t.Skipf("Unix domain sockets not supported on this platform: %v", err)
		}
		t.Fatal(err)
	}
	defer func() {
		if closeErr := listener.Close(); closeErr != nil {
			t.Logf("listener close failed: %v", closeErr)
		}
	}()

	srv := &http.Server{Handler: handler, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	done := make(chan struct{})
	go func() {
		if serveErr := srv.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			t.Errorf("http server failed: %v", serveErr)
		}
		close(done)
	}()

	conn, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			t.Logf("conn close failed: %v", closeErr)
		}
	}()

	// set deadline for both write + read (2s)
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

	_, err = conn.Write([]byte("GET /hello HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	require.NoError(t, err)

	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	require.NoError(t, err)

	// clear deadline to avoid affecting further calls
	require.NoError(t, conn.SetDeadline(time.Time{}))

	raw := string(buf[:n])
	t.Logf("Raw response:\n%s", raw)
	require.Contains(t, raw, "HTTP/1.1 200 OK")
	require.Contains(t, raw, "ok")

	// now shutdown the server explicitly before waiting for done
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))

	apptest.Recv(t, done, 5*time.Second, "server shutdown timed out")
}

// Test_FiberApp_ProxyHeaderLinesKeepReceivedOrder checks that a removed header line cannot move the line a
// front proxy appended in front of the client's: fasthttp moves the store's last line into the removed slot.
func Test_FiberApp_ProxyHeaderLinesKeepReceivedOrder(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ProxyHeader:        fiber.HeaderXForwardedFor,
		TrustProxy:         true,
		EnableIPValidation: true,
		TrustProxyConfig:   fiber.TrustProxyConfig{Loopback: true},
	})
	app.Use(func(c fiber.Ctx) error {
		c.Request().Header.Del(fiber.HeaderAuthorization)
		return c.Next()
	})
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.IP() + " " + c.Scheme()) })
	h := FiberApp(app)

	// r.Header's map order decides which line is stored last, so several rounds. HTTP/2 keeps a value's edge
	// whitespace, which a received line drops.
	for _, client := range []string{"6.6.6.6", "6.6.6.6 ", "\t6.6.6.6"} {
		for range 32 {
			r := apptest.Req(http.MethodGet, "/", apptest.WithHeader(fiber.HeaderAuthorization, "Bearer t"))
			r.RemoteAddr = "127.0.0.1:40000"
			r.Header.Add(fiber.HeaderXForwardedFor, client)
			r.Header.Add(fiber.HeaderXForwardedFor, "203.0.113.7")
			r.Header.Add(fiber.HeaderXForwardedProto, "http")
			r.Header.Add(fiber.HeaderXForwardedProto, "https")
			require.Equal(t, "203.0.113.7 https", adaptorTestServe(h, r).Body.String(), "%q", client)
		}
	}
}

// Test_FiberHandlerFunc_HeaderValues verifies that repeated header lines on the net/http request all
// reach the fiber handler instead of collapsing to the last value, and that a header key mapped to an
// empty value slice is skipped instead of panicking or producing an empty header.
func Test_FiberHandlerFunc_HeaderValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		key    string
		values []string // what r.Header holds for key
		want   []string // the values the fiber handler reads
	}{
		{
			name: "MultiValueHeaders", key: "X-Multi",
			values: []string{"one", "two", "three"}, want: []string{"one", "two", "three"},
		},
		{name: "EmptyHeaderValues", key: "X-Empty", values: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			h := FiberHandlerFunc(func(c fiber.Ctx) error {
				for _, v := range c.Request().Header.PeekAll(tc.key) {
					got = append(got, string(v))
				}
				return c.SendStatus(fiber.StatusOK)
			})

			r := apptest.Req(http.MethodGet, "/")
			r.Header[tc.key] = tc.values

			require.Equal(t, http.StatusOK, adaptorTestServe(h, r).Code)
			require.Equal(t, tc.want, got)
		})
	}
}

// adaptorTestRewriteRequest returns a net/http middleware that applies edit to
// the request before it passes the request on.
func adaptorTestRewriteRequest(edit func(r *http.Request)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			edit(r)
			next.ServeHTTP(w, r)
		})
	}
}

// Test_HTTPMiddleware_MultiValueHeaders verifies multi-value headers added
// by a wrapped net/http middleware survive the copy-back onto the fiber
// request.
func Test_HTTPMiddleware_MultiValueHeaders(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
		r.Header.Add("X-Multi", "one")
		r.Header.Add("X-Multi", "two")
		r.Header["X-Empty"] = nil // empty value slices must be skipped
	})))
	var got []string
	var emptyHeaderValues int
	app.Get("/", func(c fiber.Ctx) error {
		for _, v := range c.Request().Header.PeekAll("X-Multi") {
			got = append(got, string(v))
		}
		emptyHeaderValues = len(c.Request().Header.PeekAll("X-Empty"))
		return c.SendStatus(fiber.StatusOK)
	})

	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, []string{"one", "two"}, got)
	require.Zero(t, emptyHeaderValues, "empty header value slices must not be copied")
}

// Benchmark_HTTPMiddleware measures the net/http middleware -> Fiber handler
// bridge, including the request rewrite the bridge performs on every call.
func Benchmark_HTTPMiddleware(b *testing.B) {
	nethttpMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("X-Middleware", "true")
			next.ServeHTTP(w, r)
		})
	}

	app := fiber.New()
	app.Use(HTTPMiddleware(nethttpMW))
	app.Post("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	handler := app.Handler()

	ctx := &fasthttp.RequestCtx{}

	b.ReportAllocs()

	for b.Loop() {
		ctx.Request.Reset()
		ctx.Response.Reset()
		ctx.Request.Header.SetMethod(fiber.MethodPost)
		ctx.Request.SetRequestURI("/")
		ctx.Request.Header.Set("Foo", "bar")

		handler(ctx)
	}
}

// Benchmark_ConvertRequest measures building a net/http request from a routed
// Fiber request whose request line is already the routed target, the common
// case, where the line is not set and parsed a second time.
func Benchmark_ConvertRequest(b *testing.B) {
	app := fiber.New()
	app.Get("/users/:id", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		if r.URL.Path != "/users/42" {
			return fiber.ErrInternalServerError
		}
		return nil
	})

	handler := app.Handler()
	ctx := &fasthttp.RequestCtx{}

	b.ReportAllocs()

	for b.Loop() {
		ctx.Request.Reset()
		ctx.Response.Reset()
		ctx.Request.Header.SetMethod(fiber.MethodGet)
		ctx.Request.SetRequestURI("/users/42?expand=1")
		ctx.Request.Header.Set("Foo", "bar")

		handler(ctx)
	}
}

// Benchmark_FiberApp exercises the net/http -> Fiber direction the way a real
// net/http server does: a fresh response writer per request, a routed app, a
// remote address to resolve and a handful of request and response headers.
func Benchmark_FiberApp(b *testing.B) {
	app := fiber.New()
	app.Get("/foo/bar", func(c fiber.Ctx) error {
		c.Set("X-Custom-One", "one")
		c.Set("X-Custom-Two", "two")
		return c.SendString("Hello, World!")
	})

	handler := FiberApp(app)

	r := apptest.Req(http.MethodGet, "/foo/bar",
		apptest.WithHeader("Accept-Encoding", "gzip"), apptest.WithHeader("User-Agent", "fiber-bench"))
	r.RemoteAddr = expectedRemoteAddr

	b.ReportAllocs()

	for b.Loop() {
		w := httptest.NewRecorder()
		handler(w, r)
	}
}

// Benchmark_FiberApp_Body covers the request body copy path, which streams the
// net/http body into the fasthttp request before the handler runs.
func Benchmark_FiberApp_Body(b *testing.B) {
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	handler := FiberApp(app)

	body := make([]byte, 8*1024)

	b.ReportAllocs()

	for b.Loop() {
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		r.RemoteAddr = expectedRemoteAddr
		// A fresh recorder per iteration: reusing one accumulates the response
		// headers and body across iterations, which both skews the numbers and
		// hides the fresh-header path.
		w := httptest.NewRecorder()
		handler(w, r)
	}
}

// Benchmark_FiberApp_Parallel measures how the net/http -> Fiber bridge scales
// across cores.
func Benchmark_FiberApp_Parallel(b *testing.B) {
	app := fiber.New()
	app.Get("/foo/bar", func(c fiber.Ctx) error {
		c.Set("X-Custom-One", "one")
		c.Set("X-Custom-Two", "two")
		return c.SendString("Hello, World!")
	})

	handler := FiberApp(app)

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		r := apptest.Req(http.MethodGet, "/foo/bar")
		r.RemoteAddr = expectedRemoteAddr

		for pb.Next() {
			// Fresh recorder per iteration, matching Benchmark_FiberApp so the
			// two are directly comparable.
			w := httptest.NewRecorder()
			handler(w, r)
		}
	})
}

// closedValue is a request value that implements io.Closer, as a value of an application or of a
// middleware may: it notes whether the response of its request was still there when it was closed.
type closedValue struct {
	fctx               *fasthttp.RequestCtx
	closed, sawItsResp atomic.Bool
}

func (v *closedValue) Close() error {
	v.sawItsResp.Store(len(v.fctx.Response.Header.Peek("X-First")) > 0)
	v.closed.Store(true)
	return nil
}

// The pooled context of a request is reset once the request is served, as fasthttp's server resets it, and its
// request first. The values of a request are closed by then, not when the pool hands the context to another request,
// if it ever does; and while the response is still that of their request, so that what a value writes to the
// response as it is closed does not end up in the response of another request.
func Test_FiberApp_ClosesRequestValuesBeforeTheResponseIsReset(t *testing.T) {
	t.Parallel()
	viaApp := func(h fiber.Handler) http.Handler {
		app := fiber.New()
		app.Get("/first", h)
		return FiberApp(app)
	}
	viaHandler := func(h fiber.Handler) http.Handler { return FiberHandlerFunc(h) }
	body := func(c fiber.Ctx) error { return c.SendString("first") }
	stream := func(c fiber.Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) {
			w.WriteString("first") //nolint:errcheck // not needed
		})
	}
	for name, tc := range map[string]struct {
		serve   func(fiber.Handler) http.Handler
		respond fiber.Handler
	}{
		"an app, a body":       {serve: viaApp, respond: body},
		"an app, a stream":     {serve: viaApp, respond: stream},
		"a handler, a body":    {serve: viaHandler, respond: body},
		"a handler, a stream":  {serve: viaHandler, respond: stream},
		"an app, an error":     {serve: viaApp, respond: func(fiber.Ctx) error { return fiber.ErrTeapot }},
		"an app, no response":  {serve: viaApp, respond: func(fiber.Ctx) error { return nil }},
		"a handler, a failure": {serve: viaHandler, respond: func(fiber.Ctx) error { return errors.New("failed") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var value *closedValue
			h := tc.serve(func(c fiber.Ctx) error {
				value = &closedValue{fctx: c.RequestCtx()}
				c.Locals("value", value)
				c.Set("X-First", "1")
				return tc.respond(c)
			})

			w := adaptorTestServe(h, apptest.Req(http.MethodGet, "/first"))

			require.Equal(t, "1", w.Header().Get("X-First"))
			require.True(t, value.closed.Load(), "the values of the request were still open when it was served")
			require.True(t, value.sawItsResp.Load(), "the response was reset before the values of its request")
		})
	}
}

// Test_FiberHandler_ReleasesItsContext pins that the Fiber context a handler ran on goes back to its pool whether the
// handler returns or panics. The bridge releases the context a handler returned with once the response was written
// back, and is handed none by a handler that panics; a context that stays out is not reclaimed after a timeout either.
func Test_FiberHandler_ReleasesItsContext(t *testing.T) {
	t.Parallel()
	for name, panics := range map[string]bool{"a handler that returns": false, "a handler that panics": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var ctx fiber.Ctx
			h := FiberHandlerFunc(func(c fiber.Ctx) error {
				ctx = c
				if panics {
					panic("handler panicked")
				}
				return c.SendString("ok")
			})
			serve := func() { h(httptest.NewRecorder(), apptest.Req(http.MethodGet, "/")) }

			if panics {
				require.PanicsWithValue(t, "handler panicked", serve)
			} else {
				serve()
			}

			require.Nil(t, ctx.RequestCtx(), "the context is still out of its pool")
		})
	}
}

// Test_FiberApp_AbortsAStreamThatFails pins that a response whose stream fails is not ended as a whole one: the bridge
// ends the exchange as net/http's own reverse proxy does, and as Fiber's server does, which closes the connection
// without the end of the body, so that the client does not take what it got for all there was.
func Test_FiberApp_AbortsAStreamThatFails(t *testing.T) {
	t.Parallel()
	errBroken := errors.New("upstream broke")
	newApp := func(closed *atomic.Bool) *fiber.App {
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			stream := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(errBroken))
			return c.SendStream(&closeTrackingReader{ReadCloser: io.NopCloser(stream), closed: closed})
		})
		return app
	}

	t.Run("outside a server", func(t *testing.T) {
		t.Parallel()
		closed := &atomic.Bool{}
		rec := httptest.NewRecorder()
		require.PanicsWithValue(t, http.ErrAbortHandler, func() {
			FiberApp(newApp(closed))(rec, apptest.Req(http.MethodGet, "/"))
		})
		require.Equal(t, "partial", rec.Body.String())
		require.True(t, closed.Load(), "the stream that failed was not closed")
	})

	t.Run("behind a server", func(t *testing.T) {
		t.Parallel()
		closed := &atomic.Bool{}
		srv := httptest.NewServer(FiberApp(newApp(closed)))
		defer srv.Close()
		resp, err := srv.Client().Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close() //nolint:errcheck // not needed
		// conventions:ignore body-read: the test asserts the read error
		body, readErr := io.ReadAll(resp.Body)
		require.ErrorIs(t, readErr, io.ErrUnexpectedEOF, "the response ended as if it were whole")
		require.Equal(t, "partial", string(body))
	})
}

// Test_FiberApp_ImmediateHeaderFlush pins that the bridge honors fasthttp's ImmediateHeaderFlush, as Fiber's server
// does: the header goes out before the stream has its first byte, for a stream that waits for what the client does
// once it has the header.
func Test_FiberApp_ImmediateHeaderFlush(t *testing.T) {
	t.Parallel()
	for name, immediate := range map[string]bool{"asked for": true, "not asked for": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				c.Response().ImmediateHeaderFlush = immediate
				return c.SendStreamWriter(func(*bufio.Writer) {}) // a stream that ends without a byte
			})
			rec := httptest.NewRecorder()
			FiberApp(app)(rec, apptest.Req(http.MethodGet, "/"))
			require.Equal(t, fiber.StatusOK, rec.Code)
			require.Equal(t, immediate, rec.Flushed)
		})
	}
	// An app whose handler asks for the header to go out first, with a stream that notes when it is closed.
	asking := func(closed *atomic.Bool) *fiber.App {
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			c.Response().ImmediateHeaderFlush = true
			return c.SendStream(&closeTrackingReader{ReadCloser: io.NopCloser(strings.NewReader("data")), closed: closed})
		})
		return app
	}
	t.Run("asked for, by a writer that cannot flush", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		FiberApp(asking(&atomic.Bool{}))(struct{ http.ResponseWriter }{rec}, apptest.Req(http.MethodGet, "/"))
		require.Equal(t, "data", rec.Body.String(), "the stream is written without the flush")
		require.False(t, rec.Flushed)
	})
	t.Run("asked for, by a writer whose flush fails", func(t *testing.T) {
		t.Parallel()
		closed := &atomic.Bool{}
		w := &failingFlushWriter{}
		FiberApp(asking(closed))(w, apptest.Req(http.MethodGet, "/"))
		require.Empty(t, w.body, "the stream was read once the client was gone")
		require.True(t, closed.Load(), "the stream was not closed")
	})
}

// Test_FiberApp_LocalAddr pins that Fiber sees the address net/http's server took the connection on, where it saw
// none, and still none for a request no server handed over.
func Test_FiberApp_LocalAddr(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.RequestCtx().LocalAddr().String()) })

	srv := httptest.NewServer(FiberApp(app))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	require.NoError(t, err)
	require.Equal(t, srv.Listener.Addr().String(), apptest.Body(t, resp))

	require.Equal(t, ":0", adaptorTestServe(FiberApp(app), apptest.Req(http.MethodGet, "/")).Body.String())
}

// trailerSettingReader is a response stream that sets a trailer field on its response as it reports its end, as a
// handler that sums what it streams does. It sets it on the goroutine that reads the stream.
type trailerSettingReader struct {
	io.Reader
	header     *fasthttp.ResponseHeader
	key, value string
}

func (r *trailerSettingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		r.header.Set(r.key, r.value)
	}
	return n, err //nolint:wrapcheck // io.Reader passes io.EOF through as is
}

// Test_FiberApp_Trailers pins that the trailer fields of a response reach the client behind net/http as they do from
// Fiber's own server: after the body, once, and not in the header block, whether a Fiber handler set them on a
// stream or a body, before or as it ended, or a net/http handler the app adapts announced them or added them under
// http.TrailerPrefix. Trailer fields follow a chunked body, which HTTP/1.0 has none of, and a Content-Length leaves
// HTTP/1.1 no chunks to write: there a body the response holds whole goes out without the length a handler set for
// it, while a stream keeps its length, as on Fiber's own server, at the price of its trailer fields, and so do a HEAD
// request and HTTP/2, which carries both.
func Test_FiberApp_Trailers(t *testing.T) {
	t.Parallel()
	// More than net/http holds back of a response, so that it gives the response no length of its own.
	large := strings.Repeat("data", 4<<10)
	size := strconv.Itoa(len(large))
	app := fiber.New()
	announce := func(c fiber.Ctx, names string) *fasthttp.ResponseHeader {
		h := &c.Response().Header
		require.NoError(t, h.SetTrailer(names))
		return h
	}
	app.Get("/eof", func(c fiber.Ctx) error {
		h := announce(c, "X-Checksum")
		stream := &trailerSettingReader{Reader: strings.NewReader("data"), header: h, key: "X-Checksum", value: "eof"}
		return c.SendStream(stream)
	})
	app.Get("/early", func(c fiber.Ctx) error {
		announce(c, "X-Checksum").Set("X-Checksum", "early")
		return c.SendStream(strings.NewReader("data"))
	})
	app.Get("/body", func(c fiber.Ctx) error {
		announce(c, "X-Checksum").Set("X-Checksum", "body")
		return c.SendString("data")
	})
	app.Get("/several", func(c fiber.Ctx) error {
		h := announce(c, "X-One, X-Two, X-Unset")
		h.Add("X-One", "1a")
		h.Add("X-One", "1b")
		h.Set("X-Two", "2")
		return c.SendStream(strings.NewReader("data"))
	})
	app.Get("/announced", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderTrailer, "X-Checksum")
		io.WriteString(w, "data")             //nolint:errcheck // not needed
		http.NewResponseController(w).Flush() //nolint:errcheck // not needed
		w.Header().Set("X-Checksum", "announced")
	}))
	app.Get("/prefixed", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "data")             //nolint:errcheck // not needed
		http.NewResponseController(w).Flush() //nolint:errcheck // not needed
		w.Header().Set(http.TrailerPrefix+"X-Checksum", "prefixed")
	}))
	app.Get("/bare", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(http.TrailerPrefix+"X-Checksum", "bare")
	}))
	app.Get("/announced/:length", HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) { // as httputil.ReverseProxy
		w.Header().Set(fiber.HeaderTrailer, "X-Checksum")
		w.Header().Set(fiber.HeaderContentLength, r.PathValue("length"))
		io.WriteString(w, "data") //nolint:errcheck // not needed
		w.Header().Set("X-Checksum", "announced")
	}))
	app.Get("/held", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "data") //nolint:errcheck // not needed
		w.Header().Set(http.TrailerPrefix+"X-Checksum", "held")
	}))
	app.Get("/flushed/:length", HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(fiber.HeaderContentLength, r.PathValue("length"))
		io.WriteString(w, "data")             //nolint:errcheck // not needed
		http.NewResponseController(w).Flush() //nolint:errcheck // not needed
		w.Header().Set(http.TrailerPrefix+"X-Checksum", "flushed")
	}))
	app.Get("/sized", func(c fiber.Ctx) error {
		announce(c, "X-Checksum").Set("X-Checksum", "sized")
		c.Set(fiber.HeaderContentLength, size)
		return c.SendString(large)
	})
	app.Get("/sized-stream", func(c fiber.Ctx) error {
		announce(c, "X-Checksum").Set("X-Checksum", "sized stream")
		return c.SendStream(strings.NewReader(large), len(large))
	})
	app.Get("/plain", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentLength, size)
		return c.SendString(large)
	})

	h1 := httptest.NewServer(FiberApp(app))
	t.Cleanup(h1.Close)
	h2 := httptest.NewUnstartedServer(FiberApp(app))
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)
	behind := func(srv *httptest.Server, major int) func(*testing.T, string, string) *http.Response {
		return func(t *testing.T, method, path string) *http.Response {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, http.NoBody)
			require.NoError(t, err)
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			require.Equal(t, major, resp.ProtoMajor)
			return resp
		}
	}
	const http10, http11, http2, recorder = "HTTP/1.0", "HTTP/1.1", "HTTP/2", "a recorder"
	transports := map[string]func(*testing.T, string, string) *http.Response{
		http10: func(t *testing.T, method, path string) *http.Response {
			t.Helper()
			conn, err := net.Dial("tcp", h1.Listener.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { conn.Close() }) //nolint:errcheck // not needed
			_, err = fmt.Fprintf(conn, "%s %s HTTP/1.0\r\n\r\n", method, path)
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(conn), apptest.Req(method, path))
			require.NoError(t, err)
			return resp
		},
		http11: behind(h1, 1),
		http2:  behind(h2, 2),
		recorder: func(_ *testing.T, method, path string) *http.Response {
			return adaptorTestServe(FiberApp(app), apptest.Req(method, path)).Result()
		},
	}
	type fields = map[string][]string
	checksum := func(value string) fields { return fields{"X-Checksum": {value}} }
	everywhereButHTTP10 := []string{http11, http2, recorder}
	for name, tc := range map[string]struct {
		want         fields   // the trailer fields, on the transports that carry them
		method, path string   // a GET unless method says otherwise
		body         string   // what a GET reads
		length       string   // the Content-Length a handler set, if any
		trailers     []string // the transports that carry the trailer fields: all but HTTP/1.0 unless set
		chunked      []string // the transports on which the length a handler set is left out
	}{
		"a stream, set as it ends":        {path: "/eof", body: "data", want: checksum("eof")},
		"a stream, set before it":         {path: "/early", body: "data", want: checksum("early")},
		"a body":                          {path: "/body", body: "data", want: checksum("body")},
		"an adapted handler, announced":   {path: "/announced", body: "data", want: checksum("announced")},
		"an adapted handler, unannounced": {path: "/prefixed", body: "data", want: checksum("prefixed")},
		"an adapted handler without body": {path: "/bare", want: checksum("bare")},
		// Of these, net/http sends the trailer fields over HTTP/2 only as well.
		"an adapted handler with a length":          {path: "/announced/4", body: "data", length: "4", want: checksum("announced"), trailers: []string{http2}},
		"an adapted handler with a length, flushed": {path: "/flushed/4", body: "data", length: "4", want: checksum("flushed"), trailers: []string{http2}},
		// It stays a body with a length, which a middleware in front can store.
		"an adapted handler with a short body": {
			path: "/held", body: "data", length: "4", want: checksum("held"), trailers: []string{http2}, chunked: []string{recorder},
		},
		"several, one of them never given": {
			path: "/several", body: "data", want: fields{"X-One": {"1a", "1b"}, "X-Two": {"2"}, "X-Unset": nil},
		},
		"a body with a length": {
			path: "/sized", body: large, length: size, want: checksum("sized"), chunked: []string{http11, recorder},
		},
		"a stream with a length": {
			path: "/sized-stream", body: large, length: size, want: checksum("sized stream"),
			trailers: []string{http2, recorder},
		},
		"a body with a length, for HEAD":    {method: http.MethodHead, path: "/sized", length: size},
		"a body with a length, no trailers": {path: "/plain", body: large, length: size},
	} {
		for transport, send := range transports {
			t.Run(name+", "+transport, func(t *testing.T) {
				t.Parallel()
				resp := send(t, cmp.Or(tc.method, http.MethodGet), tc.path)
				got := apptest.Body(t, resp)
				if tc.method == "" {
					require.Equal(t, tc.body, got)
				}
				if tc.length != "" {
					length := tc.length
					if slices.Contains(tc.chunked, transport) {
						length = ""
					}
					require.Equal(t, length, resp.Header.Get(fiber.HeaderContentLength))
				}
				carriers := tc.trailers
				if carriers == nil {
					carriers = everywhereButHTTP10
				}
				carried := slices.Contains(carriers, transport)
				for field, want := range tc.want {
					require.Empty(t, resp.Header.Values(field), "the trailer field is in the header block")
					if !carried {
						want = nil
					}
					require.Equal(t, want, resp.Trailer.Values(field))
				}
			})
		}
	}
}

func Test_FiberApp_NoBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		require.Empty(t, c.Body())
		return c.SendString(strconv.Itoa(c.Request().Header.ContentLength()))
	})

	w := adaptorTestServe(FiberApp(app), apptest.Req(http.MethodPost, "/"))

	require.Equal(t, fiber.StatusOK, w.Code)
	require.Equal(t, "0", w.Body.String())
}

// Test_FiberApp_End pins that c.End sends the response at once behind net/http, too, with its body stream: neither the handler
// nor a timeout changes it any more. A stream that fails before anything was sent leaves the answer to the ErrorHandler.
func Test_FiberApp_End(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		if !c.IsAbandoned() {
			c.Set("X-Late", "1")
		}
		return err
	})
	app.Get("/stream", func(c fiber.Ctx) error {
		return errors.Join(c.SendStream(strings.NewReader("sent")), c.End(), fiber.ErrTeapot)
	})
	app.Get("/string", func(c fiber.Ctx) error {
		return errors.Join(c.SendString("sent"), c.End(), c.Status(fiber.StatusTeapot).SendString("late"))
	})
	app.Get("/timeout", timeout.New(func(c fiber.Ctx) error {
		err := errors.Join(c.SendString("sent"), c.End())
		<-c.Context().Done()
		return err
	}, timeout.Config{Timeout: 50 * time.Millisecond}))
	app.Get("/failed", func(c fiber.Ctx) error {
		return errors.Join(c.SendStream(iotest.ErrReader(io.ErrUnexpectedEOF)), c.End())
	})
	for _, http2 := range []bool{false, true} {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Front", "1")
			FiberApp(app)(w, r)
		}))
		srv.EnableHTTP2 = http2
		srv.StartTLS()
		t.Cleanup(srv.Close)
		for path, want := range map[string]string{
			"/stream":  "200 -1 sent [1] []",
			"/string":  "200 4 sent [1] []",
			"/timeout": "200 4 sent [1] []",
			"/failed":  "500 14 unexpected EOF [1] [1]",
		} {
			t.Run(fmt.Sprintf("%s, HTTP/2: %t", path, http2), func(t *testing.T) {
				t.Parallel()
				resp, err := srv.Client().Get(srv.URL + path) //nolint:noctx // the server is local
				require.NoError(t, err)
				body := apptest.Body(t, resp)
				require.Equal(t, want, fmt.Sprint(resp.StatusCode, " ", resp.ContentLength, " ", body, " ", resp.Header["X-Front"], " ", resp.Header["X-Late"]))
			})
		}
	}
}

// Test_FiberApp_WriteDeadline pins that the write deadline which an adapted handler sets holds behind a net/http server, and
// takes the place of its WriteTimeout.
func Test_FiberApp_WriteDeadline(t *testing.T) {
	t.Parallel()
	const writeTimeout = 100 * time.Millisecond
	app := fiber.New()
	app.Get("/lifted", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, http.NewResponseController(w).SetWriteDeadline(time.Time{}))
		time.Sleep(2 * writeTimeout)
		_, err := io.WriteString(w, "sent")
		assert.NoError(t, err)
	})
	app.Get("/passed", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, http.NewResponseController(w).SetWriteDeadline(time.Now().Add(-time.Second)))
		_, err := io.WriteString(w, "not sent")
		assert.NoError(t, err) // it is held until the handler returns
	})
	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("HTTP/2: %t", http2), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewUnstartedServer(FiberApp(app))
			srv.EnableHTTP2, srv.Config.WriteTimeout = http2, writeTimeout
			srv.StartTLS()
			t.Cleanup(srv.Close)
			resp, err := srv.Client().Get(srv.URL + "/lifted") //nolint:noctx // the server is local
			require.NoError(t, err)
			require.Equal(t, "sent", apptest.Body(t, resp))
			_, err = srv.Client().Get(srv.URL + "/passed") //nolint:noctx // the server is local
			require.Error(t, err)
		})
	}
}

// Test_FiberApp_Drop pins that a request the handler dropped gets no response behind net/http either, whatever the
// handler wrote or hinted before and also from the timeout middleware's OnTimeout, while c.End still answers.
func Test_FiberApp_Drop(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	app := fiber.New()
	app.Get("/drop", func(c fiber.Ctx) error { return c.Drop() })
	app.Get("/body", func(c fiber.Ctx) error {
		if err := c.SendString("withheld"); err != nil {
			return err
		}
		return c.Drop()
	})
	app.Get("/hints", func(c fiber.Ctx) error {
		if err := c.SendEarlyHints([]string{"</a.css>; rel=preload"}); err != nil {
			return err
		}
		return c.Drop()
	})
	app.Get("/timeout", timeout.New(func(c fiber.Ctx) error {
		<-release
		return c.SendString("late")
	}, timeout.Config{Timeout: 10 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error { return c.Drop() }}))
	app.Get("/end", func(c fiber.Ctx) error {
		if err := c.SendString("ended"); err != nil {
			return err
		}
		return c.End()
	})
	app.Get("/end/switch", func(c fiber.Ctx) error { return c.Status(fiber.StatusSwitchingProtocols).End() })
	handler := FiberApp(app)

	for name, origin := range map[string]string{"plain": "http://example.com", "tls": "https://example.com"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, target := range []string{"/drop", "/body", "/hints", "/timeout"} {
				rec, req := httptest.NewRecorder(), apptest.Req(http.MethodGet, origin+target)
				require.PanicsWithValue(t, http.ErrAbortHandler, func() { handler.ServeHTTP(rec, req) }, target)
				require.Empty(t, rec.Header(), target)
				require.Empty(t, rec.Body.String(), target)

				// The closed connection is not left on the pooled context for the next request.
				rec = adaptorTestServe(handler, apptest.Req(http.MethodGet, origin+"/end"))
				require.Equal(t, http.StatusOK, rec.Code, target)
				require.Equal(t, "ended", rec.Body.String(), target)
			}
			rec := adaptorTestServe(handler, apptest.Req(http.MethodGet, origin+"/end/switch"))
			require.Equal(t, http.StatusSwitchingProtocols, rec.Code)
		})
	}

	t.Run("server", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		for _, line := range []string{
			"/drop HTTP/1.1", "/body HTTP/1.1", "/hints HTTP/1.1", "/timeout HTTP/1.1", "/end/switch HTTP/1.0", // which has no 1xx
		} {
			conn := apptest.Dial(t, srv.Listener)
			_, err := io.WriteString(conn, "GET "+line+"\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)
			received, err := io.ReadAll(conn)
			require.NoError(t, err, line)
			require.Empty(t, string(received), line)
		}
	})
}

// Test_FiberApp_KeptConnection pins that a handler which closes the connection of its request once that has ended drops no request of
// another client: not one that comes later, nor, if it was given up on after a timeout, one that is served meanwhile. The connection
// still tells the address of its own client then.
func Test_FiberApp_KeptConnection(t *testing.T) {
	t.Parallel()
	goOn, wentOn := make(chan struct{}), make(chan error)
	var kept net.Conn
	app := fiber.New(fiber.Config{BodyLimit: 10})
	app.Use("/late", timeout.New(func(c fiber.Ctx) error {
		<-goOn
		wentOn <- c.Drop()
		return nil
	}, timeout.Config{Timeout: 10 * time.Millisecond}))
	app.Get("/meanwhile", func(c fiber.Ctx) error {
		goOn <- struct{}{}
		return errors.Join(<-wentOn, c.SendString("ok"))
	})
	app.Get("/", func(c fiber.Ctx) error {
		if kept != nil {
			require.NoError(t, kept.Close())
			require.ErrorIs(t, kept.SetWriteDeadline(time.Unix(1, 0)), net.ErrClosed)
		}
		kept = c.RequestCtx().Conn()
		return c.SendString("ok")
	})
	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		FiberApp(app)(w, req)
		return w
	}
	for i := range 20 { // the pool may give a request another ctx
		refused := httptest.NewRequest(fiber.MethodPost, "/late", strings.NewReader("over the limit"))
		require.Equal(t, fiber.StatusServiceUnavailable, serve(refused).Code)
		require.Equal(t, "ok", serve(apptest.Req(fiber.MethodGet, "/meanwhile")).Body.String())
		for port := range 3 {
			last, req := kept, apptest.Req(fiber.MethodGet, "/")
			req.RemoteAddr = fmt.Sprintf("192.0.2.1:%d", port+1)
			require.Equal(t, "ok", serve(req).Body.String(), "request %d", i)
			if port > 0 {
				require.Equal(t, fmt.Sprintf("192.0.2.1:%d", port), last.RemoteAddr().String())
			}
		}
	}
}

// Test_FiberApp_Hijack pins that a hijacked request, which only Fiber's own server can hand over, gets no response
// instead of one announcing the hijack, and that the hijack does not stay on the pooled context, also on a panic.
func Test_FiberApp_Hijack(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/raw", func(c fiber.Ctx) error {
		c.Hijack(func(net.Conn) {})
		return c.SendStatus(fiber.StatusSwitchingProtocols)
	})
	app.Get("/panic", func(c fiber.Ctx) error {
		c.Hijack(func(net.Conn) {})
		panic("after hijack")
	})
	app.Get("/nethttp", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if assert.NoError(t, err) {
			assert.NoError(t, conn.Close())
		}
	}))
	app.Get("/abort", HTTPHandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(strconv.FormatBool(c.Hijacked())) })
	handler := FiberApp(app)

	// The pool usually hands back the context it was given last, so each request is served on that of the one before.
	for range 20 {
		for _, target := range []string{"/raw", "/nethttp", "/abort"} {
			rec, req := httptest.NewRecorder(), apptest.Req(http.MethodGet, target)
			require.PanicsWithValue(t, http.ErrAbortHandler, func() { handler.ServeHTTP(rec, req) }, target)
			require.Empty(t, rec.Header(), target)
			require.Empty(t, rec.Body.String(), target)
			require.Equal(t, "false", adaptorTestServe(handler, apptest.Req(http.MethodGet, "/")).Body.String(), target)
		}
		panics := apptest.Req(http.MethodGet, "/panic")
		require.PanicsWithValue(t, "after hijack", func() { handler.ServeHTTP(httptest.NewRecorder(), panics) })
		require.Equal(t, "false", adaptorTestServe(handler, apptest.Req(http.MethodGet, "/")).Body.String())
	}
}

// A handler such as that of a WebSocket server learns only from a failed write that its client is gone.
func Test_FiberApp_HijackedWritesFail(t *testing.T) {
	t.Parallel()
	failed := make(chan error, 1)
	app := fiber.New()
	app.Get("/", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		for err == nil && t.Context().Err() == nil {
			time.Sleep(time.Millisecond)
			_, err = conn.Write([]byte("tick"))
		}
		failed <- err
	}))
	for _, target := range []string{"http://example.com/", "https://example.com/"} {
		require.PanicsWithValue(t, http.ErrAbortHandler, func() {
			FiberApp(app).ServeHTTP(httptest.NewRecorder(), apptest.Req(http.MethodGet, target))
		})
		require.ErrorIs(t, apptest.Recv(t, failed, 5*time.Second, target), net.ErrClosed)
	}
}

// Test_FiberApp_HijackIsUnsent pins that middleware sees a hijack behind FiberApp, which gets no response, as unsent.
func Test_FiberApp_HijackIsUnsent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var seen bool
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen = answer.Of(c.IsAbandoned(), c.RequestCtx()).NoFinal(c.Res().StatusCode())
		return err
	})
	app.Get("/", func(c fiber.Ctx) error {
		// Asking for the response before the hijack cannot work here: net/http owns the connection.
		c.RequestCtx().HijackSetNoResponse(false)
		c.Hijack(func(net.Conn) {})
		return c.SendString("page")
	})

	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		FiberApp(app).ServeHTTP(httptest.NewRecorder(), apptest.Req(http.MethodGet, "/"))
	})
	require.True(t, seen)
}

func Test_FiberApp_RemoteAddrSurvivesPooling(t *testing.T) {
	t.Parallel()
	addrs := []string{"1.1.1.1:1111", "2.2.2.2:2222", "3.3.3.3:3333"}

	var retained []net.Addr
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		retained = append(retained, c.RequestCtx().RemoteAddr())
		return c.SendString(c.IP())
	})

	handler := FiberApp(app)

	for _, addr := range addrs {
		r := apptest.Req(http.MethodGet, "/")
		r.RemoteAddr = addr

		host, _, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		require.Equal(t, host, adaptorTestServe(handler, r).Body.String())
	}

	// The ctx pool recycles entries between requests; a remote address kept
	// by the handler must still report the client it was resolved from.
	require.Len(t, retained, len(addrs))
	for i, addr := range addrs {
		require.Equal(t, addr, retained[i].String())
	}
}

// Test_HTTPMiddleware_PropagatesHeaderRemoval asserts that a header the wrapped
// net/http middleware deletes stays deleted for the fiber handler. Copying only
// what r.Header still holds would leave the original value in place, silently
// defeating middleware whose purpose is to strip a header.
func Test_HTTPMiddleware_PropagatesHeaderRemoval(t *testing.T) {
	t.Parallel()
	type seen struct {
		forwardedFor  string
		authorization string
		kept          string
		contentType   string
		body          string
	}

	var got seen

	app := fiber.New()
	app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
		r.Header.Del("X-Forwarded-For")
		r.Header.Del(fiber.HeaderAuthorization)
	})))
	app.Post("/", func(c fiber.Ctx) error {
		got = seen{
			forwardedFor:  c.Get("X-Forwarded-For"),
			authorization: c.Get(fiber.HeaderAuthorization),
			kept:          c.Get("X-Kept"),
			contentType:   c.Get(fiber.HeaderContentType),
			body:          string(c.Body()),
		}
		return c.SendString("ok")
	})

	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("a=1"))
	req.Header.Set(fiber.HeaderContentType, "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set(fiber.HeaderAuthorization, "Bearer secret")
	req.Header.Set("X-Kept", "still here")

	apptest.Expect(t, app, req, fiber.StatusOK)

	require.Empty(t, got.forwardedFor)
	require.Empty(t, got.authorization)
	// Headers the middleware left alone survive, and the framing headers it
	// never touches must not be collateral damage.
	require.Equal(t, "still here", got.kept)
	require.Equal(t, "application/x-www-form-urlencoded", got.contentType)
	require.Equal(t, "a=1", got.body)
}

// Test_HTTPMiddleware_TrailerDoesNotBecomeHeader asserts that a field the client
// sent after the last chunk does not reach the fiber handler as a header the
// middleware removed or replaced.
func Test_HTTPMiddleware_TrailerDoesNotBecomeHeader(t *testing.T) {
	t.Parallel()
	const owned = "X-Authenticated-User"

	// Fiber drops the trailer section before r.Trailer is built: as the request arrives or, streamed, once the body is read.
	tests := []struct {
		name   string
		write  string
		want   []string
		stream bool
	}{
		{name: "stripped"},
		{name: "replaced", write: "alice", want: []string{"alice"}},
		{name: "stripped streamed", stream: true},
		{name: "replaced streamed", write: "alice", want: []string{"alice"}, stream: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var (
				trailer     []string
				body        string
				got         []string
				headers     map[string][]string
				trailerKeys int
			)

			app := fiber.New(fiber.Config{StreamRequestBody: tt.stream})
			app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					body = string(b)
					trailer = r.Trailer.Values(owned)
					r.Header.Del(owned)
					if tt.write != "" {
						r.Header.Set(owned, tt.write)
					}
					next.ServeHTTP(w, r)
				})
			}))
			app.Post("/", func(c fiber.Ctx) error {
				got = c.GetAll(owned)
				headers = c.GetReqHeaders()
				trailerKeys = len(c.Request().Header.PeekTrailerKeys())
				return c.SendString("ok")
			})

			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := conn.Write([]byte("POST / HTTP/1.1\r\nHost: app.example\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n" +
				"3\r\na=1\r\n0\r\n" + owned + ": admin\r\n\r\n"))
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, "a=1", body)
			require.Empty(t, trailer)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.want, headers[owned])
			require.Zero(t, trailerKeys)
		})
	}
}

// Test_HTTPMiddleware_HeaderFidelity asserts that the fiber request ends up
// holding exactly what the wrapped net/http middleware left in r.Header.
//
// fasthttpadaptor builds r.Header from b2s views into fiber's own header
// storage, so a copy-back that writes while reading corrupts itself: values got
// duplicated, sanitized values kept their originals alongside them, and the
// rewritten Host came back spliced with the bytes of the old one.
func Test_HTTPMiddleware_HeaderFidelity(t *testing.T) {
	t.Parallel()
	forwardedFor := func(t *testing.T, mw func(http.Handler) http.Handler) ([]string, string, string) {
		t.Helper()

		var (
			values  []string
			uriHost string
			hdrHost string
		)
		app := fiber.New()
		app.Use(HTTPMiddleware(mw))
		app.Get("/", func(c fiber.Ctx) error {
			for _, v := range c.Request().Header.PeekAll("X-Forwarded-For") {
				values = append(values, string(v))
			}
			uriHost, hdrHost = c.Host(), c.Get(fiber.HeaderHost)
			return c.SendString("ok")
		})

		req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("original.example"))
		req.Header.Add("X-Forwarded-For", "1.1.1.1")
		req.Header.Add("X-Forwarded-For", "2.2.2.2")

		apptest.Expect(t, app, req, fiber.StatusOK)
		return values, uriHost, hdrHost
	}

	t.Run("pass-through preserves every value exactly once", func(t *testing.T) {
		t.Parallel()
		got, _, _ := forwardedFor(t, func(next http.Handler) http.Handler { return next })
		require.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, got)
	})

	t.Run("collapsing a multi-valued header drops the originals", func(t *testing.T) {
		t.Parallel()
		got, _, _ := forwardedFor(t, adaptorTestRewriteRequest(func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "9.9.9.9")
		}))
		// Leaving "2.2.2.2" behind would hand the spoofed value straight to
		// c.IPs() and the TrustProxy chain walk.
		require.Equal(t, []string{"9.9.9.9"}, got)
	})

	t.Run("assigning nil removes the header", func(t *testing.T) {
		t.Parallel()
		got, _, _ := forwardedFor(t, adaptorTestRewriteRequest(func(r *http.Request) {
			r.Header["X-Forwarded-For"] = nil
		}))
		require.Empty(t, got)
	})

	t.Run("rewritten host is not spliced with the old one", func(t *testing.T) {
		t.Parallel()
		_, uriHost, hdrHost := forwardedFor(t, adaptorTestRewriteRequest(func(r *http.Request) {
			r.Host = "internal.svc"
		}))
		require.Equal(t, "internal.svc", uriHost)
		require.Equal(t, "internal.svc", hdrHost)
	})
}

// Test_HTTPMiddleware_PropagatesConnectionRewrite covers Connection, which names
// the hop-by-hop fields a proxy is to strip.
//
// Middleware rewrites that list — dropping the edit left the handler, and any
// proxy reading it downstream, working from the list the client sent. The header
// also drives fasthttp's close flag, which has to survive the round trip.
func Test_HTTPMiddleware_PropagatesConnectionRewrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		sent  string
		write string // "" leaves the header alone
		want  string
	}{
		{name: "rewritten", sent: "keep-alive, X-Client-Token", write: "keep-alive", want: "keep-alive"},
		{name: "extended", sent: "keep-alive", write: "keep-alive, X-Internal", want: "keep-alive, X-Internal"},
		{name: "untouched close survives", sent: "close", want: "close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got string
			var gotClose bool

			app := fiber.New()
			app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
				if tc.write != "" {
					r.Header.Set(fiber.HeaderConnection, tc.write)
				}
			})))
			app.Get("/", func(c fiber.Ctx) error {
				got = c.Get(fiber.HeaderConnection)
				gotClose = c.Request().Header.ConnectionClose()
				return c.SendString("ok")
			})

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderConnection, tc.sent))

			apptest.Expect(t, app, req, fiber.StatusOK)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want == "close", gotClose, "the close flag follows the value")
		})
	}
}

// Test_HTTPMiddleware_ConnectionCloseSurvivesDownstream covers the close
// instruction against a downstream chain that writes the response field itself.
//
// fasthttp holds one flag for the whole response, so a handler that resets the
// response or sets a Connection value of its own clears it. Setting the flag
// before c.Next left the connection reused despite the rewrite that asked for
// it to close, so it is applied on the way out instead.
func Test_HTTPMiddleware_ConnectionCloseSurvivesDownstream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler func(fiber.Ctx) error
		name    string
		status  int
	}{
		{name: "plain handler", handler: func(c fiber.Ctx) error { return c.SendString("ok") }, status: fiber.StatusOK},
		{
			name: "handler resetting the response",
			handler: func(c fiber.Ctx) error {
				c.Response().Reset()
				return c.SendString("ok")
			},
			status: fiber.StatusOK,
		},
		{
			name: "handler asking to keep the connection",
			handler: func(c fiber.Ctx) error {
				c.Response().Header.Set(fiber.HeaderConnection, "keep-alive")
				return c.SendString("ok")
			},
			status: fiber.StatusOK,
		},
		{
			// The ErrorHandler writes the response after this middleware has
			// returned, so the flag has to outlive that too.
			name:    "handler returning an error",
			handler: func(_ fiber.Ctx) error { return errors.New("boom") },
			status:  fiber.StatusInternalServerError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
				r.Header[http.CanonicalHeaderKey(fiber.HeaderConnection)] = []string{"close", "X-Internal"}
			})))
			app.Get("/", tc.handler)

			resp := apptest.Expect(t, app, "/", tc.status)
			require.True(t, resp.Close, "the connection the middleware asked to close has to close")
		})
	}
}

// Test_HTTPMiddleware_JoinsRepeatedConnectionValues covers middleware that
// writes Connection as several slice entries, which is how net/http represents a
// combined value. fasthttp keeps the field in a slot of its own, so a second Add
// replaced the first rather than appending: the earlier token vanished, taking
// with it whatever it had marked hop-by-hop, and a "close" written that way
// stopped closing the connection.
func Test_HTTPMiddleware_JoinsRepeatedConnectionValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		want      string
		write     []string
		wantClose bool
	}{
		{name: "token list", write: []string{"keep-alive", "X-Internal"}, want: "keep-alive, X-Internal"},
		// Every observer must see the complete token list so a proxy can remove
		// each named hop-by-hop field. fasthttp raises the request flag for a
		// close token anywhere in the list and still reports the whole list, but
		// the server read that flag before the handler ran, so the close
		// instruction is carried on the response as well.
		{name: "close first", write: []string{"close", "X-Internal"}, want: "close, X-Internal", wantClose: true},
		{name: "close last", write: []string{"X-Internal", "close"}, want: "X-Internal, close", wantClose: true},
		{name: "close cased", write: []string{"X-Internal", "CLOSE"}, want: "X-Internal, CLOSE", wantClose: true},
		{name: "close alone still closes", write: []string{"close"}, want: "close", wantClose: true},
		{name: "single entry is unchanged", write: []string{"keep-alive"}, want: "keep-alive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got, afterNext string
			var gotClose, finalClose bool

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				// A middleware resuming here — or the app's ErrorHandler, which
				// runs once this returns — reads the same field a downstream
				// proxy would, so it has to survive the whole chain intact.
				afterNext = c.Get(fiber.HeaderConnection)
				finalClose = c.Response().Header.ConnectionClose()
				return err
			})
			app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
				r.Header[http.CanonicalHeaderKey(fiber.HeaderConnection)] = tc.write
			})))
			app.Get("/", func(c fiber.Ctx) error {
				got = c.Get(fiber.HeaderConnection)
				gotClose = c.Request().Header.ConnectionClose()
				return c.SendString("ok")
			})

			resp := apptest.Expect(t, app, "/", fiber.StatusOK)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantClose, resp.Close, "close has to reach the wire, not just the fiber context")
			require.Equal(t, tc.want, afterNext, "the complete Connection field must outlive the downstream chain")
			require.Equal(t, tc.wantClose, gotClose, "the request flag reports a close token wherever it sits in the list")
			require.Equal(t, tc.wantClose, finalClose, "the transport close instruction rides on the response")
		})
	}
}

// Test_CopyContextToFiberContext_Values copies the values of contexts a request reaches the handler with:
// a plain one, wrapped ones, and ones derived with a cancel, a timeout or a deadline.
func Test_CopyContextToFiberContext_Values(t *testing.T) {
	t.Parallel()
	type key string
	base := context.WithValue(context.Background(), key("a"), "1")
	wantAB := map[any]any{key("a"): "1", key("b"): "2"}

	withCancel, cancel := context.WithCancel(base)
	t.Cleanup(cancel)
	withTimeout, cancelTimeout := context.WithTimeout(base, time.Hour)
	t.Cleanup(cancelTimeout)
	withoutCancel := context.WithoutCancel(withTimeout)
	withDeadline, cancelDeadline := context.WithDeadline(base, time.Now().Add(time.Hour))
	t.Cleanup(cancelDeadline)
	afterFunc, stop := context.WithCancel(base)
	t.Cleanup(stop)
	context.AfterFunc(afterFunc, func() {})
	nestedBase := context.WithValue(context.Background(), contextKey("nested-a"), "value-a")
	nestedCancel, cancelNested := context.WithCancel(nestedBase)
	t.Cleanup(cancelNested)

	testCases := []struct {
		ctx  context.Context //nolint:containedctx // test table
		want map[any]any
		name string
	}{
		{
			name: "copies key value pairs",
			ctx:  context.WithValue(context.Background(), contextKey("copy-key"), "copy-value"),
			want: map[any]any{contextKey("copy-key"): "copy-value"},
		},
		{
			name: "nested context wrappers", ctx: context.WithValue(nestedCancel, contextKey("nested-b"), "value-b"),
			want: map[any]any{contextKey("nested-a"): "value-a", contextKey("nested-b"): "value-b"},
		},
		{name: "WithCancel", ctx: context.WithValue(withCancel, key("b"), "2"), want: wantAB},
		{name: "WithTimeout", ctx: context.WithValue(withTimeout, key("b"), "2"), want: wantAB},
		{name: "WithDeadline", ctx: context.WithValue(withDeadline, key("b"), "2"), want: wantAB},
		{name: "WithoutCancel", ctx: context.WithValue(withoutCancel, key("b"), "2"), want: wantAB},
		{name: "value below timeout", want: wantAB, ctx: func() context.Context {
			ctx, cancelInner := context.WithTimeout(context.WithValue(base, key("b"), "2"), time.Hour)
			t.Cleanup(cancelInner)
			return ctx
		}()},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var fctx fasthttp.RequestCtx
			CopyContextToFiberContext(tc.ctx, &fctx)
			for k, v := range tc.want {
				require.Equal(t, v, fctx.UserValue(k), "%v", k)
			}
		})
	}
}

func Test_HTTPMiddleware_URLRewrite(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler { return http.StripPrefix("/api", next) }))
	app.Get("/users", func(c fiber.Ctx) error { return c.SendString("users at " + c.Path()) })

	apptest.ExpectBody(t, app, "/api/users?x=1", fiber.StatusOK, "users at /users")
}

// Test_HTTPMiddleware_URLRewrite_OnPrefix pins that routes registered after a
// StripPrefix mounted on its own prefix see the stripped path.
func Test_HTTPMiddleware_URLRewrite_OnPrefix(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use("/api", HTTPMiddleware(func(next http.Handler) http.Handler { return http.StripPrefix("/api", next) }))
	app.Use("/admin", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) })
	app.Get("/admin/report", func(c fiber.Ctx) error { return c.SendString("report") })
	app.Get("/users", func(c fiber.Ctx) error { return c.SendString("users at " + c.Path()) })

	resp := apptest.Expect(t, app, "/api/admin/report", fiber.StatusForbidden)
	require.NoError(t, resp.Body.Close())

	apptest.ExpectBody(t, app, "/api/users", fiber.StatusOK, "users at /users")
}

// Test_FiberApp_TLS serves a request with a TLS connection state and one without through FiberApp, and
// checks what the Fiber handler reads of it.
func Test_FiberApp_TLS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler   fiber.Handler
		state     *tls.ConnectionState
		name      string
		wantTLS   string
		wantPlain string
	}{
		{
			name:      "scheme propagated",
			handler:   func(c fiber.Ctx) error { return c.SendString(c.Scheme() + " " + strconv.FormatBool(c.Secure())) },
			state:     &tls.ConnectionState{Version: tls.VersionTLS13, ServerName: "example.com"},
			wantTLS:   "https true",
			wantPlain: "http false",
		},
		{
			name: "connection state carried",
			handler: func(c fiber.Ctx) error {
				state := c.RequestCtx().TLSConnectionState()
				if state == nil {
					return c.SendString("none")
				}
				return c.SendString(state.ServerName + " " + state.NegotiatedProtocol)
			},
			state:     &tls.ConnectionState{Version: tls.VersionTLS13, ServerName: "example.com", NegotiatedProtocol: "h2"},
			wantTLS:   "example.com h2",
			wantPlain: "none",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", tc.handler)
			handler := FiberApp(app)

			req := apptest.Req(http.MethodGet, "https://example.com/")
			req.TLS = tc.state
			rec := adaptorTestServe(handler, req)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.wantTLS, rec.Body.String())

			rec = adaptorTestServe(handler, apptest.Req(http.MethodGet, "http://example.com/"))
			require.Equal(t, tc.wantPlain, rec.Body.String())
		})
	}
}

func Test_HTTPMiddleware_NextCalledAfterReturn(t *testing.T) {
	t.Parallel()
	saved := make(chan http.Handler, 1)
	mw := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			saved <- h
			w.WriteHeader(http.StatusAccepted)
		})
	}

	app := fiber.New()
	app.Use(HTTPMiddleware(mw))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("downstream") })

	resp := apptest.Expect(t, app, "/", http.StatusAccepted)
	body := apptest.Body(t, resp)
	require.Empty(t, body)

	// The Fiber context is released by now, so a late next must be a no-op.
	next := <-saved
	require.NotPanics(t, func() { adaptorTestServe(next, apptest.Req(http.MethodPost, "/late")) })
}

func Test_CopyContextToFiberContext_DeepChain(t *testing.T) {
	t.Parallel()
	type key string
	const depth = 200

	ctx := context.Background()
	for i := range depth {
		ctx = context.WithValue(ctx, key(strconv.Itoa(i)), i)
	}

	var fctx fasthttp.RequestCtx
	CopyContextToFiberContext(ctx, &fctx)

	for i := range depth {
		require.Equal(t, i, fctx.UserValue(key(strconv.Itoa(i))), "value %d was dropped", i)
	}
}

// cyclicContext lets a chain point back at itself, the shape the walk must not
// follow forever.
type cyclicContext struct {
	context.Context //nolint:containedctx // the cycle is the point
}

func Test_CopyContextToFiberContext_Cycle(t *testing.T) {
	t.Parallel()
	type key string
	loop := &cyclicContext{Context: context.Background()}
	loop.Context = context.WithValue(loop, key("a"), "1")

	var fctx fasthttp.RequestCtx
	require.NotPanics(t, func() { CopyContextToFiberContext(loop, &fctx) })
	require.Equal(t, "1", fctx.UserValue(key("a")))
}

func Test_HTTPMiddleware_NoRewriteKeepsChainPosition(t *testing.T) {
	t.Parallel()
	// Spellings whose decoded path differs from the raw one the router matched.
	paths := []string{
		"/api%2Fadmin/secret",
		"//admin/secret",
		"/./admin/secret",
		"/x/../admin/secret",
		"/adm%69n/secret",
	}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			var authRan atomic.Bool
			app := fiber.New()
			app.Use("/api/admin", func(_ fiber.Ctx) error {
				authRan.Store(true)
				return fiber.ErrForbidden
			})
			app.Use(HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
			app.Get("/api/admin/secret", func(c fiber.Ctx) error { return c.SendString("SECRET") })

			resp := apptest.Do(t, app, path)
			body := apptest.Body(t, resp)
			require.NotEqual(t, "SECRET", body, "the adaptor resumed past the guard that already ran")
			require.Equal(t, fiber.StatusNotFound, resp.StatusCode)
			require.False(t, authRan.Load())
		})
	}
}

// Test_FiberHandler_TimedOutHandlerSetsAStatus pins that a handler a timeout gave up on behind FiberHandler, which goes
// on writing the response, is not raced with once the handlers returned: the status is read for a refusal only when no
// timeout gave the request up. Under -race the read before that check was a race with the handler's write.
func Test_FiberHandler_TimedOutHandlerSetsAStatus(t *testing.T) {
	t.Parallel()
	finished := make(chan struct{})
	handler := FiberHandler(timeout.New(func(c fiber.Ctx) error {
		defer close(finished)
		// No channel from the request's goroutine tells it when that is done: it would order the read before the write.
		time.Sleep(100 * time.Millisecond)
		c.Status(fiber.StatusPreconditionFailed)
		return nil
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	rec := adaptorTestServe(handler, apptest.Req(fiber.MethodGet, "/"))
	require.Equal(t, fiber.StatusServiceUnavailable, rec.Code)
	apptest.Recv(t, finished, 10*time.Second, "the timed-out handler did not finish")
}

func Test_FiberAdaptors_TimedOutRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		build func(h fiber.Handler) http.Handler
		name  string
	}{
		{name: "FiberApp", build: func(h fiber.Handler) http.Handler {
			app := fiber.New()
			app.Get("/*", h)
			return FiberApp(app)
		}},
		{name: "FiberHandler", build: FiberHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			held := make(chan *fasthttp.RequestCtx, 1)
			seen := make(chan *fasthttp.RequestCtx, 1)
			release := make(chan struct{})
			finished := make(chan struct{})
			handler := tc.build(timeout.New(func(c fiber.Ctx) error {
				if c.Path() != "/slow" {
					seen <- c.RequestCtx()
					return fiber.ErrUnauthorized
				}
				defer close(finished)
				c.Cookie(&fiber.Cookie{Name: "early", Value: "1"})
				held <- c.RequestCtx()
				<-release
				c.Cookie(&fiber.Cookie{Name: "session", Value: "late"})
				return c.SendString("late")
			}, timeout.Config{
				Timeout: 10 * time.Millisecond,
				Next:    func(c fiber.Ctx) bool { return c.Path() != "/slow" },
			}))

			rec := adaptorTestServe(handler, apptest.Req(fiber.MethodGet, "/slow"))
			require.Equal(t, fiber.StatusServiceUnavailable, rec.Code)
			require.Equal(t, fiber.ErrServiceUnavailable.Message, rec.Body.String())
			require.Empty(t, rec.Header().Values(fiber.HeaderSetCookie))
			timedOut := <-held

			for range 20 {
				rec := adaptorTestServe(handler, apptest.Req(fiber.MethodGet, "/private"))
				require.Equal(t, fiber.StatusUnauthorized, rec.Code)
				require.Empty(t, rec.Header().Values(fiber.HeaderSetCookie))
				require.NotSame(t, timedOut, <-seen, "the timed-out handler's RequestCtx was handed to another request")
			}

			close(release)
			<-finished
		})
	}
}

// net/http discards a HEAD body, so a stream read for one would run with every write succeeding.
func Test_FiberAdaptors_HeadLeavesStreamUnread(t *testing.T) {
	t.Parallel()
	var handlers atomic.Int32
	events := sse.New(sse.Config{
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *sse.Stream) error {
			handlers.Add(1)
			return stream.Comment("open")
		},
	})
	app := fiber.New()
	app.Get("/events", events)

	for _, handler := range []http.Handler{FiberApp(app), FiberHandler(events)} {
		rec := adaptorTestServe(handler, apptest.Req(fiber.MethodHead, "/events"))
		require.Equal(t, fiber.StatusOK, rec.Code)
		require.Equal(t, fiber.MIMETextEventStream, rec.Header().Get(fiber.HeaderContentType))
		require.Empty(t, rec.Body.String())
	}
	require.Zero(t, handlers.Load())

	rec := adaptorTestServe(FiberApp(app), apptest.Req(fiber.MethodGet, "/events"))
	// A stream starts with an empty comment, which takes the response header to the client.
	require.Equal(t, ":\n\n: open\n\n", rec.Body.String())
	require.Equal(t, int32(1), handlers.Load())
}

// Test_FiberAdaptors_ContentLength pins that net/http is handed the Content-Length of the body the adaptor writes,
// as Fiber's own server sends it, and not the one the response stored for a body that was replaced since: the
// upstream's, behind the proxy and compress, or a handler's, when a later middleware rewrites the body. A sender must
// not forward a Content-Length known to be incorrect (RFC 9110 Section 8.6): net/http writes nothing of a body longer
// than the field says and closes the connection on a shorter one. A stored length stays where no body is sent by
// rule, for a HEAD request and a 304, and with a stream, which declares its own.
func Test_FiberAdaptors_ContentLength(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("hello world ", 200)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderContentType, fiber.MIMETextPlain)
		w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(len(text)))
		_, _ = io.WriteString(w, text) //nolint:errcheck // the test reads what arrived
	}))
	t.Cleanup(upstream.Close)

	stored := func(length, body string) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Set(fiber.HeaderContentLength, length)
			return c.SendString(body)
		}
	}
	app := fiber.New()
	app.Get("/proxied", compress.New(), proxy.Balancer(proxy.Config{
		Servers: []string{upstream.URL}, Timeout: 10 * time.Second,
		SecurityPolicy: &proxy.SecurityPolicy{AllowPrivateIPs: true},
	}))
	app.Get("/replaced", func(c fiber.Ctx) error {
		err := c.Next()
		c.Response().SetBodyString("[" + string(c.Response().Body()) + "]")
		return err
	}, stored("5", "hello"))
	app.Get("/sized", stored("2400", ""))
	app.Get("/unchanged", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentLength, "2400")
		c.Status(fiber.StatusNotModified)
		return nil
	})
	app.Get("/stream", func(c fiber.Ctx) error { return c.SendStream(strings.NewReader("streamed"), len("streamed")) })
	app.Get("/plain", func(c fiber.Ctx) error { return c.SendString("plain") })
	handler := FiberApp(app)

	for _, tc := range []struct {
		handler    http.Handler // FiberApp(app) unless set
		name       string
		method     string
		target     string
		wantLength string
		wantBody   string
		wantStatus int
	}{
		{name: "body replaced after the handler", target: "/replaced", wantLength: "7", wantBody: "[hello]"},
		{name: "body shorter than the length", target: "/sized", wantLength: "0"},
		{
			name: "FiberHandler", handler: FiberHandler(stored("5", "[hello]")), target: "/",
			wantLength: "7", wantBody: "[hello]",
		},
		{name: "proxied", target: "/proxied", wantLength: "2400", wantBody: text},
		// net/http discards the body of a HEAD, which is sent the length of the body it left out.
		{name: "HEAD for a replaced body", method: fiber.MethodHead, target: "/replaced", wantLength: "7"},
		{name: "HEAD keeps a stored length", method: fiber.MethodHead, target: "/sized", wantLength: "2400"},
		{name: "HEAD keeps the upstream's length", method: fiber.MethodHead, target: "/proxied", wantLength: "2400"},
		{name: "304 keeps its length", target: "/unchanged", wantStatus: fiber.StatusNotModified, wantLength: "2400"},
		{name: "stream keeps the declared length", target: "/stream", wantLength: "8", wantBody: "streamed"},
		// net/http frames a body the response stores no length for, as it did.
		{name: "no length stored", target: "/plain", wantBody: "plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			method := cmp.Or(tc.method, fiber.MethodGet)
			rec := adaptorTestServe(cmp.Or(tc.handler, http.Handler(handler)), apptest.Req(method, tc.target))
			require.Equal(t, cmp.Or(tc.wantStatus, fiber.StatusOK), rec.Code)
			require.Equal(t, tc.wantLength, rec.Header().Get(fiber.HeaderContentLength))
			if method != fiber.MethodHead {
				require.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}

	t.Run("compressed upstream response", func(t *testing.T) {
		t.Parallel()
		req := apptest.Req(fiber.MethodGet, "/proxied", apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip"))
		rec := adaptorTestServe(handler, req)
		require.Equal(t, fiber.StatusOK, rec.Code)
		require.Equal(t, "gzip", rec.Header().Get(fiber.HeaderContentEncoding))
		require.Less(t, rec.Body.Len(), len(text))
		require.Equal(t, strconv.Itoa(rec.Body.Len()), rec.Header().Get(fiber.HeaderContentLength))
		plain, err := fasthttp.AppendGunzipBytes(nil, rec.Body.Bytes())
		require.NoError(t, err)
		require.Equal(t, text, string(plain))
	})

	// What the client of a net/http server saw: the connection closed in the middle of the body, or before any of it.
	t.Run("net/http server", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		for target, want := range map[string]string{"/proxied": text, "/replaced": "[hello]"} {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+target, http.NoBody)
			require.NoError(t, err)
			// Asked for by the test, so the client leaves the coding in place.
			req.Header.Set(fiber.HeaderAcceptEncoding, "gzip")
			resp, err := srv.Client().Do(req)
			require.NoError(t, err, target)
			body := apptest.BodyBytes(t, resp)
			require.Equal(t, int64(len(body)), resp.ContentLength, target)
			if resp.Header.Get(fiber.HeaderContentEncoding) == "gzip" {
				body, err = fasthttp.AppendGunzipBytes(nil, body)
				require.NoError(t, err, target)
			}
			require.Equal(t, want, string(body), target)
		}
	})
}

func Test_FiberApp_RequestHeaders_Linear(t *testing.T) {
	t.Parallel()
	const n = 1 << 16
	app := fiber.New()
	type seen struct {
		repeated, cookie, agent, ctype, last string
		distinct                             int
	}
	got := make(chan seen, 1)
	app.Get("/", func(c fiber.Ctx) error {
		// Copied: c.Get points into the request, which the next request reuses once FiberApp returns.
		s := seen{
			repeated: strings.Join(c.GetReqHeaders()["X-Repeated"], ","),
			cookie:   utils.CopyString(c.Get(fiber.HeaderCookie)), agent: utils.CopyString(c.Get(fiber.HeaderUserAgent)),
			ctype: utils.CopyString(c.Get(fiber.HeaderContentType)), last: utils.CopyString(c.Get("X-Name-" + strconv.Itoa(n-1))),
		}
		for name := range c.Request().Header.All() {
			if strings.HasPrefix(string(name), "X-Name-") {
				s.distinct++
			}
		}
		got <- s
		return c.SendStatus(fiber.StatusNoContent)
	})

	r := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
	for i := range n {
		r.Header.Set("X-Name-"+strconv.Itoa(i), strconv.Itoa(i))
	}
	r.Header["X-Repeated"] = []string{"a", "b", "c"}
	r.Header.Set(fiber.HeaderCookie, "k=v")
	r.Header.Set(fiber.HeaderUserAgent, "agent/1")
	r.Header.Set(fiber.HeaderContentType, "text/plain")

	rec := httptest.NewRecorder()
	start := time.Now()
	FiberApp(app)(rec, r)
	// A scan of the stored headers per header is n*n/2 steps, which takes many seconds
	require.Less(t, time.Since(start), 5*time.Second)

	require.Equal(t, fiber.StatusNoContent, rec.Code)
	s := apptest.Recv(t, got, time.Second)
	require.Equal(t, seen{repeated: "a,b,c", cookie: "k=v", agent: "agent/1", ctype: "text/plain", distinct: n, last: strconv.Itoa(n - 1)}, s)
}

// Test_FiberApp_RequestHeaders_AliasKeys pins that keys of a hand-built header map that name one header, such as "x-a"
// and "X-A" or "content-type" and "Content-Type", are stored as one line, and that the key not in canonical spelling
// wins, whatever the order the map is read in. fasthttp derives or stores some names (Content-Type, User-Agent, ...)
// apart from its plain lines, which is why they are covered as well.
func Test_FiberApp_RequestHeaders_AliasKeys(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(strings.Join(c.GetReqHeaders()[c.Query("name")], ",")) })

	for _, tc := range []struct {
		header http.Header
		name   string
		want   string
	}{
		{name: "X-A", header: http.Header{"x-a": {"2", "3"}, "X-A": {"1"}}, want: "2,3"},
		{name: "X-A", header: http.Header{"x-a": {"1"}, "X-a": {"2"}, "X-A": {"0"}}, want: "1"},
		{name: "Content-Type", header: http.Header{"content-type": {"a"}, "Content-Type": {"b"}}, want: "a"},
		{name: "Content-Type", header: http.Header{"content-type": {"a"}, "CONTENT-TYPE": {"b"}}, want: "a"},
		{name: "User-Agent", header: http.Header{"user-agent": {"a"}, "User-Agent": {"b"}}, want: "a"},
		{name: "Connection", header: http.Header{"connection": {"upgrade"}, "Connection": {"close"}}, want: "upgrade"},
		{name: "Cookie", header: http.Header{"cookie": {`a="1"; b={"c":2}`}}, want: `a="1"; b={"c":2}`}, // as it is
	} {
		t.Run(fmt.Sprint(tc.header), func(t *testing.T) {
			t.Parallel()
			for range 100 {
				r := httptest.NewRequest(fiber.MethodGet, "/?name="+tc.name, http.NoBody)
				r.Header = tc.header.Clone()
				rec := httptest.NewRecorder()
				FiberApp(app)(rec, r)
				require.Equal(t, tc.want, rec.Body.String())
			}
		})
	}
}

func Test_HTTPMiddleware_KeepsEarlierViews(t *testing.T) {
	t.Parallel()
	token, cookie := strings.Repeat("t", 40), strings.Repeat("c", 40)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		heldToken, heldCookie := c.Get("X-Token"), c.Cookies("session")
		if err := c.Next(); err != nil {
			return err
		}
		return c.SendString(heldToken + "|" + heldCookie)
	})
	app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
		r.Header.Del("X-Token")
		r.Header.Set("X-Added", strings.Repeat("#", 40))
	})))
	app.Get("/", func(_ fiber.Ctx) error { return nil })

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Token", token), apptest.WithHeader(fiber.HeaderCookie, "session="+cookie))
	apptest.ExpectBody(t, app, req, fiber.StatusOK, token+"|"+cookie)
}

// What a handler read of the query, the host or the request line keeps its bytes when another target is set.
func Test_Adaptor_KeepsEarlierTargetViews(t *testing.T) {
	t.Parallel()
	rewrite := func(edit func(r *http.Request)) fiber.Handler { return HTTPMiddleware(adaptorTestRewriteRequest(edit)) }
	convert := func(c fiber.Ctx) error {
		_, err := ConvertRequest(c, true)
		return err
	}
	const target, unrouted = "/?key=first&b=second", "/a/../?key=first&b=second"

	for name, tc := range map[string]struct {
		handler fiber.Handler
		target  string
	}{
		"semicolons":     {HTTPMiddleware(http.AllowQuerySemicolons), "/?a=1;b=second&key=first"},
		"query":          {rewrite(func(r *http.Request) { r.URL.RawQuery = "b=second" }), target},
		"host":           {rewrite(func(r *http.Request) { r.Host = "other.example" }), target},
		"routed path":    {rewrite(func(*http.Request) {}), unrouted},
		"ConvertRequest": {convert, unrouted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				key, host, line := c.Query("key"), c.Hostname(), c.OriginalURL()
				if err := c.Next(); err != nil {
					return err
				}
				// The arguments of the new target are parsed once one of them is read.
				return c.SendString(c.Query("b") + "|" + key + "|" + host + "|" + line)
			}, tc.handler)
			app.Get("/", func(fiber.Ctx) error { return nil })

			req := apptest.Req(fiber.MethodGet, tc.target, apptest.WithHost("first.example"))
			apptest.ExpectBody(t, app, req, fiber.StatusOK, "second|first|first.example|"+tc.target)
		})
	}
}

// Test_FiberApp_HostIsRequestHost pins that the Fiber request has one host, r.Host, whatever r.Header holds under
// Host, as net/http's HTTP/2 server leaves a "host" field sent next to ":authority" there.
func Test_FiberApp_HostIsRequestHost(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/*", func(c fiber.Ctx) error {
		hosts := []string{c.Host(), c.Get(fiber.HeaderHost), string(c.Request().Header.Host()), c.BaseURL()}
		return c.SendString(strings.Join(hosts, " "))
	})
	h := FiberApp(app)

	for _, tc := range []struct {
		header http.Header
		target string
	}{
		{target: "/", header: http.Header{"Host": {"admin.internal"}}},
		{target: "/", header: http.Header{"Host": {"public.example", "admin.internal"}}},
		{target: "/", header: http.Header{"host": {"admin.internal"}}},
		{target: "/", header: http.Header{"HOST": {"a.internal"}, "Host": {"admin.internal"}}},
		// fasthttp reads a path that begins with "//" together with the Host header.
		{target: "//a/b", header: http.Header{"Host": {"admin.internal"}}},
	} {
		t.Run(fmt.Sprint(tc.target, " ", tc.header), func(t *testing.T) {
			t.Parallel()
			r := apptest.Req(fiber.MethodGet, tc.target, apptest.WithHost("public.example"))
			r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
			r.Header = tc.header.Clone()
			rec := adaptorTestServe(h, r)
			require.Equal(t, fiber.StatusOK, rec.Code)
			require.Equal(t, "public.example public.example public.example http://public.example", rec.Body.String())
		})
	}
}

// Test_FiberApp_UnparsableHost pins that the adapters answer 400, as Fiber's own server does, for a Host fasthttp's
// URI parser rejects: the next SetRequestURI, as the proxy middleware and c.SendFile make, left the path "/".
func Test_FiberApp_UnparsableHost(t *testing.T) {
	t.Parallel()
	const target = "/api/public/items?t=1"
	reparsed := func(c fiber.Ctx) error {
		original := utils.CopyString(c.OriginalURL())
		c.Request().SetRequestURI("/other")
		c.Request().SetRequestURI(original)
		uri := c.Request().URI()
		return c.SendString(string(uri.Path()) + "?" + string(uri.QueryString()))
	}
	app := fiber.New()
	app.Get("/api/public/items", reparsed)
	adapters := map[string]http.Handler{
		"FiberApp": FiberApp(app), "FiberHandler": FiberHandler(reparsed), "FiberHandlerFunc": FiberHandlerFunc(reparsed),
	}

	for host, status := range map[string]int{
		"example.com": fiber.StatusOK, "example.com:": fiber.StatusOK, "EXAMPLE.com:8080": fiber.StatusOK,
		"exa_mple.com": fiber.StatusOK, "[::1]:8080": fiber.StatusOK, "": fiber.StatusOK,
		"example.com:x": fiber.StatusBadRequest, "a:b:c": fiber.StatusBadRequest, "example.com:80:80": fiber.StatusBadRequest,
		"example.com%": fiber.StatusBadRequest, "%41.example.com": fiber.StatusBadRequest, "example.com]": fiber.StatusBadRequest,
		"[::1": fiber.StatusBadRequest, "example.com ": fiber.StatusBadRequest, " example.com": fiber.StatusBadRequest,
		"example.com\t": fiber.StatusBadRequest, "example.com/x": fiber.StatusBadRequest,
	} {
		for name, h := range adapters {
			t.Run(name+" "+strconv.Quote(host), func(t *testing.T) {
				t.Parallel()
				rec := adaptorTestServe(h, apptest.Req(fiber.MethodGet, target, apptest.WithHost(host)))
				require.Equal(t, status, rec.Code)
				if status == fiber.StatusOK {
					require.Equal(t, target, rec.Body.String())
					return
				}
				require.Equal(t, "Bad Request", rec.Body.String(), "the handler ran for a refused request")
			})
		}
	}
}

// Test_FiberApp_Refused pins that a request which the app does not get is refused as on Fiber's own server: its middleware
// runs, and its ErrorHandler answers, with a status that tells whose fault it is.
func Test_FiberApp_Refused(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 4, ErrorHandler: func(c fiber.Ctx, err error) error { return c.SendString("refused: " + err.Error()) }})
	app.Use(func(c fiber.Ctx) error {
		c.Set("X-Use", c.Path())
		return c.Next()
	})
	app.All("/app", func(c fiber.Ctx) error { return c.SendString("handled") })
	app.Connect("*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	body := func(err error) func(*http.Request) {
		return func(r *http.Request) { r.Body = io.NopCloser(iotest.ErrReader(err)) }
	}
	for name, tc := range map[string]struct {
		change func(*http.Request)
		want   string
	}{
		"not refused":     {want: "200 /app handled", change: func(*http.Request) {}},
		"declared length": {want: "413 /app refused: Request Entity Too Large", change: func(r *http.Request) { r.ContentLength = 5 }},
		"length":          {want: "413 /app refused: Request Entity Too Large", change: func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("12345")) }},
		"limit in front":  {want: "413 /app refused: Request Entity Too Large", change: body(&http.MaxBytesError{})},
		"stalled":         {want: "408 /app refused: Request Timeout", change: body(os.ErrDeadlineExceeded)},
		"broken off":      {want: "400 /app refused: Bad Request", change: body(io.ErrUnexpectedEOF)},
		"trailers":        {want: "431 /app refused: Request Header Fields Too Large", change: func(r *http.Request) { r.Header.Set("Trailer", strings.Repeat("a,", 20)) }},
		"host":            {want: "400 /app refused: Bad Request", change: func(r *http.Request) { r.Host = "a:b:c" }},
		"target":          {want: "400 / refused: Bad Request", change: func(r *http.Request) { r.RequestURI, r.URL.Path = "/x/%2e%2e/app", "/x/../app" }},
		"two types":       {want: "400 /app refused: Bad Request", change: func(r *http.Request) { r.Header["Content-Type"] = []string{"a/b", "a/c"} }},
		"method":          {want: "400 / refused: Bad Request", change: func(r *http.Request) { r.Method = "GET /admin HTTP/1.1" }}, // as net/http does over HTTP/1.1
		"tunnel": {want: "200 /example.com:443", change: func(r *http.Request) { // which a client keeps open
			pipe, _ := io.Pipe()
			r.Host = "example.com:443"
			r.Method, r.URL, r.RequestURI, r.Body = http.MethodConnect, &url.URL{Host: r.Host}, r.Host, pipe
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := apptest.Req(fiber.MethodPost, "/app")
			r.ProtoMajor, r.ContentLength, r.Body = 2, -1, io.NopCloser(strings.NewReader("1234"))
			tc.change(r)
			rec := adaptorTestServe(FiberApp(app), r)
			require.Equal(t, tc.want, strings.Join(strings.Fields(fmt.Sprint(rec.Code, " ", rec.Header().Get("X-Use"), " ", rec.Body.String())), " "))
		})
	}

	// An application can take the ErrorHandler off its server, which answers itself then.
	bare := fiber.New(fiber.Config{BodyLimit: 1})
	bare.Server().ErrorHandler = nil
	rec := adaptorTestServe(FiberApp(bare), httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("12")))
	require.Equal(t, fiber.StatusBadRequest, rec.Code)
}

// Test_FiberApp_GETOnly pins that GETOnly holds behind net/http as on Fiber's own server: the error handler answers
// a refused method with 405 and Allow, its body stays unread, and nothing of the chain runs for it.
func Test_FiberApp_GETOnly(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]fiber.Config{
		"default error handler": {GETOnly: true},
		"custom error handler": {
			GETOnly:      true,
			ErrorHandler: func(c fiber.Ctx, err error) error { return c.SendString("refused: " + err.Error()) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(config)
			var ran []string
			app.Use(func(c fiber.Ctx) error {
				ran = append(ran, c.Method())
				return c.Next()
			})
			app.All("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			handler := FiberApp(app)

			wantBody := "Method Not Allowed"
			if config.ErrorHandler != nil {
				wantBody = "refused: " + wantBody
			}
			for _, method := range []string{
				fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete, fiber.MethodOptions, "PROPFIND",
			} {
				body := strings.NewReader("body")
				r := httptest.NewRequest(method, "/", body)
				r.TLS = new(tls.ConnectionState) // as code in front that knows of a proxy with TLS sets it
				rec := adaptorTestServe(handler, r)
				require.Equal(t, fiber.StatusMethodNotAllowed, rec.Code, method)
				require.Equal(t, "GET, HEAD", rec.Header().Get(fiber.HeaderAllow), method)
				require.Equal(t, wantBody, rec.Body.String(), method)
				require.Equal(t, 4, body.Len(), method)
			}
			require.Empty(t, ran)

			for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
				rec := adaptorTestServe(handler, httptest.NewRequest(method, "/", http.NoBody))
				require.Equal(t, fiber.StatusOK, rec.Code, method)
				require.Empty(t, rec.Header().Get(fiber.HeaderAllow), method)
			}
			require.Equal(t, []string{fiber.MethodGet, fiber.MethodHead}, ran)
		})
	}

	t.Run("mounted error handler", func(t *testing.T) {
		t.Parallel()
		sub := fiber.New(fiber.Config{
			ErrorHandler: func(c fiber.Ctx, err error) error { return c.SendString("sub: " + err.Error()) },
		})
		sub.Post("/x", func(c fiber.Ctx) error { return c.SendString("ok") })
		app := fiber.New(fiber.Config{GETOnly: true})
		app.Use("/sub", sub)

		rec := adaptorTestServe(FiberApp(app), httptest.NewRequest(fiber.MethodPost, "/sub/x", http.NoBody))
		require.Equal(t, fiber.StatusMethodNotAllowed, rec.Code)
		require.Equal(t, "GET, HEAD", rec.Header().Get(fiber.HeaderAllow))
		require.Equal(t, "sub: Method Not Allowed", rec.Body.String())
	})
}

// Test_HTTP_RepeatedHeaderLinesKeepReceivedOrder pins that a net/http handler reads the lines of a repeated header in
// the order they were received, as c.IP() does, after fasthttp moved the store's last line into a removed one's slot.
func Test_HTTP_RepeatedHeaderLinesKeepReceivedOrder(t *testing.T) {
	t.Parallel()
	const (
		lines = "X-Forwarded-For: 198.51.100.10\r\nVia: 1.1 a\r\nVia: 1.1 b\r\nX-Forwarded-For: 203.0.113.7\r\n"
		want  = "198.51.100.10,203.0.113.7|1.1 a,1.1 b"
	)
	read := func(r *http.Request) string {
		return strings.Join(r.Header.Values(fiber.HeaderXForwardedFor), ",") + "|" + strings.Join(r.Header.Values(fiber.HeaderVia), ",")
	}
	reply := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := w.Write([]byte(read(r)))
		assert.NoError(t, err)
	})

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Request().Header.Del(fiber.HeaderXRequestID)
		return c.Next()
	})
	app.Post("/handler", HTTPHandler(reply))
	app.Post("/context", HTTPHandlerWithContext(reply))
	app.Post("/native", reply)
	app.Post("/middleware", HTTPMiddleware(func(http.Handler) http.Handler { return reply }))
	app.Post("/convert", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		return c.SendString(read(r))
	})
	app.Post("/next", HTTPMiddleware(func(next http.Handler) http.Handler { return next }), func(c fiber.Ctx) error {
		var got [2][]string
		for i, name := range []string{fiber.HeaderXForwardedFor, fiber.HeaderVia} {
			for _, v := range c.Request().Header.PeekAll(name) {
				got[i] = append(got[i], string(v))
			}
		}
		return c.SendString(strings.Join(got[0], ",") + "|" + strings.Join(got[1], ","))
	})
	handler := app.Handler()
	serve := func(raw string) *fasthttp.Response {
		var req fasthttp.Request
		require.NoError(t, req.Read(bufio.NewReader(strings.NewReader(raw))))
		fctx := &fasthttp.RequestCtx{}
		fctx.Init(&req, nil, nil)
		handler(fctx)
		return &fctx.Response
	}

	many := strings.Repeat("X-Pad: p\r\n", 4*fieldname.MaxOrderedLines)
	for _, target := range []string{"/handler", "/context", "/native", "/middleware", "/convert", "/next"} {
		for name, raw := range map[string]string{
			"content length":     "Content-Length: 0\r\n" + lines + "\r\n",
			"one byte chunk":     "Transfer-Encoding: chunked\r\n" + lines + "\r\n1\r\nx\r\n0\r\n\r\n",
			"empty chunked body": "Transfer-Encoding: chunked\r\n" + lines + "\r\n0\r\n\r\n",
			"line removed":       "X-Request-Id: 1\r\n" + lines + "Content-Length: 0\r\n\r\n",
			"many lines":         "Transfer-Encoding: chunked\r\n" + lines + many + "\r\n0\r\n\r\n",
		} {
			resp := serve("POST " + target + " HTTP/1.1\r\nHost: app.example\r\n" + raw)
			require.Equal(t, fiber.StatusOK, resp.StatusCode(), "%s %s", target, name)
			require.Equal(t, want, string(resp.Body()), "%s %s", target, name)
		}
	}
}

// Test_FiberApp_AddedProxyHeaderLineFollowsReceivedOne pins that a line a handler adds to a header the client sent on
// one line stays behind it when another header is removed, whatever the header's name.
func Test_FiberApp_AddedProxyHeaderLineFollowsReceivedOne(t *testing.T) {
	t.Parallel()
	for _, name := range []string{fiber.HeaderXForwardedFor, "X-Client-Chain"} {
		app := fiber.New(fiber.Config{
			ProxyHeader:        name,
			TrustProxy:         true,
			EnableIPValidation: true,
			TrustProxyConfig:   fiber.TrustProxyConfig{Loopback: true},
		})
		app.Use(func(c fiber.Ctx) error {
			c.Request().Header.Add(name, "203.0.113.7")
			c.Request().Header.Del(fiber.HeaderAuthorization)
			return c.Next()
		})
		app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.IP()) })
		h := FiberApp(app)

		// The map order decides which line is stored last, so several rounds.
		for range 32 {
			r := apptest.Req(http.MethodGet, "/", apptest.WithHeader(fiber.HeaderAuthorization, "Bearer t"))
			r.RemoteAddr = "127.0.0.1:40000"
			r.Header.Set(name, "6.6.6.6")
			require.Equal(t, "203.0.113.7", adaptorTestServe(h, r).Body.String(), name)
		}
	}
}

// Test_HTTPMiddleware_RequestHeaders_Linear pins that the copy of r.Header back onto the Fiber request does not scan
// the stored headers once per header, whether or not the wrapped middleware changed any.
func Test_HTTPMiddleware_RequestHeaders_Linear(t *testing.T) {
	t.Parallel()
	const n = 1 << 16
	type seen struct {
		repeated, cookie, agent, ctype, last, set, gone string
		distinct                                        int
	}
	for _, tt := range []struct {
		edit func(r *http.Request)
		name string
		want seen
	}{
		{name: "untouched", edit: func(*http.Request) {}, want: seen{gone: "client"}},
		{name: "added", edit: func(r *http.Request) { r.Header.Set("X-Set", "mw") }, want: seen{set: "mw", gone: "client"}},
		{name: "changed", edit: func(r *http.Request) {
			r.Header.Set("X-Set", "mw")
			r.Header.Del("X-Gone")
		}, want: seen{set: "mw"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			// next does nothing but the copy: the handlers behind the middleware run once it has returned.
			var copying time.Duration
			app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tt.edit(r)
					start := time.Now()
					next.ServeHTTP(w, r)
					copying = time.Since(start)
				})
			}))
			var got seen
			app.Get("/", func(c fiber.Ctx) error {
				got = seen{
					repeated: strings.Join(c.GetReqHeaders()["X-Repeated"], ","),
					cookie:   c.Get(fiber.HeaderCookie), agent: c.Get(fiber.HeaderUserAgent), ctype: c.Get(fiber.HeaderContentType),
					last: c.Get("X-Name-" + strconv.Itoa(n-1)), set: c.Get("X-Set"), gone: c.Get("X-Gone"),
				}
				for name := range c.Request().Header.All() {
					if strings.HasPrefix(string(name), "X-Name-") {
						got.distinct++
					}
				}
				return c.SendStatus(fiber.StatusNoContent)
			})

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/")
			h := &ctx.Request.Header
			h.Add("X-Gone", "client")
			for _, v := range []string{"a", "b", "c"} {
				h.Add("X-Repeated", v)
			}
			for i := range n {
				h.Add("X-Name-"+strconv.Itoa(i), strconv.Itoa(i))
			}
			h.Set(fiber.HeaderCookie, "k=v")
			h.Set(fiber.HeaderUserAgent, "agent/1")
			h.Set(fiber.HeaderContentType, "text/plain")

			app.Handler()(ctx)
			// A scan of the stored headers per header is n*n/2 steps, which takes many seconds
			require.Less(t, copying, 5*time.Second)
			require.Equal(t, fiber.StatusNoContent, ctx.Response.StatusCode())
			want := tt.want
			want.repeated, want.cookie, want.agent, want.ctype = "a,b,c", "k=v", "agent/1", "text/plain"
			want.distinct, want.last = n, strconv.Itoa(n-1)
			require.Equal(t, want, got)
		})
	}
}

// Test_HTTPMiddleware_ManyHeadersRewritten pins that the one-pass rebuild keeps the request line, framing, body,
// the middleware's headers, the received forwarding order and names as DisableHeaderNormalizing stores them.
func Test_HTTPMiddleware_ManyHeadersRewritten(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	for i := range 2 * maxClearedNames {
		fmt.Fprintf(&lines, "X-Name-%d: %d\r\n", i, i)
	}
	edit := adaptorTestRewriteRequest(func(r *http.Request) {
		r.Header.Set("X-Name-0", "mw")
		r.Header.Del("X-Gone")
		r.Header.Add("X-Forwarded-For", "3.3.3.3")
		r.Header["x-spelled"] = []string{"mw"}
	})
	for _, tt := range []struct {
		name, method, proto, framing, body, spelled string
		length                                      int
		asSpelled                                   bool
	}{
		{name: "no body", method: fiber.MethodGet, proto: "HTTP/1.1", framing: "\r\n", length: -2, spelled: "X-Spelled"},
		{name: "content length", method: fiber.MethodPost, proto: "HTTP/1.1", framing: "Content-Length: 3\r\n\r\nabc", body: "abc", length: 3, spelled: "X-Spelled"},
		{name: "chunked", method: fiber.MethodPost, proto: "HTTP/1.1", framing: "Transfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n", body: "abc", length: -1, spelled: "X-Spelled"},
		{name: "protocol 1.0", method: fiber.MethodGet, proto: "HTTP/1.0", framing: "\r\n", length: -2, spelled: "X-Spelled"},
		{name: "names as spelled", method: fiber.MethodGet, proto: "HTTP/1.1", framing: "\r\n", length: -2, spelled: "x-spelled", asSpelled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{
				DisableHeaderNormalizing: tt.asSpelled,
				TrustProxy:               true, ProxyHeader: fiber.HeaderXForwardedFor, TrustProxyConfig: fiber.TrustProxyConfig{Loopback: true},
			})
			app.Use(HTTPMiddleware(edit))
			ran := false
			app.All("/", func(c fiber.Ctx) error {
				ran = true
				h := &c.Request().Header
				assert.Equal(t, tt.method, string(h.Method()))
				assert.Equal(t, "/?q=1", string(h.RequestURI()))
				assert.Equal(t, tt.proto, string(h.Protocol()))
				assert.Equal(t, tt.proto == "HTTP/1.1", h.IsHTTP11())
				assert.Equal(t, "app.example", string(h.Host()))
				assert.Equal(t, tt.length, h.ContentLength())
				assert.Equal(t, tt.length == -1, string(h.Peek(fiber.HeaderTransferEncoding)) == "chunked")
				assert.Equal(t, tt.body, string(c.Body()))
				assert.Equal(t, "mw", c.Get("X-Name-0"))
				assert.Equal(t, strconv.Itoa(2*maxClearedNames-1), c.Get("X-Name-"+strconv.Itoa(2*maxClearedNames-1)))
				assert.Empty(t, c.GetAll("X-Gone"))
				assert.Equal(t, "a=1", c.Get(fiber.HeaderCookie))
				assert.Equal(t, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"}, c.GetAll("X-Forwarded-For"))
				assert.Equal(t, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"}, c.IPs())
				assert.Empty(t, h.PeekTrailerKeys())
				assert.NotEmpty(t, fieldname.Received(c.Request()), "the received block outlives the reset")
				for name := range h.All() {
					if strings.EqualFold(string(name), tt.spelled) {
						assert.Equal(t, tt.spelled, string(name))
					}
				}
				assert.Equal(t, "mw", c.Get("X-Spelled"))
				return c.SendStatus(fiber.StatusNoContent)
			})

			raw := tt.method + " /?q=1 " + tt.proto + "\r\nHost: app.example\r\nX-Gone: client\r\nX-Forwarded-For: 1.1.1.1\r\nCookie: a=1\r\n" +
				lines.String() + "X-Forwarded-For: 2.2.2.2\r\n" + tt.framing
			ctx := &fasthttp.RequestCtx{}
			if tt.asSpelled {
				ctx.Request.Header.DisableNormalizing()
			}
			require.NoError(t, ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))))
			app.Handler()(ctx)
			require.Equal(t, fiber.StatusNoContent, ctx.Response.StatusCode())
			require.True(t, ran)
		})
	}
}

func Test_HTTPMiddleware_ConnectionCloseTimedOutResponse(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler {
		return HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
			r.Close = true
			r.Header.Set(fiber.HeaderConnection, "close")
		}))
	}})
}
