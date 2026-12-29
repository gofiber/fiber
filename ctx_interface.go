// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"github.com/valyala/fasthttp"
)

// CustomCtx extends Ctx with the additional methods required by Fiber's
// internals and middleware helpers.
type CustomCtx interface {
	Ctx

	// Reset is a method to reset context fields by given request when to use server handlers.
	Reset(fctx *fasthttp.RequestCtx)

	// release is called before returning the context to the pool.
	release()

	// Abandon marks the context as abandoned. An abandoned context will not be
	// returned to the pool when ReleaseCtx is called. This is used by the timeout
	// middleware to return immediately while the handler goroutine continues.
	// The cleanup goroutine must call ForceRelease when the handler finishes,
	// unless ScheduleReclaim armed the reclaim, which then releases it.
	Abandon()

	// IsAbandoned returns true if the context has been abandoned.
	IsAbandoned() bool

	// ForceRelease releases an abandoned context back to the pool.
	// Must only be called after the handler goroutine has completely finished.
	// It does nothing once ScheduleReclaim armed the reclaim, or for a context that is not abandoned.
	ForceRelease()

	// Methods to use with next stack.
	getMethodInt() int
	getIndexRoute() int
	getTreePathHash() int
	pathSlashCount(app *App) int
	getDetectionPath() string
	getPath() string
	getPathOriginal() string
	getValues() *[maxParams]string
	getMatched() bool
	getSkipNonUseRoutes() bool
	getFirstMatchIndex() int
	getMuxState() *muxState
	setIndexHandler(handler int)
	setIndexRoute(route int)
	setMatched(matched bool)
	setSkipNonUseRoutes(skip bool)
	setFirstMatchIndex(index int)
	setRoute(route *Route)
}

// NewDefaultCtx constructs the default context implementation bound to the
// provided application.
func NewDefaultCtx(app *App) *DefaultCtx {
	// return ctx
	ctx := &DefaultCtx{
		// Set app reference
		app: app,
	}
	ctx.DefaultReq.c = ctx
	ctx.DefaultRes.c = ctx

	return ctx
}

// AcquireCtx retrieves a new Ctx from the pool.
func (app *App) AcquireCtx(fctx *fasthttp.RequestCtx) CustomCtx {
	ctx, ok := app.pool.Get().(CustomCtx)

	if !ok {
		panic(errCustomCtxTypeAssertion)
	}

	app.setHandlerCtxIfNeeded(ctx)

	ctx.Reset(fctx)

	return ctx
}

func (app *App) setHandlerCtxIfNeeded(ctx CustomCtx) {
	if app.hasCustomCtx || isCustomCtx(ctx) {
		ctx.setHandlerCtx(ctx)
	}
}

func isCustomCtx(ctx CustomCtx) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.(*DefaultCtx)
	return !ok
}

func (app *App) acquireDefaultCtx(fctx *fasthttp.RequestCtx) (*DefaultCtx, bool) {
	rawCtx := app.pool.Get()
	ctx, ok := app.prepareDefaultCtx(rawCtx, fctx)
	if !ok {
		app.pool.Put(rawCtx)
		return nil, false
	}

	return ctx, true
}

func (*App) prepareDefaultCtx(rawCtx any, fctx *fasthttp.RequestCtx) (*DefaultCtx, bool) {
	ctx, ok := rawCtx.(*DefaultCtx)
	if !ok {
		if _, ok := rawCtx.(CustomCtx); ok {
			return nil, false
		}
		panic(errDefaultCtxTypeAssertion)
	}

	ctx.Reset(fctx)

	return ctx, true
}

// ReleaseCtx releases the ctx back into the pool.
// If the context was abandoned (e.g., by timeout middleware), this is a no-op.
// Call ForceRelease only when you can guarantee no goroutines (including the
// requestHandler and ErrorHandler) still touch the context; the timeout
// middleware intentionally leaves abandoned contexts unreleased to avoid races.
func (app *App) ReleaseCtx(c CustomCtx) {
	if c.IsAbandoned() {
		// If reclamation was armed (see ScheduleReclaim), signal that the request
		// handler is done so the reclaimer can return the ctx to the pool. The ctx
		// is still not pooled here; the reclaimer does that once the handler also
		// finishes. Otherwise (e.g. SSE) leave it unreleased as before.
		c.signalReleased()
		return
	}
	c.release()
	app.pool.Put(c)
}

func (app *App) releaseDefaultCtx(c *DefaultCtx) {
	if c.IsAbandoned() {
		// See ReleaseCtx: signal armed reclamation, but never pool here.
		c.signalReleased()
		return
	}
	c.release()
	app.pool.Put(c)
}
