package fiber

import (
	"errors"
	"fmt"
	"strconv"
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

// hookCtx is a custom context. It embeds the DefaultCtx that a hook is installed on.
type hookCtx struct{ DefaultCtx }

// While a hook is installed, c.Next() runs it instead of the next handler or the next route, and the chain stays where
// it is. Only c.RestartRouting() runs other handlers in the meantime, without the hook.
func Test_NextHook(t *testing.T) {
	t.Parallel()
	require.Nil(t, nexthook.Of("not a context"))
	for name, app := range map[string]*App{"default": New(), "custom": NewWithCustomCtx(func(app *App) CustomCtx {
		return &hookCtx{DefaultCtx: *NewDefaultCtx(app)}
	})} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hook, other := &countingHook{}, 0
			app.Get("/", func(c Ctx) error {
				wrapper := struct{ Ctx }{c}
				ctx := nexthook.Of(wrapper) // leads to the context itself
				require.True(t, ctx.Is(c))
				require.False(t, ctx.Is(wrapper))
				require.False(t, ctx.Is(&hookCtx{}))
				require.Nil(t, ctx.Hook())

				ctx.SetHook(hook)
				require.True(t, c.IsMiddleware())
				require.NoError(t, errors.Join(c.Next(), wrapper.Next()))
				require.Equal(t, 2, hook.calls)
				ctx.SetHook(nil)
				return ctx.Next()
			}, func(c Ctx) error {
				ctx := nexthook.Of(c)
				ctx.SetHook(hook)
				require.True(t, c.IsFinal())
				require.NoError(t, c.Next())
				require.Equal(t, 3, hook.calls)

				c.Abandon() // before the restarts, so it is still this handler that goes on after them
				for path, want := range map[string]error{"/other": nil, "/none": ErrNotFound} {
					c.Path(path)
					require.ErrorIs(t, c.RestartRouting(), want)
					require.Same(t, hook, ctx.Hook())
				}
				require.Equal(t, 2, other)
				require.NoError(t, c.Next())
				require.Equal(t, 4, hook.calls)
				ctx.SetHook(nil)
				return c.SendString("last")
			})
			otherHandler := func(c Ctx) error {
				require.Nil(t, nexthook.Of(c).Hook())
				other++
				if other == 2 {
					return nil
				}
				return c.Next()
			}
			app.Get("/other", otherHandler, otherHandler)

			apptest.ExpectBody(t, app, "/", StatusOK, "last")
		})
	}
}

// If a context is given up on while handlers run without the hook, one of them may still be using it. The chain is
// wherever that handler got to, so nothing goes on from there until the context is used for another request.
func Test_NextHook_GivenUp(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error {
		c.Abandon()
		return nil
	})
	app.startupProcess()
	c, hook := apptest.CtxAs[*DefaultCtx](t, app), &countingHook{}
	ctx := nexthook.Of(c)
	for _, giveUp := range []func(){
		func() {
			ctx.SetHook(hook)
			require.NoError(t, c.RestartRouting())
		},
		func() { require.False(t, ctx.Resume(hook, ctx.Abandons()-1)) },
	} {
		giveUp()
		require.Nil(t, ctx.Hook())
		require.ErrorIs(t, c.Next(), ErrServiceUnavailable)
		require.ErrorIs(t, c.RestartRouting(), ErrServiceUnavailable)

		ctx.SetHook(hook) // whoever installed it may not get to remove it
		c.release()
		require.Nil(t, c.nextHook)
		c.Reset(&fasthttp.RequestCtx{})
		require.Zero(t, c.indexHandler)
	}
	require.NoError(t, c.RestartRouting())
}

// What a handler sets on the context for the rest of the request can be undone, whether or not it replaced something.
func Test_NextHook_RestoreSettings(t *testing.T) {
	t.Parallel()
	app := New()
	setters := map[string]func(c Ctx, n int){
		"nothing": func(Ctx, int) {},
		"views":   func(c Ctx, n int) { require.NoError(t, c.ViewBind(Map{"key": n, strconv.Itoa(n): n})) },
		"redirect": func(c Ctx, n int) {
			c.Redirect().Status(300+n).With("key", strconv.Itoa(n)).With(strconv.Itoa(n), "")
		},
		"bind": func(c Ctx, n int) { c.Bind().WithAutoHandling().SkipValidation(n == 1).MergeNested(n == 2) },
	}
	state := func(c *DefaultCtx) string {
		bind, redirect := *c.Bind(), c.Redirect()
		bind.ctx = nil
		return fmt.Sprint(c.viewBindMap, redirect.messages, redirect.status, bind)
	}
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, want := apptest.CtxAs[*DefaultCtx](t, app), apptest.CtxAs[*DefaultCtx](t, app)
			set(c, 1)
			set(want, 1)
			ctx, bind, redirect := nexthook.Of(c), c.bind, c.redirect
			saved := ctx.Settings()
			require.Equal(t, name == "nothing", saved == nil, "a request that set nothing costs no allocation")
			for range 2 {
				for _, set := range setters {
					set(c, 2)
				}
				ctx.RestoreSettings(saved)
				require.Equal(t, state(want), state(c))
			}
			// A handler in front may still hold them.
			require.True(t, bind == nil || bind == c.bind)
			require.True(t, redirect == nil || redirect == c.redirect)
		})
	}
}
