package adaptor

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/encryptcookie"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plainWriter hides the methods of another writer, Unwrap of it included.
type plainWriter struct{ http.ResponseWriter }

// unwrappingWriter is a writer that http.ResponseController looks through.
type unwrappingWriter struct{ plainWriter }

func (w unwrappingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Test_HTTPMiddleware_BuiltOnce pins that the net/http middleware is built once and not for each request, as it can keep a rate
// limiter there, and that its next still belongs to the request, whichever of the two arguments it replaces.
func Test_HTTPMiddleware_BuiltOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		call   func(next http.Handler, w http.ResponseWriter, r *http.Request)
		status int
	}{
		"as given": {status: fiber.StatusOK, call: http.Handler.ServeHTTP},
		"own context": {status: fiber.StatusOK, call: func(next http.Handler, w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(unwrappingWriter{plainWriter{w}}, r.WithContext(context.Background()))
		}},
		"own writer": {status: fiber.StatusOK, call: func(next http.Handler, w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(plainWriter{w}, r)
		}},
		"both": {status: fiber.StatusInternalServerError, call: func(next http.Handler, w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(plainWriter{w}, r.WithContext(context.Background()))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var built atomic.Int32
			app := fiber.New()
			app.Get("/:id", HTTPMiddleware(func(next http.Handler) http.Handler {
				built.Add(1)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tc.call(next, w, r) })
			}), func(c fiber.Ctx) error { return c.SendString(c.Params("id")) })
			for _, id := range []string{"1", "2"} {
				resp := apptest.Expect(t, app, "/"+id, tc.status)
				if body := apptest.Body(t, resp); tc.status == fiber.StatusOK {
					require.Equal(t, id, body)
				}
			}
			require.EqualValues(t, 1, built.Load())
		})
	}
}

// closer counts how often it was closed.
// Test_HTTPMiddleware_NextOfNestedApps pins that next leads to the handlers behind its own middleware if an app runs in the net/http
// middleware of another one, whose request is in its context, or the other way round.
func Test_HTTPMiddleware_NextOfNestedApps(t *testing.T) {
	t.Parallel()
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(plainWriter{w}, r) })
	}
	answer := func(body string) fiber.Handler { return func(c fiber.Ctx) error { return c.SendString(body) } }
	inner := fiber.New()
	inner.Get("/", HTTPMiddleware(wrap), answer("inner"))
	outer := fiber.New()
	outer.Get("/", HTTPMiddleware(func(http.Handler) http.Handler { return FiberApp(inner) }), answer("outer"))
	apptest.ExpectBody(t, outer, "/", fiber.StatusOK, "inner")

	outer = fiber.New()
	outer.Get("/", HTTPMiddleware(func(next http.Handler) http.Handler {
		between := fiber.New()
		between.Get("/", HTTPHandler(next))
		return FiberApp(between)
	}), answer("outer"))
	apptest.ExpectBody(t, outer, "/", fiber.StatusOK, "outer")
}

type closer struct {
	done   chan struct{} // closed with it, unless nil
	closed atomic.Int32
}

func (c *closer) Close() error {
	if c.closed.Add(1) == 1 && c.done != nil {
		close(c.done)
	}
	return nil
}

// Test_HTTPMiddleware_LeavesValuesOpen pins that what a net/http middleware has in its context, such as the *sql.DB of the program,
// is not closed with the request, as fasthttp closes the locals of its own, whatever runs behind the middleware.
func Test_HTTPMiddleware_LeavesValuesOpen(t *testing.T) {
	t.Parallel()
	type key struct{}
	hijack := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if assert.NoError(t, err) {
			assert.NoError(t, conn.Close())
		}
	}
	for name, tc := range map[string]struct {
		handler fiber.Handler
		after   http.HandlerFunc // what the middleware does once it has called next
		request string
	}{
		"handler":           {handler: func(c fiber.Ctx) error { return c.SendString("ok") }},
		"hijack after next": {handler: func(c fiber.Ctx) error { return c.SendString("ok") }, after: hijack},
		"stream": {handler: func(c fiber.Ctx) error {
			return c.SendStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString("ok") }) //nolint:errcheck // nobody reads it
		}},
		"net/http handler": {handler: HTTPHandlerFunc(func(http.ResponseWriter, *http.Request) {})},
		"flush":            {handler: HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) { assert.NoError(t, http.NewResponseController(w).Flush()) })},
		"hijack":           {handler: HTTPHandlerFunc(hijack)},
		"another":          {handler: HTTPMiddleware(func(next http.Handler) http.Handler { return next })},
		"event stream":     {handler: sse.New(sse.Config{Handler: func(_ fiber.Ctx, s *sse.Stream) error { return s.Event(sse.Event{Data: "ok"}) }})},
		"timeout":          {handler: timeout.New(func(c fiber.Ctx) error { <-c.Context().Done(); return nil }, timeout.Config{Timeout: time.Millisecond})},
		"refused":          {request: "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 100\r\n\r\n", handler: func(c fiber.Ctx) error { return c.Next() }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shared, own := new(closer), &closer{done: make(chan struct{})}
			app := fiber.New(fiber.Config{BodyLimit: 10})
			app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, shared)))
					if tc.after != nil {
						tc.after(w, r)
					}
				})
			}), func(c fiber.Ctx) error {
				if tc.after == nil { // which comes ahead of this handler
					assert.Same(t, shared, c.Locals(key{}))
				}
				c.Locals("own", own) // closed after it
				return c.Next()
			}, tc.handler)
			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			request := tc.request
			if request == "" {
				request = "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
			}
			_, err := io.WriteString(conn, request)
			require.NoError(t, err)
			go io.Copy(io.Discard, conn) //nolint:errcheck // the response is not looked at
			apptest.Recv(t, own.done, 5*time.Second, "the locals were not closed")
			require.Zero(t, shared.closed.Load())
		})
	}
}

// Test_HTTPMiddleware_ClosesOwnValues pins that a local of the request is closed with it though a net/http middleware has a value under
// the same key, which stays open.
func Test_HTTPMiddleware_ClosesOwnValues(t *testing.T) {
	t.Parallel()
	type key struct{}
	refuse := func(fiber.Ctx) error { return fiber.ErrUnauthorized }
	next := func(c fiber.Ctx) error { return c.Next() }
	for name, use := range map[string]func(store, share fiber.Handler) []any{
		"stored in front":  func(store, share fiber.Handler) []any { return []any{store, share} },
		"stored behind it": func(store, share fiber.Handler) []any { return []any{share, store} },
		"put back by combine.Any": func(store, share fiber.Handler) []any {
			return []any{store, combine.Any(combine.All(share, refuse), next)}
		},
		"stored after combine.Any has refused": func(store, share fiber.Handler) []any {
			return []any{combine.Any(combine.All(share, refuse), next), store}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shared, own := new(closer), &closer{done: make(chan struct{})}
			app := fiber.New()
			app.Use(use(func(c fiber.Ctx) error { c.Locals(key{}, own); return c.Next() }, HTTPMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, shared)))
				})
			}))...)
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
			apptest.Recv(t, own.done, 5*time.Second, "the local was not closed")
			require.EqualValues(t, 1, own.closed.Load())
			require.Zero(t, shared.closed.Load())
		})
	}
}

// Test_HTTPMiddleware_InheritedStream pins that a body stream which a handler in front has left on the response is not read for a
// cache in front, which asks for the whole response, if the net/http middleware writes nothing: the stream may never end.
func Test_HTTPMiddleware_InheritedStream(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		whole, body := requesthold.Whole(1<<20), strings.NewReader("stream")
		whole.Ask(c.RequestCtx())
		c.Response().SetBodyStream(body, -1)
		err := c.Next()
		assert.True(t, c.Response().IsBodyStream())
		assert.Equal(t, len("stream"), body.Len())
		return err
	}, HTTPMiddleware(func(next http.Handler) http.Handler { return next }), func(fiber.Ctx) error { return nil })
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "stream")
}

// Test_HTTPMiddleware_KeepsCookies pins that the handlers behind a net/http middleware get the cookies as the client sent them or as
// a middleware in front left them, with those that fasthttp does not read, unless the net/http middleware changes them.
func Test_HTTPMiddleware_KeepsCookies(t *testing.T) {
	t.Parallel()
	const sent = `a=1; b="x y"; c={"k":1}`
	add := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "d", Value: "2"}) }
	for name, tc := range map[string]struct {
		change func(r *http.Request)
		want   string
		more   int // other header fields
	}{
		"unchanged":                 {change: func(*http.Request) {}, want: sent},
		"unchanged, of many fields": {change: func(*http.Request) {}, want: sent, more: 100},
		"added":                     {change: add, want: sent + "; d=2"},
		"added, of many fields":     {change: add, want: sent + "; d=2", more: 100},
		"removed":                   {change: func(r *http.Request) { r.Header.Del(fiber.HeaderCookie) }},
		"set in lower case": {want: "a=2", change: func(r *http.Request) {
			r.Header = http.Header{"cookie": {"a=2"}}
		}},
		"added in lower case": {want: sent + "; d=2", change: func(r *http.Request) {
			r.Header["cookie"] = []string{"d=2"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", HTTPMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tc.change(r); next.ServeHTTP(w, r) })
			}), func(c fiber.Ctx) error { return c.SendString(c.Get(fiber.HeaderCookie)) })
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, sent))
			for i := range tc.more {
				req.Header.Set("X-"+strings.Repeat("a", i+1), "1")
			}
			apptest.ExpectBody(t, app, req, fiber.StatusOK, tc.want)
		})
	}

	t.Run("decrypted", func(t *testing.T) {
		t.Parallel()
		const value = `{"theme":"dark"}`
		config := encryptcookie.Config{Key: base64.StdEncoding.EncodeToString(make([]byte, 32))}
		app := fiber.New()
		app.Use(encryptcookie.New(config), HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.Cookies("prefs")) })
		encrypted, err := encryptcookie.EncryptCookie("prefs", value, config.Key)
		require.NoError(t, err)
		req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "prefs="+encrypted))
		apptest.ExpectBody(t, app, req, fiber.StatusOK, value)
	})
}

// Test_HTTPMiddleware_AbortsInFrontOfAFlush pins that a request ends whose net/http middleware aborts it once it has called next,
// if the net/http handler behind it flushes, and then waits for the end of its context. The shutdown would have waited for it.
func Test_HTTPMiddleware_AbortsInFrontOfAFlush(t *testing.T) {
	t.Parallel()
	for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r); panic(http.ErrAbortHandler) })
			}), HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // the request is over
				<-r.Context().Done()
			}))
			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			require.NoError(t, apptest.Req(method, "/").Write(conn))
			_, err := conn.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
			require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
		})
	}
}
