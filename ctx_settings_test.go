package fiber

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/ctxsettings"
)

// What a handler sets on the context for the rest of the request can be undone, whether or not it replaced something.
func Test_CtxSettings(t *testing.T) {
	t.Parallel()
	ctxsettings.SetAccessor(struct{ ctxsettings.Accessor }{}) // the accessor that init installed stays
	app := New()
	setters := map[string]func(c *DefaultCtx, n int){
		"nothing": func(*DefaultCtx, int) {},
		"views":   func(c *DefaultCtx, n int) { require.NoError(t, c.ViewBind(Map{"key": n, strconv.Itoa(n): n})) },
		"redirect": func(c *DefaultCtx, n int) {
			c.Redirect().Status(300+n).With("key", strconv.Itoa(n)).With(strconv.Itoa(n), "")
		},
		"bind": func(c *DefaultCtx, n int) { c.Bind().WithAutoHandling().SkipValidation(n == 1).MergeNested(n == 2) },
		"next": func(c *DefaultCtx, _ int) { c.isNextDone, c.isNextOK = true, true },
	}
	state := func(c *DefaultCtx) string {
		bind, redirect := *c.Bind(), c.Redirect()
		require.Same(t, c, bind.ctx)
		bind.ctx = nil
		return fmt.Sprint(c.viewBindMap, redirect.messages, redirect.status, bind, c.isNextDone, c.isNextOK)
	}
	for name, set := range setters {
		c, want := apptest.CtxAs[*DefaultCtx](t, app), apptest.CtxAs[*DefaultCtx](t, app)
		set(c, 1)
		set(want, 1)
		bind, redirect := c.bind, c.redirect
		saved := ctxsettings.Save(struct{ Ctx }{c}) // a wrapper leads to the context as well
		own := ownReqCtx{c}                         // and so does a context with a Req of its own
		require.Equal(t, name == "nothing", saved == nil, "a request that set nothing costs no allocation")
		for _, ctx := range []Ctx{c, own} {
			for _, set := range setters {
				set(c, 2)
			}
			ctxsettings.Restore(ctx, saved)
			require.Equal(t, state(want), state(c), name)
		}
		// A handler in front may still hold them.
		require.True(t, bind == nil || bind == c.bind, name)
		require.True(t, redirect == nil || redirect == c.redirect, name)

		// One that has a Redirect of its own too is left alone.
		require.Nil(t, ctxsettings.Save(ownRedirectCtx{own}))
		ctxsettings.Restore(ownRedirectCtx{own}, nil)
		require.Equal(t, state(want), state(c), name)
	}
	require.Nil(t, ctxsettings.Save("not a context"))
}

// ownReqCtx is a context with a Req of its own.
type ownReqCtx struct{ Ctx }

func (c ownReqCtx) Req() Req { return struct{ Req }{c.Ctx.Req()} }

// ownRedirectCtx is a context with a Req and a Redirect of its own.
type ownRedirectCtx struct{ ownReqCtx }

func (ownRedirectCtx) Redirect() *Redirect { return nil }
