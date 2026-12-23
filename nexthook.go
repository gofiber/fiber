package fiber

import (
	"maps"
	"slices"
	"unsafe"

	"github.com/gofiber/fiber/v3/internal/nexthook"
)

// hookInstalled is a bit that is set in the handler index of a context while a hook is installed on it. It puts the
// index past the last handler of any route, so Next only looks for a hook once it has run out of handlers. That costs a
// request without a hook a single comparison.
//
// When RestartRouting finds a route, the index is set to the first handler of that route, which suspends the hook until
// RestartRouting returns (see Resume). If it finds none, the index and the hook stay as they are.
const hookInstalled = 1 << 30

// middleware/combine runs its handlers as part of the chain, so it needs a hook that their c.Next() calls. Only package
// fiber can install one on a context, and internal/nexthook cannot import fiber without a cycle, so fiber installs the
// accessor there.
//
// It is installed from init rather than New, so no request can reach the accessor before it is set.
func init() {
	nexthook.SetAccessor(func(c any) nexthook.Ctx {
		if d, ok := c.(*DefaultCtx); ok {
			return (*hookedCtx)(d)
		}
		// Every other Ctx embeds a DefaultCtx or wraps a Ctx, so it has the hooked method too.
		ctx, ok := c.(Ctx)
		if !ok {
			return nil
		}
		return ctx.hooked()
	})
}

// hookedCtx is the view of a DefaultCtx that internal/nexthook hands out. It is a separate type, so that its methods do
// not become part of the Ctx API.
type hookedCtx DefaultCtx

// Is implements nexthook.Ctx. It compares the two words of the interfaces: the type, and the pointer to the context.
// The type alone is not enough, since a handler can create a second context of the app's own type, and == panics if
// that type is not comparable.
func (c *hookedCtx) Is(ctx any) bool {
	if _, ok := ctx.(*DefaultCtx); ok {
		return true
	}
	own := any(c.handlerCtx)
	return *(*[2]uintptr)(unsafe.Pointer(&ctx)) == *(*[2]uintptr)(unsafe.Pointer(&own)) //nolint:gosec // G103: reading the interfaces' words, see above
}

// Next implements nexthook.Ctx.
func (c *hookedCtx) Next() error {
	return (*DefaultCtx)(c).Next()
}

// Hook implements nexthook.Ctx.
func (c *hookedCtx) Hook() nexthook.Hook {
	if c.indexHandler < hookInstalled {
		return nil
	}
	return c.nextHook
}

// SetHook implements nexthook.Ctx.
func (c *hookedCtx) SetHook(hook nexthook.Hook) {
	c.nextHook = hook
	if hook != nil {
		c.indexHandler |= hookInstalled
	} else {
		c.indexHandler &^= hookInstalled
	}
}

// Resume implements nexthook.Ctx.
func (c *hookedCtx) Resume(hook nexthook.Hook, abandons uint32) bool {
	if c.abandons.Load() != abandons {
		c.Stop()
		return false
	}
	c.SetHook(hook)
	return true
}

// Stop implements nexthook.Ctx.
func (c *hookedCtx) Stop() {
	c.stopped.Store(true)
}

// Restarts implements nexthook.Ctx.
func (c *hookedCtx) Restarts() int {
	return c.restarts
}

// Abandons implements nexthook.Ctx.
func (c *hookedCtx) Abandons() uint32 {
	return c.abandons.Load()
}

// ctxSettings is everything that handlers set on a Ctx itself for the rest of the request.
type ctxSettings struct {
	views    Map             // of ViewBind
	bind     Bind            // the options of Bind
	messages redirectionMsgs // of Redirect
	status   int             // of Redirect
}

// initialSettings are the settings of a request on which no handler has set anything.
var initialSettings = ctxSettings{status: StatusSeeOther, bind: Bind{shouldSkipErrHandling: true}}

// Settings implements nexthook.Ctx.
func (c *hookedCtx) Settings() any {
	if len(c.viewBindMap) == 0 && c.redirect == nil && c.bind == nil {
		return nil
	}
	s := initialSettings
	s.views = maps.Clone(c.viewBindMap)
	if c.redirect != nil {
		s.messages, s.status = slices.Clone(c.redirect.messages), c.redirect.status
	}
	if c.bind != nil {
		s.bind = *c.bind
	}
	return &s
}

// RestoreSettings implements nexthook.Ctx. It changes the Redirect and the Bind of c in place, since a handler in front
// may still hold them.
func (c *hookedCtx) RestoreSettings(settings any) {
	s, ok := settings.(*ctxSettings)
	if !ok {
		s = &initialSettings
	}
	clear(c.viewBindMap)
	maps.Copy(c.viewBindMap, s.views)
	if c.redirect != nil {
		c.redirect.messages, c.redirect.status = append(c.redirect.messages[:0], s.messages...), s.status
	}
	if c.bind != nil {
		*c.bind = s.bind
	}
}
