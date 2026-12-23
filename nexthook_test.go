package fiber

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/nexthook"
)

// countingHook is a nexthook.Hook that counts how often c.Next() ran it.
type countingHook struct{ calls int }

func (h *countingHook) Next() error {
	h.calls++
	return nil
}

// hookCustomCtx is a custom context. It embeds the DefaultCtx that a hook is installed on.
type hookCustomCtx struct{ DefaultCtx }

// forEachHookCtx runs test with each kind of context that a middleware can get: the default one, a custom one, and a
// wrapper made by another middleware, which only has the methods of the Ctx interface.
func forEachHookCtx(t *testing.T, test func(t *testing.T, app *App, wrap func(Ctx) Ctx)) {
	t.Helper()
	same := func(c Ctx) Ctx { return c }
	for _, tc := range []struct {
		newApp func() *App
		wrap   func(Ctx) Ctx
		name   string
	}{
		{name: "default", newApp: func() *App { return New() }, wrap: same},
		{name: "custom", newApp: func() *App {
			return NewWithCustomCtx(func(app *App) CustomCtx { return &hookCustomCtx{DefaultCtx: *NewDefaultCtx(app)} })
		}, wrap: same},
		{name: "wrapped", newApp: func() *App { return New() }, wrap: func(c Ctx) Ctx { return struct{ Ctx }{c} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			test(t, tc.newApp(), tc.wrap)
		})
	}
}

func Test_NextHook_ReplacesTheNextHandler(t *testing.T) {
	t.Parallel()
	forEachHookCtx(t, func(t *testing.T, app *App, wrap func(Ctx) Ctx) {
		t.Helper()
		hook := &countingHook{}
		app.Get("/", func(c Ctx) error {
			c = wrap(c)
			ctx := nexthook.Of(c)
			require.Nil(t, ctx.Hook())

			ctx.SetHook(hook)
			require.Same(t, hook, ctx.Hook())
			require.NoError(t, c.Next())
			require.NoError(t, c.Next())
			require.Equal(t, 2, hook.calls, "every c.Next() runs the hook")

			ctx.SetHook(nil)
			require.Nil(t, ctx.Hook())
			return c.Next()
		}, func(c Ctx) error { return c.SendString("next") })

		apptest.ExpectBody(t, app, "/", StatusOK, "next")
		require.Equal(t, 2, hook.calls)
	})
}

// In the last handler of a route, c.Next() goes on to the next route, so the hook has to work there too.
func Test_NextHook_ReplacesTheNextRoute(t *testing.T) {
	t.Parallel()
	forEachHookCtx(t, func(t *testing.T, app *App, wrap func(Ctx) Ctx) {
		t.Helper()
		hook := &countingHook{}
		app.Use(func(c Ctx) error {
			c = wrap(c)
			nexthook.Of(c).SetHook(hook)
			require.NoError(t, c.Next())
			nexthook.Of(c).SetHook(nil)
			return c.Next()
		})
		app.Get("/", func(c Ctx) error { return c.SendString("route") })

		apptest.ExpectBody(t, app, "/", StatusOK, "route")
		require.Equal(t, 1, hook.calls)
	})
}

func Test_NextHook_KeepsTheHandlerPosition(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error {
		ctx := nexthook.Of(c)
		ctx.SetHook(&countingHook{})
		require.True(t, c.IsMiddleware())
		require.False(t, c.IsFinal())
		require.NoError(t, c.Next())
		require.True(t, c.IsMiddleware(), "running the hook does not move the chain on")
		ctx.SetHook(nil)
		return c.Next()
	}, func(c Ctx) error {
		ctx := nexthook.Of(c)
		ctx.SetHook(&countingHook{})
		require.False(t, c.IsMiddleware())
		require.True(t, c.IsFinal())
		ctx.SetHook(nil)
		return c.SendString("last")
	})

	apptest.ExpectBody(t, app, "/", StatusOK, "last")
}

// RestartRouting starts over from the first route, so the hook of the handler that called it must not cut the new run
// short. The hook is back when RestartRouting returns, whether or not a route served the request.
func Test_NextHook_RestartRoutingSuspendsIt(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]error{"/served": nil, "/unknown": ErrNotFound} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			forEachHookCtx(t, func(t *testing.T, app *App, wrap func(Ctx) Ctx) {
				t.Helper()
				hook, ran := &countingHook{}, 0
				app.Get("/", func(c Ctx) error {
					c = wrap(c)
					ctx := nexthook.Of(c)
					ctx.SetHook(hook)
					c.Abandon() // before the restart, so it is still this handler that goes on
					c.Path(path)
					require.ErrorIs(t, c.RestartRouting(), want)
					require.Zero(t, hook.calls)
					require.Same(t, hook, ctx.Hook())
					require.NoError(t, c.Next())
					ctx.SetHook(nil)
					return nil
				}, func(Ctx) error { return ErrTeapot })
				suspended := func(c Ctx) error {
					ran++
					require.Nil(t, nexthook.Of(wrap(c)).Hook())
					return c.Next()
				}
				app.Get("/served", suspended, suspended, func(c Ctx) error { return c.SendString("served") })

				apptest.Expect(t, app, "/", StatusOK)
				require.Equal(t, 1, hook.calls)
				require.Equal(t, want == nil, ran == 2)
			})
		})
	}
}

// If the context was given up on, a handler of the route that was found may still be running on it, so the hook stays
// off. The chain is wherever that handler got to, so c.Next() does not go on from there, and the routing cannot be
// restarted.
func Test_NextHook_RestartRoutingGivenUpOn(t *testing.T) {
	t.Parallel()
	forEachHookCtx(t, func(t *testing.T, app *App, wrap func(Ctx) Ctx) {
		t.Helper()
		hook := &countingHook{}
		app.Get("/", func(c Ctx) error {
			nexthook.Of(wrap(c)).SetHook(hook)
			c.Path("/slow")
			require.NoError(t, c.RestartRouting())
			require.ErrorIs(t, wrap(c).Next(), ErrServiceUnavailable)
			require.ErrorIs(t, wrap(c).RestartRouting(), ErrServiceUnavailable)
			require.Zero(t, hook.calls)
			return nil
		})
		app.Get("/slow", func(c Ctx) error {
			c.Abandon()
			return nil
		}, func(Ctx) error { return ErrTeapot })

		apptest.Expect(t, app, "/", StatusOK)
	})
}

// If a context was given up on, as after a timeout, whoever installed the hook does not remove it, so release has to.
func Test_NextHook_ReleaseRemovesIt(t *testing.T) {
	t.Parallel()
	app := New()
	c, ok := app.AcquireCtx(&fasthttp.RequestCtx{}).(*DefaultCtx)
	require.True(t, ok)
	ctx := nexthook.Of(c)
	ctx.SetHook(&countingHook{})
	before := ctx.Abandons()
	c.Abandon()
	require.False(t, ctx.Resume(nil, before))
	require.ErrorIs(t, c.Next(), ErrServiceUnavailable)

	c.release()
	require.Nil(t, c.nextHook)
	require.False(t, c.stopped.Load())
	c.Reset(&fasthttp.RequestCtx{})
	require.Zero(t, c.indexHandler)
	app.ReleaseCtx(c)
}

// What a handler sets on the context for the rest of the request can be undone, whether or not it replaced something.
func Test_NextHook_RestoreSettings(t *testing.T) {
	t.Parallel()
	forEachHookCtx(t, func(t *testing.T, app *App, wrap func(Ctx) Ctx) {
		t.Helper()
		type state struct {
			views                     Map
			messages                  redirectionMsgs
			status                    int
			auto, skip, report, merge bool
		}
		read := func(c Ctx) state {
			views := Map{}
			maps.Copy(views, c.hooked().viewBindMap)
			b, r := c.Bind(), c.Redirect()
			return state{
				views: views, messages: append(redirectionMsgs{}, r.messages...), status: r.status,
				auto: !b.shouldSkipErrHandling, skip: b.ValidationSkipped(), report: !b.shouldSkipReport, merge: b.MergesNested(),
			}
		}
		change := func(c Ctx, value string) {
			require.NoError(t, c.ViewBind(Map{"key": value, value: value}))
			c.Redirect().Status(StatusFound).With("key", value).With(value, value)
			c.Bind().WithAutoHandling().SkipValidation(true).MergeNested(true)
		}

		untouched := wrap(apptest.Ctx(t, app))
		ctx := nexthook.Of(untouched)
		saved := ctx.Settings()
		require.Nil(t, saved, "a request that set nothing costs no allocation")
		change(untouched, "refused")
		ctx.RestoreSettings(saved)
		require.Equal(t, read(wrap(apptest.Ctx(t, app))), read(untouched))

		used := wrap(apptest.Ctx(t, app))
		ctx = nexthook.Of(used)
		require.NoError(t, used.ViewBind(Map{"key": "outer"}))
		redirect, bind := used.Redirect().With("key", "outer"), used.Bind().SkipValidation(true)
		want := read(used)
		saved = ctx.Settings()
		for range 2 {
			change(used, "refused")
			require.NotEqual(t, want, read(used))
			ctx.RestoreSettings(saved)
			require.Equal(t, want, read(used))
		}
		require.Same(t, redirect, used.Redirect(), "a handler up the chain may hold it")
		require.Same(t, bind, used.Bind(), "a handler up the chain may hold it")
	})
}
