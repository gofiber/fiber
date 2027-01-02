package fiber

import (
	"maps"
	"slices"

	"github.com/gofiber/fiber/v3/internal/ctxsettings"
)

// middleware/combine undoes what a handler set on the context when that handler refused the request. The fields that
// hold these settings are private, and internal/ctxsettings cannot import fiber without a cycle, so fiber installs the
// accessor there. It does so from init rather than New, so no request can reach the accessor before it is set.
func init() {
	ctxsettings.SetAccessor(settingsAccessor{})
}

// ctxSettings is everything that handlers change on a Ctx itself for the rest of the request.
type ctxSettings struct {
	views      Map             // of ViewBind
	bind       Bind            // the options of Bind
	messages   redirectionMsgs // of Redirect
	status     int             // of Redirect
	isNextDone bool            // of Next and App.ErrorHandler, see DefaultCtx
	isNextOK   bool            // of Next and App.ErrorHandler, see DefaultCtx
}

// initialSettings are the settings of a request on which no handler has set anything.
var initialSettings = ctxSettings{status: StatusSeeOther, bind: Bind{shouldSkipErrHandling: true}}

// settingsAccessor implements ctxsettings.Accessor.
type settingsAccessor struct{}

// defaultOf returns the DefaultCtx of ctx. Every other Ctx embeds one or wraps a Ctx, so its Req leads there, or its
// Redirect if it has a Req of its own. If it has both, defaultOf returns nil.
func (settingsAccessor) defaultOf(ctx any) *DefaultCtx {
	switch c := ctx.(type) {
	case *DefaultCtx:
		return c
	case Ctx:
		if req, ok := c.Req().(*DefaultReq); ok {
			return req.c
		}
		if redirect := c.Redirect(); redirect != nil {
			return redirect.c
		}
	}
	return nil
}

// IsParamOverridden implements ctxsettings.Accessor.
func (a settingsAccessor) IsParamOverridden(ctx any, name string) bool {
	c := a.defaultOf(ctx)
	if c == nil || c.overridden.bits == 0 || c.overridden.route != c.route {
		return false
	}
	i := paramIndex(c, name)
	return i >= 0 && c.overridden.bits&(1<<i) != 0
}

// Save implements ctxsettings.Accessor.
func (a settingsAccessor) Save(ctx any) any {
	c := a.defaultOf(ctx)
	if c == nil || len(c.viewBindMap) == 0 && c.redirect == nil && c.bind == nil && !c.isNextDone && !c.isNextOK {
		return nil
	}
	s := initialSettings
	s.isNextDone, s.isNextOK = c.isNextDone, c.isNextOK
	s.views = maps.Clone(c.viewBindMap)
	if c.redirect != nil {
		s.messages, s.status = slices.Clone(c.redirect.messages), c.redirect.status
	}
	if c.bind != nil {
		s.bind = *c.bind
	}
	return &s
}

// Restore implements ctxsettings.Accessor. It changes the Redirect and the Bind of the context in place, since a
// handler in front may still hold them.
func (a settingsAccessor) Restore(ctx, settings any) {
	c := a.defaultOf(ctx)
	if c == nil {
		return
	}
	s, ok := settings.(*ctxSettings)
	if !ok {
		s = &initialSettings
	}
	c.isNextDone, c.isNextOK = s.isNextDone, s.isNextOK
	clear(c.viewBindMap)
	maps.Copy(c.viewBindMap, s.views)
	if c.redirect != nil {
		c.redirect.messages, c.redirect.status = append(c.redirect.messages[:0], s.messages...), s.status
	}
	if c.bind != nil {
		*c.bind = s.bind
	}
}
