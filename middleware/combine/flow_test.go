package combine_test

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/nexthook"
	"github.com/gofiber/fiber/v3/middleware/combine"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

// customCtx is a custom context that adds nothing to the default one.
type customCtx struct{ fiber.DefaultCtx }

func newCustomCtx(app *fiber.App) fiber.CustomCtx {
	return &customCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
}

// valueCtx is a custom context that is not comparable.
type valueCtx struct {
	*fiber.DefaultCtx
	_ []string
}

// apps has, for each kind of context, a function that returns an app with it.
var apps = map[string]func() *fiber.App{
	"default context": func() *fiber.App { return fiber.New() },
	"custom context":  func() *fiber.App { return fiber.NewWithCustomCtx(newCustomCtx) },
	"context value": func() *fiber.App {
		return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return valueCtx{DefaultCtx: fiber.NewDefaultCtx(app)} })
	},
}

// flag is a method that records that it ran, and passes.
func flag(ran *atomic.Bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		ran.Store(true)
		return c.Next()
	}
}

// retry calls c.Next() a second time if the handlers behind it did not let the request through.
func retry(c fiber.Ctx) error {
	if err := c.Next(); err == nil && c.Response().StatusCode() < fiber.StatusBadRequest {
		return nil
	}
	return c.Next()
}

// c.Next() leads into the group no matter how a handler calls it. c.Status and c.Type return the context itself. If the
// group waited for the call on a wrapper, c.Status(200).Next() would skip the wrapper and the rest of an all-of group.
func Test_NextReachedAnotherWay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pass fiber.Handler
		name string
	}{
		{name: "chained to Status", pass: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).Next() }},
		{name: "chained to Type", pass: func(c fiber.Ctx) error { return c.Type("txt").Next() }},
		{name: "through a wrapper", pass: func(c fiber.Ctx) error { return struct{ fiber.Ctx }{c}.Next() }},
		{name: "group in a wrapper", pass: func(c fiber.Ctx) error { return combine.All(twice(pass)...)(struct{ fiber.Ctx }{c}) }},
	} {
		for app, newApp := range apps {
			t.Run(tc.name+"/"+app, func(t *testing.T) {
				t.Parallel()
				var ran atomic.Bool
				app := newApp()
				handler := func(c fiber.Ctx) error { return c.SendString(granted) }
				app.Get("/all/refused", combine.All(tc.pass, refuse("last")), handler)
				app.Get("/all/passed", combine.All(twice(tc.pass)...), handler)
				app.Get("/any/first", combine.Any(tc.pass, flag(&ran)), handler)
				app.Get("/any/last", combine.Any(refuse("first"), tc.pass), handler)
				app.Get("/nested", combine.Any(combine.All(tc.pass, refuse("nested")), combine.All(tc.pass, refuse("last"))), handler)

				apptest.ExpectBody(t, app, "/all/refused", fiber.StatusUnauthorized, "last")
				apptest.ExpectBody(t, app, "/all/passed", fiber.StatusOK, granted)
				apptest.ExpectBody(t, app, "/any/first", fiber.StatusOK, granted)
				require.False(t, ran.Load(), "the second method ran")
				apptest.ExpectBody(t, app, "/any/last", fiber.StatusOK, granted)
				apptest.ExpectBody(t, app, "/nested", fiber.StatusUnauthorized, "last")
			})
		}
	}
}

// trap is a context whose Next only counts the call. A handler can pass it to other handlers to learn whether they let
// the request through.
type trap struct {
	fiber.Ctx
	passes *int
}

func (t *trap) Next() error {
	*t.passes++
	return nil
}

// trapCtx is a custom context that acts as a trap too if passes is set. It is not comparable.
type trapCtx struct {
	*fiber.DefaultCtx
	passes *int
	_      []string
}

func (t trapCtx) Next() error {
	if t.passes == nil {
		return t.DefaultCtx.Next()
	}
	*t.passes++
	return nil
}

// If a group is called with a context that has its own Next, that Next runs after the whole group, not after its first
// handler.
func Test_ContextWithANextOfItsOwn(t *testing.T) {
	t.Parallel()
	type kind struct {
		newApp func() *fiber.App
		trap   func(c fiber.Ctx, passes *int) fiber.Ctx
	}
	// A second context of the app's own type can be a trap as well, and its type does not show it.
	kinds := map[string]kind{
		"pointer of the app's type": {newApp: func() *fiber.App {
			return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return &trapCtx{DefaultCtx: fiber.NewDefaultCtx(app)} })
		}, trap: func(c fiber.Ctx, passes *int) fiber.Ctx {
			return &trapCtx{DefaultCtx: c.(*trapCtx).DefaultCtx, passes: passes} //nolint:errcheck,forcetypeassert // see newApp
		}},
		"value of the app's type": {newApp: func() *fiber.App {
			return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return trapCtx{DefaultCtx: fiber.NewDefaultCtx(app)} })
		}, trap: func(c fiber.Ctx, passes *int) fiber.Ctx {
			return trapCtx{DefaultCtx: c.(trapCtx).DefaultCtx, passes: passes} //nolint:errcheck,forcetypeassert // see newApp
		}},
	}
	for name, newApp := range apps {
		kinds[name] = kind{newApp: newApp, trap: func(c fiber.Ctx, passes *int) fiber.Ctx { return &trap{Ctx: c, passes: passes} }}
	}
	chained := func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).Next() }
	for _, tc := range []struct {
		group  fiber.Handler
		name   string
		body   string
		passes int
	}{
		{name: "all", group: combine.All(pass, refuse("check")), body: "check"},
		{name: "all, chained", group: combine.All(chained, refuse("check")), body: "check"},
		{name: "all of three", group: combine.All(chained, pass, refuse("check")), body: "check"},
		{name: "all in any", group: combine.Any(refuse("first"), combine.All(pass, refuse("check"))), body: "check"},
		{name: "all in all", group: combine.All(combine.All(twice(pass)...), refuse("check")), body: "check"},
		{name: "any in all", group: combine.All(combine.Any(refuse("first"), pass), refuse("check")), body: "check"},
		{name: "any refuses", group: combine.Any(refuse("first"), refuse("check")), body: "check"},
		{name: "all pass", group: combine.All(pass, chained), passes: 1},
		{name: "any passes", group: combine.Any(refuse("first"), pass, refuse("last")), passes: 1},
		{name: "the last of any passes", group: combine.Any(func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusBadGateway) }, pass), passes: 1},
		{name: "nested pass", group: combine.All(combine.Any(refuse("first"), combine.All(pass, chained)), pass), passes: 1},
		{name: "passes twice", group: combine.All(func(c fiber.Ctx) error { return errors.Join(c.Next(), c.Next()) }, pass), passes: 2},
	} {
		for name, kind := range kinds {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				app := kind.newApp()
				app.Get("/", func(c fiber.Ctx) error {
					passes := 0
					err := tc.group(kind.trap(c, &passes))
					require.Equal(t, tc.passes, passes)
					if passes == 0 {
						return err
					}
					return c.Next()
				}, func(c fiber.Ctx) error { return c.SendString(granted) })

				if tc.passes == 0 {
					apptest.ExpectBody(t, app, "/", fiber.StatusUnauthorized, tc.body)
				} else {
					apptest.ExpectBody(t, app, "/", fiber.StatusOK, granted)
				}
			})
		}
	}
}

// countingCtx is a custom context that counts the calls to its Next.
type countingCtx struct {
	fiber.DefaultCtx
	calls int
}

func (c *countingCtx) Next() error {
	c.calls++
	return c.DefaultCtx.Next()
}

// The Next of a custom context runs once for every handler that calls it, as on a route without the group.
func Test_CustomContextWithANextOfItsOwn(t *testing.T) {
	t.Parallel()
	for name, group := range map[string]fiber.Handler{
		"all":        combine.All(twice(pass)...),
		"any in all": combine.All(pass, combine.Any(refuse("first"), pass)),
		"all in any": combine.Any(refuse("first"), combine.All(twice(pass)...)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
				return &countingCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
			})
			app.Get("/", group, func(c fiber.Ctx) error {
				counting, ok := c.(*countingCtx)
				require.True(t, ok)
				return c.JSON(counting.calls)
			})

			apptest.ExpectBody(t, app, "/", fiber.StatusOK, "2")
		})
	}
}

// The methods get the app's own context, so their type assertions work.
func Test_MethodsGetTheContextOfTheApp(t *testing.T) {
	t.Parallel()
	for name, newApp := range apps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var own fiber.Ctx
			check := func(c fiber.Ctx) error {
				require.IsType(t, own, c)
				return c.Next()
			}
			app := newApp()
			app.Get("/", func(c fiber.Ctx) error {
				own = c
				return c.Next()
			}, combine.Any(refuse("first"), combine.All(twice(check)...)), func(c fiber.Ctx) error { return c.SendString(granted) })

			apptest.ExpectBody(t, app, "/", fiber.StatusOK, granted)
		})
	}
}

// All runs its handlers the way a route runs the handlers registered on it.
func Test_All_IsAStack(t *testing.T) {
	t.Parallel()
	trace := func(name string, next func(c fiber.Ctx) error) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Append("X-Trace", name+" in")
			err := next(c)
			c.Append("X-Trace", name+" out")
			return err
		}
	}
	for _, tc := range []struct {
		name     string
		handlers []fiber.Handler
	}{
		{name: "all pass", handlers: []fiber.Handler{trace("a", pass), trace("b", pass), trace("c", pass)}},
		{name: "one refuses", handlers: []fiber.Handler{trace("a", pass), trace("b", refuse("b")), trace("c", pass)}},
		{name: "one fails", handlers: []fiber.Handler{trace("a", pass), trace("b", func(fiber.Ctx) error { return fiber.ErrBadGateway })}},
		{name: "an error is replaced", handlers: []fiber.Handler{func(c fiber.Ctx) error {
			if err := c.Next(); err != nil {
				return c.SendString("replaced: " + err.Error())
			}
			return nil
		}, trace("b", func(fiber.Ctx) error { return fiber.ErrBadGateway })}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			respond := func(handlers ...any) string {
				app := fiber.New()
				app.Get("/", handlers[0], append(handlers[1:], trace("handler", func(c fiber.Ctx) error { return c.SendString(granted) }))...)
				return dump(t, app, apptest.Req(fiber.MethodGet, "/"))
			}
			stack := make([]any, len(tc.handlers))
			for i, handler := range tc.handlers {
				stack[i] = handler
			}
			require.Equal(t, respond(stack...), respond(combine.All(tc.handlers...)))
			require.Equal(t, respond(stack...), respond(combine.Any(combine.All(tc.handlers...))))
		})
	}
}

// A handler that calls c.Next() again runs the checks after it again. It cannot skip a check that way.
func Test_All_NextTwice(t *testing.T) {
	t.Parallel()
	for _, passes := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(passes, " of 3"), func(t *testing.T) {
			t.Parallel()
			checks := 0
			app := fiber.New()
			app.Get("/", combine.All(func(c fiber.Ctx) error {
				return errors.Join(c.Next(), c.Next(), c.Next())
			}, func(c fiber.Ctx) error {
				checks++
				if checks <= passes {
					return c.Next()
				}
				return c.SendStatus(fiber.StatusForbidden)
			}), func(c fiber.Ctx) error { return c.SendString(granted) }, func(fiber.Ctx) error { return nil }, func(fiber.Ctx) error { return nil })

			apptest.Expect(t, app, "/", fiber.StatusForbidden)
			require.Equal(t, 3, checks)
		})
	}
}

// Once a method has let the request through, no other method runs. If a handler behind the group returns an error, that
// is the answer.
func Test_Any_ErrorBehindTheGroup(t *testing.T) {
	t.Parallel()
	var ran atomic.Bool
	app := fiber.New()
	app.Get("/", combine.Any(refuse("first"), pass, flag(&ran)), func(fiber.Ctx) error { return fiber.ErrTeapot })

	apptest.Expect(t, app, "/", fiber.StatusTeapot)
	require.False(t, ran.Load())
}

// A method ends the group if it closes or takes over the connection, runs into a timeout, or restarts the routing.
// Otherwise a later method could let through a request that is already dealt with.
func Test_Any_EndsWithTheRequest(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })
	for _, tc := range []struct {
		method fiber.Handler
		err    error
		name   string
		body   string
		status int
	}{
		{name: "dropped", err: fiber.ErrTestGotEmptyResponse, method: func(c fiber.Ctx) error { return c.Drop() }},
		{name: "ended", status: fiber.StatusUnauthorized, body: "ended", method: func(c fiber.Ctx) error {
			return errors.Join(c.Status(fiber.StatusUnauthorized).SendString("ended"), c.End())
		}},
		{name: "hijacked", status: fiber.StatusOK, method: func(c fiber.Ctx) error {
			c.RequestCtx().Hijack(func(net.Conn) {})
			return nil
		}},
		{name: "timed out by fasthttp", status: fiber.StatusGatewayTimeout, body: "too late", method: func(c fiber.Ctx) error {
			c.RequestCtx().TimeoutErrorWithCode("too late", fiber.StatusGatewayTimeout)
			return nil
		}},
		{name: "timed out", status: fiber.StatusServiceUnavailable, body: "Service Unavailable", method: timeout.New(func(fiber.Ctx) error {
			<-blocked
			return nil
		}, timeout.Config{Timeout: time.Millisecond})},
		{name: "routed again", status: fiber.StatusOK, body: "other", method: func(c fiber.Ctx) error {
			c.Path("/other")
			return c.RestartRouting()
		}},
	} {
		for shape, group := range map[string]func(method, after fiber.Handler) fiber.Handler{
			"any":        func(method, after fiber.Handler) fiber.Handler { return combine.Any(method, after) },
			"second":     func(method, after fiber.Handler) fiber.Handler { return combine.Any(refuse("first"), method, after) },
			"all in any": func(method, after fiber.Handler) fiber.Handler { return combine.Any(combine.All(pass, method), after) },
			"any in any": func(method, after fiber.Handler) fiber.Handler {
				return combine.Any(combine.Any(refuse("first"), method), after)
			},
		} {
			t.Run(tc.name+"/"+shape, func(t *testing.T) {
				t.Parallel()
				var ran atomic.Bool
				app := fiber.New()
				app.Get("/", group(tc.method, flag(&ran)), func(c fiber.Ctx) error { return c.SendString(granted) })
				app.Get("/other", combine.Any(refuse("first"), pass), func(c fiber.Ctx) error { return c.SendString("other") })

				resp, err := app.Test(apptest.Req(fiber.MethodGet, "/"))
				require.ErrorIs(t, err, tc.err)
				require.False(t, ran.Load(), "the method after it ran")
				if tc.err == nil {
					require.Equal(t, tc.status, resp.StatusCode)
					require.Equal(t, tc.body, apptest.Body(t, resp))
				}
			})
		}
	}
}

// A handler that restarts the routing and then calls c.Next() is still in its group, so the handlers after it run as
// they would on a route.
func Test_NextAfterRestartRouting(t *testing.T) {
	t.Parallel()
	restart := func(c fiber.Ctx, path string) error {
		old := c.Path()
		c.Path(path)
		defer c.Path(old)
		return c.RestartRouting()
	}
	// tryNew serves a newer version of the route, or goes on if there is none.
	tryNew := func(c fiber.Ctx) error {
		if err := restart(c, "/new"+c.Path()); !errors.Is(err, fiber.ErrNotFound) {
			return err
		}
		return c.Next()
	}
	onlyNew := func(c fiber.Ctx) error { return restart(c, "/new"+c.Path()) }
	// again runs the whole route a second time, and then goes on unless that returned an error.
	again := func(c fiber.Ctx) error {
		if c.Locals("again") == nil {
			c.Locals("again", true)
			if err := restart(c, c.Path()); err != nil {
				return err
			}
		}
		return c.Next()
	}
	for _, tc := range []struct {
		name     string
		body     string
		handlers []any
		status   int
	}{
		{name: "no group", handlers: []any{tryNew, refuse("check")}, status: fiber.StatusUnauthorized, body: "check"},
		{name: "all", handlers: []any{combine.All(tryNew, refuse("check"))}, status: fiber.StatusUnauthorized, body: "check"},
		{name: "second of all", handlers: []any{combine.All(pass, tryNew, refuse("check"))}, status: fiber.StatusUnauthorized, body: "check"},
		{name: "all in any", handlers: []any{combine.Any(refuse("first"), combine.All(tryNew, refuse("check")))}, status: fiber.StatusUnauthorized, body: "check"},
		{name: "any in all", handlers: []any{combine.All(combine.Any(refuse("first"), tryNew), refuse("check"))}, status: fiber.StatusUnauthorized, body: "check"},
		{name: "after another handler", handlers: []any{combine.All(retry, onlyNew, refuse("check"))}, status: fiber.StatusNotFound, body: "Not Found"},
		{name: "after its own route", handlers: []any{combine.All(again, refuse("check"))}, status: fiber.StatusUnauthorized, body: "check"},
		{name: "all pass", handlers: []any{combine.All(tryNew, pass)}, status: fiber.StatusOK, body: granted},
		{name: "any passes", handlers: []any{combine.Any(refuse("first"), tryNew)}, status: fiber.StatusOK, body: granted},
	} {
		for app, newApp := range apps {
			t.Run(tc.name+"/"+app, func(t *testing.T) {
				t.Parallel()
				app := newApp()
				handler := func(c fiber.Ctx) error { return c.SendString(granted) }
				app.Get("/", tc.handlers[0], append(tc.handlers[1:len(tc.handlers):len(tc.handlers)], handler)...)

				apptest.ExpectBody(t, app, "/", tc.status, tc.body)
			})
		}
	}
}

// A handler behind the group may restart the routing, which runs the group again.
func Test_RestartRoutingBehindTheGroup(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(combine.All(combine.Any(refuse("first"), pass), combine.Any(refuse("second"), pass)))
	app.Get("/", func(c fiber.Ctx) error {
		c.Path("/other")
		return c.RestartRouting()
	})
	app.Get("/other", func(c fiber.Ctx) error { return c.SendString("other") })

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "other")
}

// Once a request was given up on, the client has its answer, and the groups let nothing more through. The method that
// timed out may still call c.Next(), at the deadline or long after it, and a method before it may call it again.
// Neither may affect other requests that run a group at that time.
func Test_NextAfterTheDeadline(t *testing.T) {
	t.Parallel()
	type handlers struct {
		limit               func(fiber.Handler) fiber.Handler
		before, slow, check fiber.Handler
	}
	for name, group := range map[string]func(h handlers) fiber.Handler{
		"any":           func(h handlers) fiber.Handler { return combine.Any(h.limit(h.slow), h.check) },
		"first of all":  func(h handlers) fiber.Handler { return combine.All(h.limit(h.slow), h.check) },
		"second of all": func(h handlers) fiber.Handler { return combine.All(h.before, h.limit(h.slow), h.check) },
		"last of all":   func(h handlers) fiber.Handler { return combine.All(h.before, h.limit(h.slow)) },
		"any in all": func(h handlers) fiber.Handler {
			return combine.All(h.before, combine.Any(refuse("first"), h.limit(h.slow), pass), h.check)
		},
		"all in any": func(h handlers) fiber.Handler {
			return combine.Any(refuse("first"), combine.All(h.before, h.limit(h.slow), h.check))
		},
		"around any":  func(h handlers) fiber.Handler { return h.limit(combine.Any(h.slow, h.check)) },
		"around all":  func(h handlers) fiber.Handler { return h.limit(combine.All(h.before, h.slow)) },
		"around both": func(h handlers) fiber.Handler { return h.limit(combine.Any(combine.All(h.before, h.slow), h.check)) },
		"in front": func(h handlers) fiber.Handler {
			return combine.All(h.limit(pass), combine.Any(combine.All(h.before, h.slow), h.check))
		},
	} {
		for _, method := range []struct {
			before, slow fiber.Handler
			name         string
			refuses      bool
		}{
			{name: "passes", before: pass, slow: pass},
			{name: "refuses", before: retry, slow: refuse("slow"), refuses: true},
		} {
			for _, late := range []bool{false, true} {
				for front, first := range map[string]fiber.Handler{"kept": pass, "abandoned": abandon} {
					t.Run(fmt.Sprintf("%s/%s/late %t/%s", name, method.name, late, front), func(t *testing.T) {
						t.Parallel()
						const requests = 10
						var checked, handled atomic.Int32
						answered, done := make(chan struct{}), make(chan struct{}, requests)
						app := fiber.New()
						app.Use(first)
						app.Get("/slow", group(handlers{
							limit: func(handler fiber.Handler) fiber.Handler {
								return timeout.New(func(c fiber.Ctx) error {
									defer func() { done <- struct{}{} }()
									return handler(c)
								}, timeout.Config{Timeout: time.Millisecond})
							},
							before: method.before,
							slow: func(c fiber.Ctx) error {
								<-c.Context().Done()
								if late {
									<-answered
								}
								return method.slow(c)
							},
							check: func(c fiber.Ctx) error {
								checked.Add(1)
								return c.SendStatus(fiber.StatusForbidden)
							},
						}), func(c fiber.Ctx) error {
							handled.Add(1)
							return c.SendString(granted)
						})
						app.Get("/fast", combine.Any(refuse("first"), combine.All(twice(pass)...)), func(c fiber.Ctx) error {
							return c.SendString(granted)
						})

						for range requests {
							if resp := apptest.Do(t, app, "/slow"); late {
								require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
							}
						}
						close(answered)
						for range requests {
							apptest.ExpectBody(t, app, "/fast", fiber.StatusOK, granted)
							apptest.Recv(t, done, 10*time.Second, "a handler that timed out")
						}
						if late {
							require.Zero(t, checked.Load(), "a check ran after the deadline")
						}
						if late || method.refuses {
							require.Zero(t, handled.Load(), "the handler ran after the deadline, or without the method's leave")
						}
					})
				}
			}
		}
	}
}

// A timeout may already have answered a request when it reaches a group. The group then runs none of its handlers, and
// a handler in front cannot get past the group by calling c.Next() again.
func Test_GroupReachedAfterTheDeadline(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(...fiber.Handler) fiber.Handler{"any": combine.Any, "all": combine.All} {
		for front, first := range map[string]fiber.Handler{"kept": pass, "abandoned": abandon} {
			t.Run(name+"/"+front, func(t *testing.T) {
				t.Parallel()
				var ran atomic.Bool
				answered, returned := make(chan struct{}), make(chan error, 2)
				late := func(c fiber.Ctx) error {
					<-answered
					returned <- c.Next()
					returned <- c.Next()
					return nil
				}
				app := fiber.New()
				app.Get("/", first, timeout.New(late, timeout.Config{Timeout: time.Millisecond}), build(twice(flag(&ran))...), flag(&ran))

				apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
				close(answered)
				require.ErrorIs(t, apptest.Recv(t, returned, 10*time.Second), fiber.ErrServiceUnavailable)
				require.ErrorIs(t, apptest.Recv(t, returned, 10*time.Second), fiber.ErrServiceUnavailable)
				require.False(t, ran.Load())
			})
		}
	}
}

// A request may be given up on behind the group, or on another route that a handler of the group sent it to. The
// handler that ran into the deadline can still be running then. The chain is wherever that handler got to, possibly
// past checks that did not run, so c.Next() in the group must not go on from there.
func Test_NextAfterGivingUp(t *testing.T) {
	t.Parallel()
	limit := func(handler fiber.Handler) fiber.Handler {
		return timeout.New(handler, timeout.Config{Timeout: time.Millisecond})
	}
	// tryNew sends the request to the new version of the route, and goes on with the old one if that returns an error.
	tryNew := func(c fiber.Ctx) error {
		c.Path("/new")
		if err := c.RestartRouting(); err == nil {
			return nil
		}
		c.Path("/old")
		return c.Next()
	}
	for _, tc := range []struct {
		group  func(after fiber.Handler) fiber.Handler
		name   string
		behind bool // whether the handler that gives up is behind the group; it is on the other route otherwise
	}{
		{name: "other route, all", group: func(after fiber.Handler) fiber.Handler { return combine.All(tryNew, after) }},
		{name: "other route, any", group: func(fiber.Handler) fiber.Handler { return combine.Any(refuse("first"), tryNew) }},
		{name: "other route, nested", group: func(after fiber.Handler) fiber.Handler {
			return combine.Any(refuse("first"), combine.All(pass, tryNew, after))
		}},
		{name: "behind all", behind: true, group: func(fiber.Handler) fiber.Handler { return combine.All(retry, pass) }},
		{name: "behind any", behind: true, group: func(fiber.Handler) fiber.Handler { return combine.Any(refuse("first"), retry) }},
		{name: "behind nested", behind: true, group: func(fiber.Handler) fiber.Handler {
			return combine.All(retry, combine.Any(refuse("first"), pass))
		}},
	} {
		for _, how := range []string{"abandoned", "timed out", "timed out in front"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				var ran atomic.Bool
				answered, done := make(chan struct{}), make(chan struct{})
				front := func(c fiber.Ctx) error {
					defer close(done)
					return c.Next()
				}
				gone := func(fiber.Ctx) error {
					<-answered
					return fiber.ErrTeapot
				}
				switch how {
				case "timed out":
					gone = limit(gone)
				case "timed out in front":
					front = limit(front)
				default:
					gone = func(c fiber.Ctx) error {
						c.Abandon()
						return fiber.ErrTeapot
					}
				}
				old := []any{gone, flag(&ran)}
				if !tc.behind {
					old = old[1:]
				}
				app := fiber.New()
				app.Use("/old", front, tc.group(flag(&ran)))
				app.Get("/new", gone)
				app.Get("/old", old[0], old[1:]...)

				apptest.Expect(t, app, "/old", fiber.StatusServiceUnavailable)
				close(answered)
				apptest.Recv(t, done, 10*time.Second)
				require.False(t, ran.Load())
			})
		}
	}
}

// A handler behind the group may call c.Next() at the same moment as the group returns because of its deadline. The
// race detector checks that the two do not conflict.
func Test_NextBehindTheGroupAtTheDeadline(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(...fiber.Handler) fiber.Handler{"any": combine.Any, "all": combine.All} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const requests = 10
			done := make(chan struct{}, requests)
			app := fiber.New()
			app.Get("/", build(twice(pass)...), timeout.New(func(c fiber.Ctx) error {
				defer func() { done <- struct{}{} }()
				<-c.Context().Done()
				return c.Next()
			}, timeout.Config{Timeout: time.Millisecond}), func(c fiber.Ctx) error { return c.SendString(granted) })

			for range requests {
				apptest.Do(t, app, "/")
				apptest.Recv(t, done, 10*time.Second, "the handler that timed out")
			}
		})
	}
}

// A handler in front may answer an error by routing the request to an error page. Once the request was given up on,
// that page cannot be reached. c.RestartRouting() has to return an error then, or the handler would run again and again
// until the stack overflows.
func Test_RestartRoutingAfterTheDeadline(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(...fiber.Handler) fiber.Handler{
		"any": combine.Any, "all": combine.All, "no group": func(handlers ...fiber.Handler) fiber.Handler { return handlers[0] },
	} {
		for _, deadline := range []string{"in the group", "behind it", "in front of it"} {
			t.Run(name+"/"+deadline, func(t *testing.T) {
				t.Parallel()
				const most = 10
				// The late handler does not use the context between idle and answered.
				restarts, idle, answered := 0, make(chan struct{}), make(chan struct{})
				isIdle := sync.OnceFunc(func() { close(idle) })
				limit := func(handler fiber.Handler) fiber.Handler {
					return timeout.New(func(c fiber.Ctx) error {
						defer isIdle()
						return handler(c)
					}, timeout.Config{Timeout: time.Millisecond})
				}
				slow := func(c fiber.Ctx) error {
					if c.Path() == "/slow" {
						isIdle()
						<-answered
					}
					return c.SendString("sorry")
				}
				var handlers []any
				switch deadline {
				case "in the group":
					handlers = []any{build(limit(slow), pass)}
				case "behind it":
					handlers = []any{build(twice(pass)...), limit(slow)}
				default:
					handlers = []any{limit(pass), build(twice(pass)...), slow}
				}
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					err := c.Next()
					if err == nil || restarts == most {
						return err
					}
					<-idle
					restarts++
					c.Path("/error")
					return c.RestartRouting()
				})
				app.Get("/:page", handlers[0], handlers[1:]...)

				apptest.Expect(t, app, "/slow", fiber.StatusServiceUnavailable)
				close(answered)
				require.Less(t, restarts, most)
			})
		}
	}
}

// While a handler that runs into the deadline restarts the routing, the group is not installed on the context. That
// must not let a handler before it into the other route, past the first check there.
func Test_NextDuringALateRestart(t *testing.T) {
	t.Parallel()
	var ran atomic.Bool
	done := make(chan struct{})
	app := fiber.New()
	app.Get("/", combine.All(func(c fiber.Ctx) error {
		defer close(done)
		require.ErrorIs(t, c.Next(), fiber.ErrServiceUnavailable)
		return c.Next()
	}, timeout.New(func(c fiber.Ctx) error {
		c.Path("/other")
		return c.RestartRouting()
	}, timeout.Config{Timeout: 10 * time.Millisecond})))
	app.Get("/other", func(c fiber.Ctx) error {
		<-done
		return c.SendStatus(fiber.StatusForbidden)
	}, flag(&ran))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	require.False(t, ran.Load())
}

// The handler of a stream returns and leaves the context to the goroutine that writes the stream.
func Test_StreamBehindTheGroup(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/sse", combine.Any(refuse("first"), combine.All(twice(pass)...)), sse.New(sse.Config{
		Handler: func(c fiber.Ctx, stream *sse.Stream) error {
			return stream.Event(sse.Event{Data: c.GetRespHeader(fiber.HeaderContentType)})
		},
	}))
	app.Get("/writer", combine.Any(refuse("first"), pass), func(c fiber.Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString(granted) }) //nolint:errcheck // the test reads it
	})

	require.Contains(t, apptest.Body(t, apptest.Expect(t, app, "/sse", fiber.StatusOK)), "data: text/event-stream")
	apptest.ExpectBody(t, app, "/writer", fiber.StatusOK, granted)
}

// After a panic that is recovered outside the group, nothing of the group is left on the context.
func Test_PanicEndsTheGroup(t *testing.T) {
	t.Parallel()
	panics := func(fiber.Ctx) error { panic("broken") }
	for name, handlers := range map[string][]any{
		"first of any":         {combine.Any(panics, pass)},
		"last of any":          {combine.Any(refuse("first"), panics)},
		"first of all":         {combine.All(panics, pass)},
		"last of all":          {combine.All(pass, panics)},
		"nested":               {combine.All(combine.Any(refuse("first"), combine.All(pass, panics)), pass)},
		"behind the group":     {combine.Any(refuse("first"), pass), panics},
		"behind nested groups": {combine.All(combine.Any(refuse("first"), combine.All(twice(pass)...)), pass), panics},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				require.PanicsWithValue(t, "broken", func() { _ = c.Next() }) //nolint:errcheck // it panics
				require.Nil(t, nexthook.Of(c).Hook())
				return c.SendString("recovered")
			})
			app.Get("/", handlers[0], handlers[1:]...)

			apptest.ExpectBody(t, app, "/", fiber.StatusOK, "recovered")
		})
	}
}

// A method may recover from a panic in the methods after it. Its answer then counts as theirs, and the group goes on.
func Test_PanicRecoveredInTheGroup(t *testing.T) {
	t.Parallel()
	panics := func(fiber.Ctx) error { panic("broken") }
	guarded := combine.All(recoverer.New(), combine.All(pass, combine.Any(refuse("nested"), panics)))
	app := fiber.New()
	app.Get("/passed", combine.Any(guarded, pass), func(c fiber.Ctx) error { return c.SendString(granted) })
	app.Get("/failed", combine.Any(guarded, refuse("last")), func(c fiber.Ctx) error { return c.SendString(granted) })

	apptest.ExpectBody(t, app, "/passed", fiber.StatusOK, granted)
	apptest.ExpectBody(t, app, "/failed", fiber.StatusInternalServerError, "broken")
}
