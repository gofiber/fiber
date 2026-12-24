package combine_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/combine"
)

// pass lets every request through.
func pass(c fiber.Ctx) error { return c.Next() }

// twice returns handler two times, as the handlers of a group.
func twice(handler fiber.Handler) []fiber.Handler { return []fiber.Handler{handler, handler} }

// refuse returns a method that refuses a request with a 401 and name as the body.
func refuse(name string) fiber.Handler {
	return func(c fiber.Ctx) error { return c.Status(fiber.StatusUnauthorized).SendString(name) }
}

// bindViews renders every template as the variables it is given.
type bindViews struct{}

func (bindViews) Load() error { return nil }

func (bindViews) Render(w io.Writer, _ string, bind any, _ ...string) error {
	_, err := fmt.Fprint(w, bind)
	return err //nolint:wrapcheck // the writer's own
}

// refusingValidator rejects every struct.
type refusingValidator struct{}

func (refusingValidator) Validate(any) error { return errors.New("invalid") }

// dump returns the response of app to req as it is sent, without the Date header.
func dump(tb testing.TB, app *fiber.App, req *http.Request) string {
	tb.Helper()
	resp := apptest.Do(tb, app, req)
	resp.Header.Del(fiber.HeaderDate)
	raw, err := httputil.DumpResponse(resp, req.Method != fiber.MethodHead)
	require.NoError(tb, err)
	return string(raw)
}

// If one method refuses a request and another lets it through, the response is the same as without the first method.
func Test_Any_UndoesARefusal(t *testing.T) {
	t.Parallel()
	echo := func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{"locals": c.Locals("key"), "outer": c.Locals("outer"), "context": c.Value(ctxKey("key"))})
	}
	silent := func(fiber.Ctx) error { return nil }
	for _, tc := range []struct {
		refusal fiber.Handler
		handler fiber.Handler
		name    string
	}{
		{name: "status", handler: silent, refusal: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) }},
		{name: "error", handler: silent, refusal: func(fiber.Ctx) error { return fiber.ErrForbidden }},
		{name: "body", handler: silent, refusal: refuse("refused")},
		{name: "raw body", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Response().SetBodyRaw([]byte("refused"))
			return nil
		}},
		{name: "body stream", handler: silent, refusal: func(c fiber.Ctx) error {
			return c.SendStream(strings.NewReader("refused"))
		}},
		{name: "reset body", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Response().ResetBody()
			return nil
		}},
		{name: "skipped body", handler: echo, refusal: func(c fiber.Ctx) error {
			c.Response().SkipBody = true
			return nil
		}},
		{name: "new header", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Set("X-Refused", "yes")
			return nil
		}},
		{name: "changed header", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Set("X-Outer", "refused")
			return nil
		}},
		{name: "removed header", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Response().Header.Del("X-Outer")
			return nil
		}},
		{name: "headers kept in fields of their own", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Set(fiber.HeaderContentType, fiber.MIMETextHTML)
			c.Set(fiber.HeaderContentEncoding, "gzip")
			c.Set(fiber.HeaderServer, "refused")
			c.Set(fiber.HeaderConnection, "close")
			return c.Response().Header.SetTrailer("X-Trailer")
		}},
		{name: "cookies", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "refused", Value: "yes"})
			c.Cookie(&fiber.Cookie{Name: "outer", Value: "refused"})
			return nil
		}},
		{name: "response reset", handler: silent, refusal: func(c fiber.Ctx) error {
			c.Response().Reset()
			return nil
		}},
		{name: "new local", handler: echo, refusal: func(c fiber.Ctx) error {
			c.Locals("key", "refused")
			return nil
		}},
		{name: "changed local", handler: echo, refusal: func(c fiber.Ctx) error {
			c.Locals("outer", "refused")
			return nil
		}},
		{name: "removed local", handler: echo, refusal: func(c fiber.Ctx) error {
			c.RequestCtx().RemoveUserValue("outer")
			return nil
		}},
		{name: "context", handler: echo, refusal: func(c fiber.Ctx) error {
			c.SetContext(context.WithValue(c.Context(), ctxKey("key"), "refused"))
			return nil
		}},
		{name: "view variables", handler: func(c fiber.Ctx) error { return c.Render("", nil) }, refusal: func(c fiber.Ctx) error {
			return c.ViewBind(fiber.Map{"key": "refused", "outer": "refused"})
		}},
		{name: "redirect", handler: func(c fiber.Ctx) error { return c.Redirect().To("/next") }, refusal: func(c fiber.Ctx) error {
			return c.Redirect().Status(fiber.StatusFound).With("key", "refused").With("outer", "refused").To("/login")
		}},
		{name: "skipped validation", handler: func(c fiber.Ctx) error { return c.Bind().Query(&struct{}{}) }, refusal: func(c fiber.Ctx) error {
			c.Bind().SkipValidation(true)
			return nil
		}},
		{name: "automatic bind errors", handler: func(c fiber.Ctx) error {
			return c.Bind().Header(&struct {
				Host int `header:"Host"`
			}{})
		}, refusal: func(c fiber.Ctx) error {
			c.Bind().WithAutoHandling()
			return nil
		}},
		{name: "immediate flush", handler: func(c fiber.Ctx) error {
			return c.JSON(c.Response().ImmediateHeaderFlush)
		}, refusal: func(c fiber.Ctx) error {
			c.Response().ImmediateHeaderFlush = true
			return nil
		}},
	} {
		// In front of the group, the request holds either nothing or something of each kind.
		for outer, before := range map[string]fiber.Handler{"nothing before": pass, "something before": func(c fiber.Ctx) error {
			c.Set("X-Outer", "outer")
			c.Set(fiber.HeaderServer, "outer")
			c.Cookie(&fiber.Cookie{Name: "outer", Value: "outer"})
			c.Locals("outer", "outer")
			if err := c.ViewBind(fiber.Map{"outer": "outer"}); err != nil {
				return err
			}
			c.Redirect().Status(fiber.StatusSeeOther).With("outer", "outer")
			c.Bind().SkipValidation(false)
			c.Response().ImmediateHeaderFlush = true
			if err := c.Status(fiber.StatusAccepted).SendString("outer"); err != nil {
				return err
			}
			return c.Next()
		}} {
			t.Run(tc.name+"/"+outer, func(t *testing.T) {
				t.Parallel()
				respond := func(methods ...fiber.Handler) string {
					app := fiber.New(fiber.Config{Views: bindViews{}, StructValidator: refusingValidator{}})
					app.Get("/", before, combine.Any(methods...), tc.handler)
					return dump(t, app, apptest.Req(fiber.MethodGet, "/"))
				}
				want := respond(pass)
				require.Equal(t, want, respond(tc.refusal, pass))
				require.Equal(t, want, respond(append(twice(tc.refusal), pass)...), "refused twice")
			})
		}
	}
}

// fieldCtx is a custom context that keeps the context of c.Context() in a field, outside the request's user values.
type fieldCtx struct {
	ctx context.Context //nolint:containedctx // what it is for
	fiber.DefaultCtx
}

func (c *fieldCtx) Context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *fieldCtx) SetContext(ctx context.Context) { c.ctx = ctx }

func (c *fieldCtx) Reset(fctx *fasthttp.RequestCtx) {
	c.ctx = nil
	c.DefaultCtx.Reset(fctx)
}

// A handler may store who the client is in the context instead of a Local, so the context is undone too, wherever a
// custom context keeps it.
func Test_Any_UndoesTheContextOfACustomContext(t *testing.T) {
	t.Parallel()
	key := ctxKey("name")
	stores := func(name string, then fiber.Handler) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.SetContext(context.WithValue(c.Context(), key, name))
			return then(c)
		}
	}
	for outer, front := range map[string]fiber.Handler{"none": pass, "outer": stores("outer", pass)} {
		t.Run(outer, func(t *testing.T) {
			t.Parallel()
			var want, seen any
			if outer != "none" {
				want = outer
			}
			sees := func(name any, then fiber.Handler) fiber.Handler {
				return func(c fiber.Ctx) error {
					require.Equal(t, name, c.Context().Value(key))
					return then(c)
				}
			}
			app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
				return &fieldCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
			})
			app.Use(front, func(c fiber.Ctx) error {
				err := c.Next()
				seen = c.Context().Value(key)
				return err
			})
			app.Get("/passes", combine.Any(
				stores("first", refuse("first")),
				combine.All(stores("second", pass), refuse("second")),
				sees(want, stores("third", pass)),
			), sees("third", func(c fiber.Ctx) error { return c.SendString(granted) }))
			app.Get("/fails", combine.Any(
				stores("failed", func(fiber.Ctx) error { return fiber.ErrBadGateway }),
				sees(want, stores("last", refuse("last"))),
			))

			apptest.ExpectBody(t, app, "/passes", fiber.StatusOK, granted)
			apptest.Expect(t, app, "/fails", fiber.StatusBadGateway)
			require.Equal(t, "failed", seen, "the context belongs to the answer")
		})
	}
}

// fasthttp cannot set a body stream aside, so a stream from in front of the group is gone after a refusal. The header
// fields that describe it are gone too, since a HEAD request must not get the length of a body that GET does not send.
func Test_Any_StreamFromInFrontOfTheGroup(t *testing.T) {
	t.Parallel()
	sets := func(stream string) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Set("X-Outer", "outer")
			if stream != "" {
				c.Set(fiber.HeaderContentEncoding, "x-test")
				if err := c.SendStream(strings.NewReader(stream), len(stream)); err != nil {
					return err
				}
			}
			return c.Next()
		}
	}
	respond := func(method string, handlers ...any) string {
		app := fiber.New()
		app.Get("/", handlers[0], append(handlers[1:], func(fiber.Ctx) error { return nil })...)
		return dump(t, app, apptest.Req(method, "/"))
	}
	unauthorized := func(fiber.Ctx) error { return fiber.ErrUnauthorized }
	for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
		want := respond(method, sets("stream"))
		require.Contains(t, want, "Content-Length: 6")
		require.Equal(t, want, respond(method, sets("stream"), combine.Any(pass, refuse("last"))))

		want = respond(method, sets(""))
		require.Equal(t, want, respond(method, sets("stream"), combine.Any(refuse("first"), pass)))
		require.Equal(t, want, respond(method, sets("stream"), combine.Any(unauthorized, pass)))
	}
}

// closer counts how often it was closed. It also closes the closer it replaced, like the session IDs that the session
// stores keep on a request.
type closer struct {
	replaced *closer
	closed   atomic.Int32
}

func (c *closer) Close() error {
	c.closed.Add(1)
	if c.replaced != nil {
		return c.replaced.Close()
	}
	return nil
}

// store puts c on the request under key.
func (c *closer) store(ctx fiber.Ctx, key string) {
	if replaced, ok := ctx.Locals(key).(*closer); ok {
		c.replaced = replaced
	}
	ctx.Locals(key, c)
}

// closers is a closer that is not comparable.
type closers []*closer

func (c closers) Close() error { return c[0].Close() }

// fasthttp closes the Locals that are an io.Closer once the response was sent. If undoing a refusal removes one, it is
// still closed at that point, and no earlier. If it had replaced another one, only the one that is put back is closed.
func Test_Any_ClosesTheLocalsOfARefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		group func(stores ...fiber.Handler) fiber.Handler
		name  string
	}{
		{name: "in one group", group: func(stores ...fiber.Handler) fiber.Handler { return combine.Any(append(stores, pass)...) }},
		{name: "in nested groups", group: func(stores ...fiber.Handler) fiber.Handler {
			return combine.Any(combine.Any(stores[:2]...), combine.Any(stores[2], refuse("nested")), pass)
		}},
	} {
		for key, closed := range map[string]int32{"new": 1, "name": 1, "outer": 0} {
			t.Run(tc.name+"/"+key, func(t *testing.T) {
				t.Parallel()
				outer, untouched, stored := &closer{}, &closer{}, []*closer{{}, {}, {}}
				stores := make([]fiber.Handler, len(stored))
				for i, value := range stored {
					stores[i] = func(c fiber.Ctx) error {
						value.store(c, key)
						return nil
					}
				}
				handled := false
				app := fiber.New()
				app.Get("/", func(c fiber.Ctx) error {
					c.Locals("name", "outer")
					c.Locals("outer", outer)
					c.Locals("untouched", closers{untouched})
					return c.Next()
				}, tc.group(stores...), func(c fiber.Ctx) error {
					require.Nil(t, c.Locals("new"))
					require.Equal(t, "outer", c.Locals("name"))
					require.Same(t, outer, c.Locals("outer"))
					for _, value := range stored {
						require.Zero(t, value.closed.Load(), "closed while the request goes on")
					}
					handled = true
					return nil
				})

				apptest.Expect(t, app, "/", fiber.StatusOK)
				require.True(t, handled)
				for i, value := range stored {
					require.Equal(t, closed, value.closed.Load(), "value %d", i)
				}
				require.EqualValues(t, 1, outer.closed.Load())
				require.EqualValues(t, 1, untouched.closed.Load())
			})
		}
	}
}

// What a failed method stored stays with its answer, so the middleware outside the group can read it. Values that are
// closed when the request ends do not stay, or they would be closed twice.
func Test_Any_KeepsTheLocalsOfAFailure(t *testing.T) {
	t.Parallel()
	// The last two are stored under keys that are not comparable.
	var outer, over, taken, named, inner, last, outerUnnamed, innerUnnamed closer
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("outer", &outer)
		c.Locals("taken", &taken)
		c.Locals("name", "outer")
		c.Locals("state", "outer")
		c.RequestCtx().SetUserValue([]int{1}, &outerUnnamed)
		err := c.Next()
		require.Same(t, &over, c.Locals("outer"))
		require.Equal(t, "by the handler", c.Locals("taken"))
		require.Equal(t, "outer", c.Locals("name"))
		require.Equal(t, "failed", c.Locals("state"))
		require.Equal(t, "no key server", c.Locals("reason"))
		require.Nil(t, c.Locals("inner"))
		require.Nil(t, c.Locals("last"))
		return err
	})
	app.Get("/", combine.Any(func(c fiber.Ctx) error {
		over.store(c, "outer")
		require.NoError(t, taken.Close())
		c.Locals("taken", "by the handler")
		c.Locals("name", &named)
		c.Locals("state", "failed")
		c.Locals("reason", "no key server")
		c.Locals("inner", &inner)
		c.RequestCtx().SetUserValue([1]any{[]int{1}}, &innerUnnamed)
		return fiber.ErrBadGateway
	}, func(c fiber.Ctx) error {
		c.Locals("last", &last)
		return fiber.ErrUnauthorized
	}))

	apptest.Expect(t, app, "/", fiber.StatusBadGateway)
	for i, value := range []*closer{&outer, &over, &taken, &named, &inner, &last, &outerUnnamed, &innerUnnamed} {
		require.EqualValues(t, 1, value.closed.Load(), "value %d", i)
	}
}

// A copy of the request, which may outlive it, gets none of the values that are closed when the request ends.
func Test_Any_CopyAfterARefusal(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", combine.Any(func(c fiber.Ctx) error {
		c.Locals("closer", &closer{})
		return nil
	}, pass), func(c fiber.Ctx) error {
		c.Locals("kept", "value")
		copied := fiber.CopyCtx(c)
		defer copied.Release()
		ctx, release := copied.Ctx()
		defer release()
		values := 0
		ctx.RequestCtx().VisitUserValuesAll(func(any, any) { values++ })
		require.Equal(t, 1, values)
		return c.SendString(fmt.Sprint(ctx.Locals("kept")))
	})

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "value")
}

// Some values say something that is still true after the handler that stored them refused the request.
func Test_Any_KeepsTheFactsOfARefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		refusal func(seen <-chan struct{}) fiber.Handler // what it starts runs until seen is closed
		holds   func(fctx *fasthttp.RequestCtx) bool
		name    string
	}{
		{name: "a stream writer runs", holds: filestream.WriterStarted, refusal: func(seen <-chan struct{}) fiber.Handler {
			return func(c fiber.Ctx) error { return c.SendStreamWriter(func(*bufio.Writer) { <-seen }) }
		}},
		{name: "a net/http handler runs", holds: requesthold.Pending, refusal: func(seen <-chan struct{}) fiber.Handler {
			return adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
					<-seen
				}
			}))
		}},
		{name: "the order the header was received in", holds: func(fctx *fasthttp.RequestCtx) bool {
			return len(fieldname.Received(&fctx.Request)) > 0
		}, refusal: func(<-chan struct{}) fiber.Handler {
			return combine.All(adaptor.HTTPMiddleware(func(next http.Handler) http.Handler { return next }), refuse("first"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan struct{})
			app := fiber.New()
			app.Get("/", combine.Any(tc.refusal(seen), refuse("second"), pass), func(c fiber.Ctx) error {
				defer close(seen)
				require.True(t, tc.holds(c.RequestCtx()))
				return c.SendString(granted)
			})

			// The adaptor only records the received order when it rewrites a header with more fields than it deletes
			// one by one.
			req := apptest.Req(fiber.MethodGet, "/")
			for i := range 200 {
				req.Header.Set(fmt.Sprintf("X-Field-%d", i), "value")
			}
			apptest.ExpectBody(t, app, req, fiber.StatusOK, granted)
		})
	}
}

// If a key is not comparable, or not equal to itself, the value under it can be neither read back nor removed.
func Test_Any_LeavesValuesItCannotFind(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]any{"uncomparable key": []int{1}, "NaN key": math.NaN()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stores := func(then fiber.Handler) fiber.Handler {
				return func(c fiber.Ctx) error {
					c.RequestCtx().SetUserValue(key, "value")
					return then(c)
				}
			}
			handler := func(c fiber.Ctx) error { return c.SendString(granted) }
			app := fiber.New()
			app.Get("/refused", combine.Any(stores(refuse("first")), refuse("second"), pass), handler)
			app.Get("/outer", stores(pass), combine.Any(refuse("first"), pass), handler)

			apptest.ExpectBody(t, app, "/refused", fiber.StatusOK, granted)
			apptest.ExpectBody(t, app, "/outer", fiber.StatusOK, granted)
		})
	}
}
