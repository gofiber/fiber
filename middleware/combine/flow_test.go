package combine_test

import (
	"bufio"
	"errors"
	"fmt"
	"net"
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

// customCtx is the context of an app that has its own.
type customCtx struct{ fiber.DefaultCtx }

func newCustomCtx(app *fiber.App) fiber.CustomCtx {
	return &customCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
}

// flag is a method that records that it ran, and passes.
func flag(ran *atomic.Bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		ran.Store(true)
		return c.Next()
	}
}

// c.Next() leads into the group however a handler gets to it. c.Status and c.Type return the context itself, so a
// wrapper around it that waits for the call would be stepped around, and the rest of an all-of group with it.
func Test_NextReachedAnotherWay(t *testing.T) {
	t.Parallel()
	apps := map[string]func() *fiber.App{
		"default context": func() *fiber.App { return fiber.New() },
		"custom context":  func() *fiber.App { return fiber.NewWithCustomCtx(newCustomCtx) },
	}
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

// The methods get the app's own context, not a stand-in that fails their type assertions.
func Test_MethodsGetTheCustomContext(t *testing.T) {
	t.Parallel()
	check := func(c fiber.Ctx) error {
		if _, ok := c.(*customCtx); !ok {
			return errors.New("not the custom context")
		}
		return c.Next()
	}
	app := fiber.NewWithCustomCtx(newCustomCtx)
	app.Get("/", combine.Any(refuse("first"), combine.All(twice(check)...)), check, func(c fiber.Ctx) error { return c.SendString(granted) })

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, granted)
}

// All runs its handlers as a route runs the ones registered on it.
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
				return dump(t, app)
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

// A handler that calls c.Next() again runs the checks after it again. It never gets past one that way.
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

// Once a method let the request through, an error behind the group is the answer: no other method runs.
func Test_Any_ErrorBehindTheGroup(t *testing.T) {
	t.Parallel()
	var ran atomic.Bool
	app := fiber.New()
	app.Get("/", combine.Any(refuse("first"), pass, flag(&ran)), func(fiber.Ctx) error { return fiber.ErrTeapot })

	apptest.Expect(t, app, "/", fiber.StatusTeapot)
	require.False(t, ran.Load())
}

// A method that closed the connection, or gave the request another answer than its own, ends the group: a method after
// it could let through a request that was already dealt with.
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

// A handler behind the group may route the request again, which runs the group again.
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

// A method that timed out may still call c.Next(), when the request is being answered or long after. It goes on as it
// would have: the checks after it run before the handler does. No other request that runs a group at that time sees it.
func Test_TimedOutMethodGoesOn(t *testing.T) {
	t.Parallel()
	type counts struct{ after, handled int32 }
	const requests = 20
	for _, tc := range []struct {
		group func(slow, after fiber.Handler) fiber.Handler
		name  string
		want  counts
	}{
		{name: "any", want: counts{handled: requests}, group: func(slow, after fiber.Handler) fiber.Handler {
			return combine.Any(slow, after)
		}},
		{name: "all", want: counts{after: requests}, group: func(slow, after fiber.Handler) fiber.Handler {
			return combine.All(pass, slow, after)
		}},
		{name: "any in all", want: counts{after: requests}, group: func(slow, after fiber.Handler) fiber.Handler {
			return combine.All(combine.Any(refuse("first"), slow, pass), after)
		}},
		{name: "all in any", want: counts{after: requests}, group: func(slow, after fiber.Handler) fiber.Handler {
			return combine.Any(refuse("first"), combine.All(slow, after))
		}},
	} {
		for _, atDeadline := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/at the deadline %t", tc.name, atDeadline), func(t *testing.T) {
				t.Parallel()
				var after, handled atomic.Int32
				answered, done := make(chan struct{}), make(chan struct{}, requests)
				slow := timeout.New(func(c fiber.Ctx) error {
					defer func() { done <- struct{}{} }()
					<-c.Context().Done()
					if !atDeadline {
						<-answered
					}
					return c.Next()
				}, timeout.Config{Timeout: time.Millisecond})
				app := fiber.New()
				app.Get("/slow", tc.group(slow, func(c fiber.Ctx) error {
					after.Add(1)
					return c.SendStatus(fiber.StatusForbidden)
				}), func(c fiber.Ctx) error {
					handled.Add(1)
					return c.SendString(granted)
				})
				app.Get("/fast", combine.Any(refuse("first"), combine.All(twice(pass)...)), func(c fiber.Ctx) error { return c.SendString(granted) })

				for range requests {
					if resp := apptest.Do(t, app, "/slow"); !atDeadline { // a method that wakes up then may be in time
						require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
					}
				}
				close(answered)
				for range requests {
					apptest.ExpectBody(t, app, "/fast", fiber.StatusOK, granted)
					apptest.Recv(t, done, time.Second, "a method that timed out")
				}
				require.Equal(t, tc.want, counts{after: after.Load(), handled: handled.Load()})
			})
		}
	}
}

// The handler of a stream leaves the context to the goroutine that writes it.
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

// A panic that is recovered outside the group leaves nothing of the group on the context.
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

// A method that recovers from a panic of the ones after it answers for them, and the group goes on.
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
