package adaptor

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
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/etag"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/webdav"
)

// laterKey names a value that a middleware stores with c.Locals after the handler behind it flushed.
type laterKey int

// adaptedRegistrations mount h on /stream/* through each way Fiber adapts a net/http handler.
var adaptedRegistrations = map[string]func(app *fiber.App, h http.Handler){
	"HTTPHandler":            func(app *fiber.App, h http.Handler) { app.All("/stream/*", HTTPHandler(h)) },
	"HTTPHandlerFunc":        func(app *fiber.App, h http.Handler) { app.All("/stream/*", HTTPHandlerFunc(h.ServeHTTP)) },
	"HTTPHandlerWithContext": func(app *fiber.App, h http.Handler) { app.All("/stream/*", HTTPHandlerWithContext(h)) },
	"HTTPMiddleware": func(app *fiber.App, h http.Handler) {
		app.All("/stream/*", HTTPMiddleware(func(http.Handler) http.Handler { return h }))
	},
	"direct": func(app *fiber.App, h http.Handler) { app.All("/stream/*", h) },
}

// Test_HTTPHandler_FlushedHandlerReadsContextWhileLocalsChange pins that a handler that flushed reads the values its
// request context held when it started, while the middleware in front of it stores more with c.Locals: the request
// context must not read the user values of the request, which that goroutine changes. The first read of the loop is
// unordered with those writes, so go test -race reports a handler that reads them.
func Test_HTTPHandler_FlushedHandlerReadsContextWhileLocalsChange(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			written := make(chan struct{})
			type reading struct{ earlier, later any }
			readings := make(chan reading, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals(earlierKey("a"), "v1")
				err := c.Next() // returns once the handler flushed
				for i := range 32 {
					c.Locals(laterKey(i), i)
				}
				close(written)
				return err
			})
			register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.WriteString(w, "first chunk\n")
				assert.NoError(t, err)
				assert.NoError(t, http.NewResponseController(w).Flush())
				for {
					earlier := r.Context().Value(earlierKey("a"))
					select {
					case <-written:
						readings <- reading{earlier: earlier, later: r.Context().Value(laterKey(0))}
						return
					default:
					}
				}
			}))

			resp := apptest.Do(t, app, "/stream/x")
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, "first chunk\n", apptest.Body(t, resp))
			// what was stored before the handler started is there, what was stored after it is not
			require.Equal(t, reading{earlier: "v1"}, apptest.Recv(t, readings, 10*time.Second))
		})
	}
}

// Test_HTTPHandler_FlushedHandlerWithContextDerivedFromCtx pins that a c.Context() derived from c, as
// context.WithValue(c, k, v) is, does not lead the request context back to the request's user values: c reads them as
// they are now, and those of another request once it went back to the pool. A key the locals lacked when the handler
// started reads as nil, which go test -race checks with the loop's first read.
func Test_HTTPHandler_FlushedHandlerWithContextDerivedFromCtx(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			written := make(chan struct{})
			type reading struct{ earlier, later, derived any }
			readings := make(chan reading, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.SetContext(context.WithValue(c, ctxKey{}, "derived"))
				c.Locals(earlierKey("a"), "v1")
				err := c.Next() // returns once the handler flushed
				for i := range 32 {
					c.Locals(laterKey(i), i)
				}
				close(written)
				return err
			})
			register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.WriteString(w, "first chunk\n")
				assert.NoError(t, err)
				assert.NoError(t, http.NewResponseController(w).Flush())
				for {
					later := r.Context().Value(laterKey(0))
					select {
					case <-written:
						readings <- reading{earlier: r.Context().Value(earlierKey("a")), later: later, derived: r.Context().Value(ctxKey{})}
						return
					default:
					}
				}
			}))

			resp := apptest.Do(t, app, "/stream/x")
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, "first chunk\n", apptest.Body(t, resp))
			// the values of such a context are not handed on, as the request's would be read with them
			require.Equal(t, reading{earlier: "v1"}, apptest.Recv(t, readings, 10*time.Second))
		})
	}
}

// errBoom is the value a handler panics with.
var errBoom = errors.New("boom")

// Test_HTTPHandler_PanicReachesErrorHandler pins that a panic in an adapted handler is recovered, as net/http's server
// recovers one, and answered by the ErrorHandler with an error that keeps the panic value and its stack, rather than
// taking the process down, which it did with no recover middleware installed. The default error handler answers it
// with a 500, or with the status of a *fiber.Error the handler panicked with, as it answers a panic the recover
// middleware caught in a Fiber handler, and with the message of the panic's error, not of its value, either way.
func Test_HTTPHandler_PanicReachesErrorHandler(t *testing.T) {
	t.Parallel()
	for value, tc := range map[string]struct {
		panics any
		status int
	}{
		"an error":      {panics: errBoom, status: fiber.StatusInternalServerError},
		"a fiber error": {panics: fiber.ErrUnauthorized, status: fiber.StatusUnauthorized},
		"another value": {panics: "boom", status: fiber.StatusInternalServerError},
	} {
		for name, register := range adaptedRegistrations {
			t.Run(value+", "+name, func(t *testing.T) {
				t.Parallel()
				handled := make(chan error, 1)
				app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
					handled <- err
					return fiber.DefaultErrorHandler(c, err)
				}})
				register(app, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(tc.panics) }))

				apptest.ExpectBody(t, app, "/stream/x", tc.status, "net/http handler panicked")
				err := apptest.Recv(t, handled, 10*time.Second)
				if cause, isError := tc.panics.(error); isError {
					require.ErrorIs(t, err, cause)
				} else {
					require.EqualError(t, errors.Unwrap(err), "boom", "the error is made of the value")
				}
				var withStack interface{ Stack() []byte }
				require.ErrorAs(t, err, &withStack)
				require.Contains(t, string(withStack.Stack()), "context_test.go", "the stack is the handler's")
			})
		}
	}
}

// Test_HTTPHandler_PanicAfterFlushCutsTheStream pins that a handler that panics once it flushed has its stream cut,
// as net/http's server cuts it, so the client cannot take what it got for the whole response.
func Test_HTTPHandler_PanicAfterFlushCutsTheStream(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/stream", func(w http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(w, "first chunk\n")
		assert.NoError(t, err)
		assert.NoError(t, http.NewResponseController(w).Flush())
		panic(errBoom)
	})
	_, err := app.Test(apptest.Req(fiber.MethodGet, "/stream"))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the stream should end cut, not complete")
}

// Test_HTTPHandler_AbortHandlerAborts pins that a panic with http.ErrAbortHandler still ends the exchange without a
// response, as under net/http, rather than being answered for as a panic.
func Test_HTTPHandler_AbortHandlerAborts(t *testing.T) {
	t.Parallel()
	handled := make(chan error, 1)
	app := fiber.New(fiber.Config{ErrorHandler: func(_ fiber.Ctx, err error) error {
		handled <- err
		return nil
	}})
	app.Get("/abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	_, err := app.Test(apptest.Req(fiber.MethodGet, "/abort"))
	require.Error(t, err, "the exchange should end without a response")
	require.Empty(t, handled, "an aborted exchange is not answered")
}

// Test_HTTPHandler_ReverseProxyAborts pins that httputil.ReverseProxy cuts its response off when that of the upstream
// breaks off, as under net/http, rather than sending the part that arrived as a complete one.
func Test_HTTPHandler_ReverseProxyAborts(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream/declared" {
			w.Header().Set(fiber.HeaderContentLength, "1000")
		}
		fmt.Fprint(w, "part")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	for name, register := range adaptedRegistrations {
		for _, path := range []string{"/stream/declared", "/stream/chunked"} {
			t.Run(name+path, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				register(app, httputil.NewSingleHostReverseProxy(target))
				resp, err := app.Test(apptest.Req(fiber.MethodGet, path))
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
				}
				require.Error(t, err, "the response should end cut, not complete")
				require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
			})
		}
	}
}

// Test_HTTPHandler_EndsBeforeItsLength pins that the client of a handler that has written less than it declared notices, as
// under net/http, also behind a middleware that reads the whole response, and that none of these stores the part.
func Test_HTTPHandler_EndsBeforeItsLength(t *testing.T) {
	t.Parallel()
	whole := strings.Repeat("a row;", 17<<10)
	part, most := whole[:len(whole)/4], whole[:len(whole)/10*9]
	for name, inFront := range map[string]func() fiber.Handler{
		"alone":       func() fiber.Handler { return func(c fiber.Ctx) error { return c.Next() } },
		"cache":       func() fiber.Handler { return cache.New(cache.Config{Methods: []string{fiber.MethodPost}}) },
		"compress":    func() fiber.Handler { return compress.New() },
		"etag":        func() fiber.Handler { return etag.New() },
		"idempotency": func() fiber.Handler { return idempotency.New() },
	} {
		for _, coding := range []string{"identity", "gzip"} {
			for how, body := range map[string][]string{
				"nothing": nil, "held": {part}, "longer than held": {most}, "flushed": {part, ""}, "written once flushed": {"", part},
			} {
				t.Run(name+", "+coding+", "+how, func(t *testing.T) {
					t.Parallel()
					var again atomic.Bool
					app := fiber.New()
					app.Post("/", inFront(), HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(len(whole)))
						if again.Swap(true) {
							body = []string{whole}
						}
						for i, piece := range body {
							if i > 0 {
								assert.NoError(t, http.NewResponseController(w).Flush())
							}
							if piece != "" {
								_, err := io.WriteString(w, piece)
								assert.NoError(t, err)
							}
						}
					}))
					ln := apptest.Serve(t, app)
					read := func() (string, error) {
						conn := apptest.Dial(t, ln)
						_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\n"+
							"Accept-Encoding: "+coding+"\r\nX-Idempotency-Key: 00000000-0000-0000-0000-000000000000\r\n\r\n")
						require.NoError(t, err)
						resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
						require.NoError(t, err)
						defer resp.Body.Close() //nolint:errcheck // read to its end
						require.Equal(t, fiber.StatusOK, resp.StatusCode)
						// conventions:ignore body-read: the client has to notice that it breaks off
						got, err := io.ReadAll(resp.Body)
						if err == nil && resp.Header.Get(fiber.HeaderContentEncoding) == "gzip" {
							got, err = fasthttp.AppendGunzipBytes(nil, got)
						}
						return string(got), err
					}
					_, err := read()
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
					got, err := read()
					require.NoError(t, err)
					require.Equal(t, whole, got)
				})
			}
		}
	}
}

// Test_HTTPHandler_ServerContextKey pins that the context of a handler holds a value for the server only while there is
// a response to cut off, whether the app shuts down or not: not after the flush of one without a body, nor once the
// handler returned.
func Test_HTTPHandler_ServerContextKey(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			contexts, atEnd := make(chan context.Context, 1), make(chan any, 1)
			app := fiber.New()
			register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := r.Context()
				assert.NotNil(t, ctx.Value(http.ServerContextKey))
				contexts <- ctx
				switch {
				case r.Method == http.MethodHead:
					assert.NoError(t, http.NewResponseController(w).Flush())
				case r.URL.Path == "/stream/shutdown":
					<-ctx.Done()
				default:
					return
				}
				atEnd <- ctx.Value(http.ServerContextKey)
			}))
			ln := apptest.Serve(t, app)
			request := func(line string) context.Context {
				_, err := io.WriteString(apptest.Dial(t, ln), line+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
				require.NoError(t, err)
				return apptest.Recv(t, contexts, 10*time.Second)
			}

			returned := request("GET /stream/")
			<-returned.Done()
			require.Nil(t, returned.Value(http.ServerContextKey))
			flushed := request("HEAD /stream/")
			require.Nil(t, apptest.Recv(t, atEnd, 10*time.Second))

			request("GET /stream/shutdown")
			require.NoError(t, app.Shutdown())
			require.NotNil(t, apptest.Recv(t, atEnd, 10*time.Second))
			require.Nil(t, returned.Value(http.ServerContextKey))
			require.Nil(t, flushed.Value(http.ServerContextKey))
		})
	}
}

// Test_HTTPHandler_PanicBehindTimeout pins that the panic of a handler behind timeout.New reaches the ErrorHandler as
// the handler's own, with its value, rather than as the timeout middleware's recovered panic.
func Test_HTTPHandler_PanicBehindTimeout(t *testing.T) {
	t.Parallel()
	handled := make(chan error, 1)
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		handled <- err
		return fiber.DefaultErrorHandler(c, err)
	}})
	app.Get("/panic", timeout.New(HTTPHandlerFunc(func(http.ResponseWriter, *http.Request) { panic(errBoom) }),
		timeout.Config{Timeout: 10 * time.Second}))
	apptest.Expect(t, app, "/panic", fiber.StatusInternalServerError)
	require.ErrorIs(t, apptest.Recv(t, handled, 10*time.Second), errBoom)
}

// Test_HTTPHandler_PathValuesAndPattern pins that each adaptation gives the handler the route's params as path values,
// decoded as net/http decodes them, and, but for HTTPMiddleware, the route's path as the pattern.
func Test_HTTPHandler_PathValuesAndPattern(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := fmt.Fprintf(w, "%q %q %q", r.PathValue("*"), r.PathValue("*1"), r.Pattern)
				assert.NoError(t, err)
			}))
			pattern := "/stream/*"
			if name == "HTTPMiddleware" {
				pattern = "" // the route that serves the request is not chosen yet
			}
			apptest.ExpectBody(t, app, "/stream/a%20b/c", fiber.StatusOK, fmt.Sprintf("%q %q %q", "a b/c", "a b/c", pattern))
		})
	}
}

// Test_HTTPHandler_PathValuesDecodedOnce pins that a path value reads as ServeMux reads it, decoded once, whether the
// router kept the escapes of the path or decoded them (UnescapePath).
func Test_HTTPHandler_PathValuesDecodedOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		target, want string
		unescape     bool
	}{
		{target: "/users/a%20b", want: "a b"},
		{target: "/users/a%20b", want: "a b", unescape: true},
		{target: "/users/%c3%a9", want: "é"},
		{target: "/users/%C3%A9", want: "é", unescape: true},
		{target: "/users/a+b", want: "a+b"},
		{target: "/users/a%2Bb", want: "a+b", unescape: true},
		{target: "/users/%2570", want: "%70"},
		{target: "/users/%2570", want: "%70", unescape: true},
		{target: "/files/x%20y/z", want: "x y/z"},
		{target: "/files/x%20y/z", want: "x y/z", unescape: true},
		{target: "/files/a/long/path/to/some%20file/in/a/deep/tree.txt", want: "a/long/path/to/some file/in/a/deep/tree.txt"},
		{target: "/opt", want: ""},
	} {
		t.Run(fmt.Sprintf("%s/unescape=%v", tc.target, tc.unescape), func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{UnescapePath: tc.unescape})
			h := HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.WriteString(w, r.PathValue("id")+r.PathValue("*"))
				assert.NoError(t, err)
			})
			app.Get("/users/:id", h)
			app.Get("/files/*", h)
			app.Get("/opt/:id?", h)
			apptest.ExpectBody(t, app, tc.target, fiber.StatusOK, tc.want)
		})
	}
}

// Test_HTTPHandler_PathValuesOfGroupRoute pins the names a route's params are handed on under, the group's
// included, and the "+" that c.Params reads the first plus parameter under as well.
func Test_HTTPHandler_PathValuesOfGroupRoute(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Group("/orgs/:org").Get("/repos/:repo/files/+", HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintf(w, "%s|%s|%s|%s|%s", r.PathValue("org"), r.PathValue("repo"), r.PathValue("+"), r.PathValue("+1"), r.Pattern)
		assert.NoError(t, err)
	}))
	apptest.ExpectBody(t, app, "/orgs/gofiber/repos/fiber/files/a/b", fiber.StatusOK,
		"gofiber|fiber|a/b|a/b|/orgs/:org/repos/:repo/files/+")
}

// Test_HTTPMiddleware_PathValuesOfItsRoute pins that a middleware is given the params of the route it is mounted on
// but no pattern: the route that serves the request is not chosen yet, as for a middleware in front of a ServeMux.
func Test_HTTPMiddleware_PathValuesOfItsRoute(t *testing.T) {
	t.Parallel()
	seen := make(chan string, 1)
	app := fiber.New()
	app.Use("/orgs/:org", HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen <- fmt.Sprintf("%s|%q", r.PathValue("org"), r.Pattern)
			next.ServeHTTP(w, r)
		})
	}))
	app.Get("/orgs/:org/repos", func(c fiber.Ctx) error { return c.SendString("repos of " + c.Params("org")) })
	apptest.ExpectBody(t, app, "/orgs/gofiber/repos", fiber.StatusOK, "repos of gofiber")
	require.Equal(t, `gofiber|""`, apptest.Recv(t, seen, 10*time.Second))
}

// Test_HTTPHandler_MountedServeMuxRoutes pins that a ServeMux mounted on a route routes the request as it would on its
// own: its pattern and path values stand over those the route hands on, and the route's own params stay readable.
func Test_HTTPHandler_MountedServeMuxRoutes(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/{name}/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintf(w, "%s|%s|%s|%s", r.PathValue("id"), r.PathValue("name"), r.PathValue("org"), r.Pattern)
		assert.NoError(t, err)
	})
	app := fiber.New()
	app.Use("/orgs/:org", mux)
	apptest.ExpectBody(t, app, "/orgs/acme/items/7", fiber.StatusOK, "7|acme|acme|GET /orgs/{name}/items/{id}")
}

// Test_HTTPHandler_RequestContextCarriesFiberContext pins that the handler's request context answers with c.Locals,
// then with the values of c.Context(), but not its deadline or cancellation (see
// Test_HTTPHandler_StreamOutlivesCancelingMiddleware), and with the address the request arrived at, as net/http's
// server sets it.
func Test_HTTPHandler_RequestContextCarriesFiberContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	deadline := time.Now().Add(-time.Minute)
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals(earlierKey("a"), "local")
				ctx, cancel := context.WithDeadline(context.WithValue(c.Context(), ctxKey{}, "span"), deadline)
				defer cancel()
				c.SetContext(ctx)
				return c.Next()
			})
			register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := r.Context()
				got, ok := ctx.Deadline()
				addr, isAddr := ctx.Value(http.LocalAddrContextKey).(net.Addr)
				_, err := fmt.Fprintf(w, "%v|%v|%v|%v|%v|%v", ctx.Value(earlierKey("a")), ctx.Value(ctxKey{}), ok && got.Equal(deadline),
					ctx.Err(), isAddr, addr)
				assert.NoError(t, err)
			}))
			apptest.ExpectBody(t, app, "/stream/x", fiber.StatusOK, "local|span|false|<nil>|true|0.0.0.0:0")
		})
	}
}

// Test_HTTPHandler_StreamOutlivesCancelingMiddleware pins that a handler that flushed keeps its request context once
// the Fiber handlers in front of it returned, although a middleware cancels its c.Context() as c.Next() returns, as
// timeout.New does once its handler returned: a net/http server ends it only once the client has left.
func Test_HTTPHandler_StreamOutlivesCancelingMiddleware(t *testing.T) {
	t.Parallel()
	setups := map[string]func(app *fiber.App, h http.Handler){
		"timeout.New": func(app *fiber.App, h http.Handler) {
			app.All("/stream/*", timeout.New(HTTPHandler(h), timeout.Config{Timeout: 10 * time.Second}))
		},
	}
	for name, register := range adaptedRegistrations {
		setups["cancel on return/"+name] = func(app *fiber.App, h http.Handler) {
			app.Use(func(c fiber.Ctx) error {
				ctx, cancel := context.WithCancel(c.Context())
				defer cancel()
				c.SetContext(ctx)
				return c.Next()
			})
			register(app, h)
		}
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			unwound, ended := make(chan struct{}), make(chan error, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next() // returns once the handler flushed and the middleware behind canceled its context
				close(unwound)
				return err
			})
			setup(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.WriteString(w, "first chunk\n")
				assert.NoError(t, err)
				assert.NoError(t, http.NewResponseController(w).Flush())
				select {
				case <-unwound:
				case <-time.After(10 * time.Second):
				}
				ended <- r.Context().Err()
				_, err = io.WriteString(w, "last chunk\n")
				assert.NoError(t, err)
			}))
			resp := apptest.Do(t, app, "/stream/x")
			require.Equal(t, "first chunk\nlast chunk\n", apptest.Body(t, resp))
			require.NoError(t, apptest.Recv(t, ended, 10*time.Second), "the stream was ended with the middleware's context")
		})
	}
}

// Test_HTTPHandler_RequestContextEndsOnShutdown pins that, where c.Context() cannot be canceled, the handler's
// request context ends when the server shuts down, as the RequestCtx it stands in for did, so that a streaming loop
// waiting on it returns.
func Test_HTTPHandler_RequestContextEndsOnShutdown(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			waiting, ended := make(chan struct{}), make(chan error, 1)
			app := fiber.New()
			register(app, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(waiting)
				select {
				case <-r.Context().Done():
					ended <- r.Context().Err()
				case <-time.After(10 * time.Second):
					ended <- errors.New("the shutdown did not reach the handler")
				}
			}))
			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := io.WriteString(conn, "GET /stream/x HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)
			apptest.Recv(t, waiting, 10*time.Second, "the handler did not start")
			require.NoError(t, app.Shutdown())
			require.ErrorIs(t, apptest.Recv(t, ended, 10*time.Second), context.Canceled)
		})
	}
}

// Test_HTTPHandler_GoesOnWithoutItsClient pins that a handler goes on after its client has left over HTTP/2 if a middleware
// stores the response or counts the request by it. Others would get what a handler answers that was stopped, and a client
// could leave to have its requests counted as failed.
func Test_HTTPHandler_GoesOnWithoutItsClient(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		middleware fiber.Handler
		method     string
		want       int
	}{
		"cache":       {method: fiber.MethodGet, middleware: cache.New(), want: fiber.StatusOK},
		"idempotency": {method: fiber.MethodPost, middleware: idempotency.New(), want: fiber.StatusOK},
		"limiter, failed": {
			method: fiber.MethodGet, middleware: limiter.New(limiter.Config{Max: 1, SkipFailedRequests: true}),
			want: fiber.StatusTooManyRequests,
		},
		"limiter, successful": {
			method: fiber.MethodGet, middleware: limiter.New(limiter.Config{Max: 1, SkipSuccessfulRequests: true}),
			want: fiber.StatusOK,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			started, returned, clientLeft := make(chan struct{}), make(chan struct{}, 2), make(chan (<-chan struct{}), 2)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				defer func() { returned <- struct{}{} }()
				clientLeft <- requesthold.ClientLeft(c.RequestCtx())
				return c.Next()
			}, tc.middleware)
			var once sync.Once
			app.All("/", HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				once.Do(func() { close(started); <-<-clientLeft })
				if r.Context().Err() != nil {
					w.WriteHeader(http.StatusNotFound) // which the cache stores, too
				}
			}))
			target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
			send := func(ctx context.Context) (*http.Response, error) {
				req, err := http.NewRequestWithContext(ctx, tc.method, target, http.NoBody)
				require.NoError(t, err)
				req.Header.Set("X-Idempotency-Key", "00000000-0000-0000-0000-000000000000")
				return client.Do(req)
			}
			ctx, cancel := context.WithCancel(t.Context())
			go func() { <-started; cancel() }()
			_, err := send(ctx)
			require.ErrorIs(t, err, context.Canceled)
			apptest.Recv(t, returned, 5*time.Second, "the handler did not go on")

			resp, err := send(t.Context())
			require.NoError(t, err)
			apptest.Body(t, resp)
			require.Equal(t, tc.want, resp.StatusCode)
		})
	}
}

// Test_HTTPHandler_GoesOnDuringShutdown pins that the idempotency middleware lets a handler finish when the server shuts down.
// Every retry would be given what one answers that was stopped, by the next instance as well.
func Test_HTTPHandler_GoesOnDuringShutdown(t *testing.T) {
	t.Parallel()
	storage := new(storagetest.Memory)
	started, goesOn := make(chan struct{}), make(chan struct{})
	newApp := func() *fiber.App {
		app := fiber.New()
		app.Post("/", idempotency.New(idempotency.Config{Storage: storage}), HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-goesOn
			fmt.Fprint(w, r.Context().Err())
		}))
		return app
	}
	req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader("X-Idempotency-Key", "00000000-0000-0000-0000-000000000000"))
	old := newApp()
	conn := apptest.Dial(t, apptest.Serve(t, old, fiber.ListenConfig{DisableStartupMessage: true}))
	require.NoError(t, req.Write(conn))
	apptest.Recv(t, started, 10*time.Second, "the handler did not start")
	go func() { <-old.ShutdownSignal(); close(goesOn) }()
	require.NoError(t, old.Shutdown())

	apptest.ExpectBody(t, newApp(), req, fiber.StatusOK, "<nil>")
}

// Test_HTTPHandler_LongerThanHeld pins that a body that is longer than what is held in memory, or than the handler has declared,
// arrives whole over HTTP/2, however the handler writes it.
func Test_HTTPHandler_LongerThanHeld(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("a row;", 30<<10)
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		body    string
	}{
		"in pieces": {body: body, handler: func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "rows.txt", time.Time{}, strings.NewReader(body))
		}},
		"at once": {body: body, handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(len(body)))
			_, err := io.WriteString(w, body)
			assert.NoError(t, err)
			assert.Equal(t, strconv.Itoa(len(body)), w.Header().Get(fiber.HeaderContentLength))
		}},
		"than declared": {body: "a row", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fiber.HeaderContentLength, "1")
			_, err := io.WriteString(w, "a row")
			assert.NoError(t, err)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", tc.handler)
			target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
			resp, err := client.Get(target) //nolint:noctx // the test ends it
			require.NoError(t, err)
			require.Equal(t, int64(len(tc.body)), resp.ContentLength)
			require.Equal(t, tc.body, apptest.Body(t, resp))
		})
	}
}

// Test_HTTPHandler_GoesOnBehindAnotherAnswer pins that a client is not kept waiting for a handler that has flushed and goes on
// if a middleware in front answers in its place, as combine.Any does, or ends the request. A shutdown does wait for it.
func Test_HTTPHandler_GoesOnBehindAnotherAnswer(t *testing.T) {
	t.Parallel()
	for name, inFront := range map[string]fiber.Handler{
		"answers": func(c fiber.Ctx) error { return errors.Join(c.Next(), c.SendString("ok")) },
		"drops":   func(c fiber.Ctx) error { return errors.Join(c.Next(), c.Drop()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, goesOn := fiber.New(), make(chan struct{})
			app.Get("/", inFront, HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // the test notices
				<-goesOn
			}))
			app.Hooks().OnPostShutdown(func(error) error {
				select {
				case <-goesOn:
				default:
					t.Error("the shutdown did not wait for the handler")
				}
				return nil
			})
			target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
			defer time.AfterFunc(200*time.Millisecond, func() { close(goesOn) }) // during the shutdown

			resp, err := client.Get(target) //nolint:noctx // the client has a timeout
			if name == "drops" {
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "ok", apptest.Body(t, resp))
		})
	}
}

// Test_HTTPHandler_RequestContextEndsWithTheHandler pins that the handler's request context ends when the handler
// returns, as a net/http server ends it, so that a goroutine the handler left waiting on it returns too, and that it
// stays canceled once the server has shut down. The channel fasthttp's server closes then is gone once the shutdown is
// done, and with it the error of the RequestCtx: the context package panics, on a goroutine nothing can recover, over a
// parent that is done without an error.
func Test_HTTPHandler_RequestContextEndsWithTheHandler(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		for _, flushes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/flushes=%v", name, flushes), func(t *testing.T) {
				t.Parallel()
				running, left := make(chan error, 1), make(chan error, 1)
				contexts := make(chan context.Context, 1)
				app := fiber.New()
				register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if flushes {
						assert.NoError(t, http.NewResponseController(w).Flush())
					}
					ctx := r.Context()
					go func() {
						<-ctx.Done()
						left <- ctx.Err()
					}()
					running <- ctx.Err()
					contexts <- ctx
				}))
				conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
				_, err := io.WriteString(conn, "GET /stream/x HTTP/1.1\r\nHost: example.com\r\n\r\n")
				require.NoError(t, err)
				require.NoError(t, apptest.Recv(t, running, 10*time.Second, "the handler did not run"))
				require.ErrorIs(t, apptest.Recv(t, left, 10*time.Second, "the goroutine the handler left still waits"), context.Canceled)

				require.NoError(t, app.Shutdown())
				require.ErrorIs(t, apptest.Recv(t, contexts, 10*time.Second).Err(), context.Canceled)
			})
		}
	}
}

// Test_HTTPHandler_RequestContextEndsWithAFlushWithoutBody pins that a handler that flushed a response without a body is
// told to stop, by its request context and by the error of what it goes on writing: the server waits for it before it
// reads the next request of the connection, so a stream of events would hold both for good.
func Test_HTTPHandler_RequestContextEndsWithAFlushWithoutBody(t *testing.T) {
	t.Parallel()
	for how, register := range adaptedRegistrations {
		for _, tc := range []struct {
			method string
			status int
		}{
			{method: fiber.MethodHead, status: fiber.StatusOK},
			{method: fiber.MethodGet, status: fiber.StatusNoContent},
			{method: fiber.MethodGet, status: fiber.StatusNotModified},
		} {
			t.Run(fmt.Sprintf("%s/%s %d", how, tc.method, tc.status), func(t *testing.T) {
				t.Parallel()
				ended := make(chan error, 1)
				app := fiber.New()
				register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					rc := http.NewResponseController(w)
					assert.NoError(t, rc.Flush())
					_, err := io.WriteString(w, "data: tick\n\n")
					assert.ErrorIs(t, err, http.ErrBodyNotAllowed)
					assert.ErrorIs(t, rc.Flush(), http.ErrBodyNotAllowed)
					<-r.Context().Done()
					ended <- r.Context().Err()
				}))
				conn := apptest.Dial(t, apptest.Serve(t, app))
				br := bufio.NewReader(conn)
				for range 2 {
					_, err := io.WriteString(conn, tc.method+" /stream/a HTTP/1.1\r\nHost: example.com\r\n\r\n")
					require.NoError(t, err)
					require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "the handler was not told to stop"), context.Canceled)
					resp, err := http.ReadResponse(br, &http.Request{Method: tc.method})
					require.NoError(t, err)
					require.Equal(t, tc.status, resp.StatusCode)
				}
			})
		}
	}
}

// Test_HTTPHandler_FailedHijack pins that the request ends if its handler could not take the connection over, here as its time was
// over.
func Test_HTTPHandler_FailedHijack(t *testing.T) {
	t.Parallel()
	hijacked, ended := make(chan error, 1), make(chan struct{})
	app := fiber.New()
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		defer close(ended)
		<-c.Context().Done()
		for !c.IsAbandoned() {
			time.Sleep(time.Millisecond)
		}
		return c.Next()
	}, timeout.Config{Timeout: 10 * time.Millisecond}), HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _, err := http.NewResponseController(w).Hijack()
		hijacked <- err
	}))
	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	require.NoError(t, apptest.Req(fiber.MethodGet, "/").Write(conn))
	require.Error(t, apptest.Recv(t, hijacked, 5*time.Second))
	apptest.Recv(t, ended, 5*time.Second, "the handler waits for the adaptor, which waits for the handler")
}

// Test_HTTPHandler_HijackedHandlerOutlivesShutdown pins that the request context of a handler that hijacked the
// connection ends with the shutdown, not before, and stays canceled once that is done, which does not wait for that
// handler. What the handler still writes to its ResponseWriter is dropped.
func Test_HTTPHandler_HijackedHandlerOutlivesShutdown(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			running, after, shutDown := make(chan error, 1), make(chan error, 1), make(chan struct{})
			returned := make(chan struct{})
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { defer close(returned); return c.Next() })
			register(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if !assert.NoError(t, err) {
					return
				}
				apptest.Recv(t, returned, 10*time.Second)
				_, err = io.WriteString(w, "for nobody")
				running <- errors.Join(err, r.Context().Err())
				select {
				case <-shutDown:
				case <-time.After(10 * time.Second):
				}
				after <- r.Context().Err()
				assert.NoError(t, conn.Close())
			}))
			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := io.WriteString(conn, "GET /stream/x HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)
			require.NoError(t, apptest.Recv(t, running, 10*time.Second, "the handler did not hijack"))
			require.NoError(t, app.Shutdown())
			close(shutDown)
			require.ErrorIs(t, apptest.Recv(t, after, 10*time.Second), context.Canceled)
		})
	}
}

// Test_HTTPHandler_WriteAfterHijack pins that a handler which has hijacked the connection can write to its ResponseWriter while the
// adaptor returns. It takes the race detector to fail.
func Test_HTTPHandler_WriteAfterHijack(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	for range 100 {
		done := make(chan struct{})
		require.NoError(t, HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			defer close(done)
			_, _, err := http.NewResponseController(w).Hijack()
			assert.NoError(t, err)
			w.Write([]byte("for nobody")) //nolint:errcheck // not needed
		})(apptest.Ctx(t, app)))
		<-done
	}
}

// Test_HTTPHandler_RequestContextAfterAShutdownThatGaveUp pins that an app that serves again after a shutdown that gave
// up waiting, as one does for a handler that ignores it, hands its handlers a context that has not ended, although
// fasthttp's server leaves the channel of its shutdown closed then, and that the next shutdown ends it.
func Test_HTTPHandler_RequestContextAfterAShutdownThatGaveUp(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entered, release := make(chan struct{}), make(chan struct{})
			running, ended := make(chan error, 1), make(chan error, 1)
			app := fiber.New()
			app.Get("/stuck", func(fiber.Ctx) error {
				close(entered)
				<-release
				return nil
			})
			register(app, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				running <- r.Context().Err()
				select {
				case <-r.Context().Done():
					ended <- r.Context().Err()
				case <-time.After(10 * time.Second):
					ended <- errors.New("the shutdown did not reach the handler")
				}
			}))

			// Also when the test fails: the shutdown that ends a run waits for /stuck.
			free := sync.OnceFunc(func() { close(release) })
			serve := func(request string) {
				ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
				t.Cleanup(free)
				_, err := io.WriteString(apptest.Dial(t, ln), request+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
				require.NoError(t, err)
			}
			serve("GET /stuck")
			apptest.Recv(t, entered, 10*time.Second, "the handler that ignores the shutdown did not start")
			require.ErrorIs(t, app.ShutdownWithTimeout(50*time.Millisecond), context.DeadlineExceeded)

			serve("GET /stream/x")
			require.NoError(t, apptest.Recv(t, running, 10*time.Second), "the context ended though the app serves again")
			free()
			require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
			require.ErrorIs(t, apptest.Recv(t, ended, 10*time.Second), context.Canceled)
		})
	}
}

// Test_HTTPHandler_RequestContextDuringShutdown pins that the request context of a handler that starts while the app
// shuts down has ended, which that tells from a shutdown that gave up: the shutdown waits for the handler, which may
// wait on its context.
func Test_HTTPHandler_RequestContextDuringShutdown(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			waiting, started := make(chan struct{}), make(chan error, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				close(waiting)
				<-c.RequestCtx().Done()
				return c.Next()
			})
			register(app, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { started <- r.Context().Err() }))
			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := io.WriteString(conn, "GET /stream/x HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)
			apptest.Recv(t, waiting, 10*time.Second, "the request did not arrive")
			require.NoError(t, app.Shutdown())
			require.ErrorIs(t, apptest.Recv(t, started, 10*time.Second), context.Canceled)
		})
	}
}

// Test_HTTPHandler_RemovesMultipartFiles pins that the temporary files of a form the handler parsed are removed once
// it returned, as net/http's server removes them: fasthttpadaptor removes those of the request it built, so the
// handler has to be given that request, with the context of its own set in place, and no copy.
func Test_HTTPHandler_RemovesMultipartFiles(t *testing.T) {
	t.Parallel()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "upload.txt")
	require.NoError(t, err)
	_, err = io.WriteString(part, "more than the one byte the form may keep in memory")
	require.NoError(t, err)
	require.NoError(t, form.Close())
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := make(chan string, 1)
			app := fiber.New()
			register(app, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				name := ""
				defer func() { files <- name }()
				if !assert.NoError(t, r.ParseMultipartForm(1)) {
					return
				}
				f, err := r.MultipartForm.File["file"][0].Open()
				if !assert.NoError(t, err) {
					return
				}
				if onDisk, ok := f.(*os.File); assert.True(t, ok, "the part should be in a temporary file") {
					name = onDisk.Name()
				}
				assert.NoError(t, f.Close())
			}))
			req := httptest.NewRequest(fiber.MethodPost, "/stream/x", bytes.NewReader(body.Bytes()))
			req.Header.Set(fiber.HeaderContentType, form.FormDataContentType())
			apptest.Expect(t, app, req, fiber.StatusOK)
			file := apptest.Recv(t, files, 10*time.Second)
			require.NotEmpty(t, file)
			_, err := os.Stat(file)
			require.ErrorIs(t, err, os.ErrNotExist, "the temporary file of the form is left behind")
		})
	}
}

// Test_HTTPMiddleware_CopiesOnlyWhatTheMiddlewareAdded pins that the values HTTPMiddleware copies onto c.Locals are
// those the middleware added to its request context, not those of c.Context() the adaptor put into it.
func Test_HTTPMiddleware_CopiesOnlyWhatTheMiddlewareAdded(t *testing.T) {
	t.Parallel()
	type userKey struct{}
	type middlewareKey struct{}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), userKey{}, "user"))
		return c.Next()
	})
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), middlewareKey{}, "middleware")))
		})
	}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(fmt.Sprintf("%v|%v", c.Locals(userKey{}), c.Locals(middlewareKey{})))
	})
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "<nil>|middleware")
}

// Test_HTTPMiddleware_RequestContextEndsBehindTheHandlers pins that the request context of a middleware lasts until the
// Fiber handlers behind it have returned, as a transaction the middleware began with it has to, and that these read the
// values the middleware added on a c.Context() that has not ended, although the middleware canceled its own.
func Test_HTTPMiddleware_RequestContextEndsBehindTheHandlers(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	var ctx context.Context
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx = r.Context()
			derived, cancel := context.WithCancel(context.WithValue(ctx, ctxKey{}, "span"))
			defer cancel()
			if r.URL.Path == "/" {
				next.ServeHTTP(w, r.WithContext(derived))
			}
		})
	}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(fmt.Sprintf("%v|%v|%v", c.Value(ctxKey{}), c.Context().Err(), ctx.Err()))
	})
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "span|<nil>|<nil>")
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	apptest.Expect(t, app, "/refused", fiber.StatusOK)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

// Test_FiberApp_ContextCarriesRequestContext pins that c.Context() holds the values of the net/http request's context,
// as a middleware in front stores them, whichever way the adaptor serves Fiber, and hands them on to a net/http handler
// the app adapts, but not its cancellation: a client that left is no timeout for timeout.New, which answers as its
// handler does.
func Test_FiberApp_ContextCarriesRequestContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	read := func(c fiber.Ctx) error {
		ctx := c.Context()
		return c.SendString(fmt.Sprintf("%v|%v", ctx.Value(ctxKey{}), ctx.Err()))
	}
	app := fiber.New()
	app.Get("/", read)
	app.Get("/timeout", timeout.New(read, timeout.Config{Timeout: 10 * time.Second}))
	app.Get("/adapted", HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintf(w, "%v|%v", r.Context().Value(ctxKey{}), r.Context().Err())
		assert.NoError(t, err)
	}))
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "span"))
	cancel() // as when the client left
	for _, tc := range []struct {
		h            http.Handler
		name, target string
	}{
		{name: "FiberApp", h: FiberApp(app), target: "/"},
		{name: "FiberApp behind timeout.New", h: FiberApp(app), target: "/timeout"},
		{name: "FiberApp to an adapted handler", h: FiberApp(app), target: "/adapted"},
		{name: "FiberHandlerFunc", h: FiberHandlerFunc(read), target: "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			tc.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, http.NoBody).WithContext(ctx))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "span|<nil>", rec.Body.String())
		})
	}
}

// closerContext is a request context that implements io.Closer, which a pooled ctx closes among its user values.
type closerContext struct {
	context.Context //nolint:containedctx // the context is the request's, which the test checks is not closed
	closed          *atomic.Int32
}

func (c closerContext) Close() error {
	c.closed.Add(1)
	return nil
}

func Test_FiberApp_DoesNotCloseRequestContext(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	var closed atomic.Int32
	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody).WithContext(closerContext{Context: context.Background(), closed: &closed})
	rec := httptest.NewRecorder()
	FiberApp(app)(rec, req)
	require.Equal(t, "ok", rec.Body.String())
	require.Zero(t, closed.Load())
}

func Test_FiberApp_GETOnlyErrorHandlerReadsRequestContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	app := fiber.New(fiber.Config{
		GETOnly: true,
		ErrorHandler: func(c fiber.Ctx, _ error) error {
			return c.Status(fiber.StatusMethodNotAllowed).SendString(fmt.Sprint(c.Context().Value(ctxKey{})))
		},
	})
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, "span"))
	rec := httptest.NewRecorder()
	FiberApp(app)(rec, req)
	require.Equal(t, fiber.StatusMethodNotAllowed, rec.Code)
	require.Equal(t, "span", rec.Body.String())
}

// Test_FiberApp_Server pins what a net/http server hands the app through FiberApp: the context of its request, which
// holds the server, reaches c.Context(), and a TLS connection makes the request secure.
func Test_FiberApp_Server(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		_, hasServer := c.Context().Value(http.ServerContextKey).(*http.Server)
		return c.SendString(fmt.Sprintf("%s|%v", c.Scheme(), hasServer))
	})
	srv := httptest.NewTLSServer(FiberApp(app))
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Get(srv.URL)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "https|true", apptest.Body(t, resp))
}

// Test_ConvertRequest_RouteAndContext pins that the request ConvertRequest builds is given what an adapted handler's
// request is: the params of the route as path values, decoded once, its path as the pattern, which a middleware is
// not given, and a context that answers with c.Locals as they were, then with c.Context(), and never ends.
func Test_ConvertRequest_RouteAndContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	describe := func(c fiber.Ctx) (string, error) {
		c.Locals("local", "from-locals")
		c.SetContext(context.WithValue(c.Context(), ctxKey{}, "span"))
		r, err := ConvertRequest(c, true)
		if err != nil {
			return "", err
		}
		c.Locals("local", "changed")
		ctx := r.Context()
		return fmt.Sprintf("%s|%s|%s|%v|%v|%v|%v", r.PathValue("id"), r.PathValue("*"), r.Pattern, ctx.Value("local"),
			ctx.Value(ctxKey{}), ctx.Done() == nil, ctx.Err()), nil
	}
	app := fiber.New()
	app.Use("/mw/:id", func(c fiber.Ctx) error {
		desc, err := describe(c)
		if err != nil {
			return err
		}
		return c.SendString(desc)
	})
	app.Get("/users/:id/files/*", func(c fiber.Ctx) error {
		desc, err := describe(c)
		if err != nil {
			return err
		}
		return c.SendString(desc)
	})
	apptest.ExpectBody(t, app, "/users/a%20b/files/x/y", fiber.StatusOK, "a b|x/y|/users/:id/files/*|from-locals|span|true|<nil>")
	apptest.ExpectBody(t, app, "/mw/7/z", fiber.StatusOK, "7|||from-locals|span|true|<nil>")
}

// Test_HTTPHandler_WebDAV pins that the WebDAV handler of golang.org/x/net serves its methods through Use once the app
// takes them (RequestMethods), and that an app that does not answers them with 501 Not Implemented before any handler.
func Test_HTTPHandler_WebDAV(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600))
	dav := &webdav.Handler{Prefix: "/dav", FileSystem: webdav.Dir(dir), LockSystem: webdav.NewMemLS()}
	app := fiber.New(fiber.Config{RequestMethods: append(slices.Clone(fiber.DefaultMethods), "PROPFIND", "MKCOL")})
	app.Use("/dav", dav)
	resp := apptest.Expect(t, app, apptest.Req("PROPFIND", "/dav/", apptest.WithHeader("Depth", "1")), fiber.StatusMultiStatus)
	require.Contains(t, apptest.Body(t, resp), "<D:href>/dav/a.txt</D:href>")
	apptest.Expect(t, app, apptest.Req("MKCOL", "/dav/sub"), fiber.StatusCreated)
	apptest.ExpectBody(t, app, "/dav/a.txt", fiber.StatusOK, "hello")

	plain := fiber.New()
	plain.Use("/dav", dav)
	apptest.Expect(t, plain, apptest.Req("PROPFIND", "/dav/"), fiber.StatusNotImplemented)
}
