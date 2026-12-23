package fiber

import (
	"maps"
	"slices"
	"unsafe"

	"github.com/gofiber/fiber/v3/internal/nexthook"
)

// hookInstalled is set in the handler index of a context while a hook is installed on it. It puts the index past the
// last handler of any route, so Next looks for a hook only once it ran out of handlers, and costs a request without
// one a single comparison.
//
// A route that RestartRouting finds sets the index to its first handler, which suspends the hook until RestartRouting
// returns (see Resume). When there is no such route, the index and the hook stay as they are.
const hookInstalled = 1 << 30

// middleware/combine runs its handlers inside the chain and has to be what their c.Next() runs. Only package fiber can
// install that on a context, and internal/nexthook cannot import fiber without a cycle, so fiber installs the accessor
// there.
//
// It is installed from init rather than New, so no request can reach the accessor before it is set.
func init() {
	nexthook.SetAccessor(func(c any) nexthook.Ctx {
		if d, ok := c.(*DefaultCtx); ok {
			return (*hookedCtx)(d)
		}
		// Every other Ctx embeds a DefaultCtx or wraps a Ctx, and has its hooked.
		ctx, ok := c.(Ctx)
		if !ok {
			return nil
		}
		return ctx.hooked()
	})
}

// hookedCtx is a DefaultCtx as internal/nexthook hands it out. It is a type of its own, so that its methods do not
// join the API of Ctx.
type hookedCtx DefaultCtx

// Is implements nexthook.Ctx. The type of a custom context is not enough, as a handler can make another one of it, and
// == panics for one that cannot be compared. So it goes by the two words of the interface: the type, and the pointer to
// the context.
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

// ctxSettings is what handlers set on a Ctx itself for the rest of the request.
type ctxSettings struct {
	views    Map             // of ViewBind
	bind     Bind            // the options of Bind
	messages redirectionMsgs // of Redirect
	status   int             // of Redirect
}

// initialSettings are those of a request that set nothing.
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

// RestoreSettings implements nexthook.Ctx. It changes the Redirect and the Bind of c in place, since a handler up the
// chain may hold them.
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
