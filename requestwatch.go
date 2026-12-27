package fiber

import (
	"reflect"
	"sync/atomic"

	"github.com/gofiber/fiber/v3/internal/requestwatch"
)

// requestWatcher is told what the handlers of an app do with its requests. openapi.Learn attaches one.
type requestWatcher = requestwatch.Watcher[Ctx, BindData]

// watching is set once any app has a watcher. Until then, requests only pay for loading it.
var watching atomic.Bool

func init() {
	requestwatch.Install(func(a, w any) {
		app, isApp := a.(*App)
		watcher, isWatcher := w.(requestWatcher)
		if isApp && isWatcher && app.watcher.CompareAndSwap(nil, &watcher) {
			watching.Store(true)
		}
	}, func(a any) any {
		if app, ok := a.(*App); ok {
			if watcher := app.watcher.Load(); watcher != nil {
				return *watcher
			}
		}
		return nil
	})
}

// watchState is what a context keeps for the watcher of its app. Two goroutines can use the context at the same time once
// it is abandoned: the handler that keeps it, and those in front of it. From then on the latter only touch isReleased.
type watchState struct {
	watcher requestWatcher
	note    requestwatch.Note
	// isReleased is set once the request handler is done with an abandoned context.
	isReleased atomic.Bool
	// isNextDone is set once a Next has returned since the last handler started. In contrast to DefaultCtx.isNextDone,
	// that includes a Next that stayed within the route.
	isNextDone bool
	isInNext   bool // see entersNext
}

// watch prepares the context for a request, if its app has a watcher. Reset runs for every request of every app, so this
// is not compiled into it.
//
//go:noinline
func (c *DefaultCtx) watch() {
	watcher := c.app.watcher.Load()
	if watcher == nil {
		return
	}
	if c.watched == nil {
		c.watched = &watchState{}
	}
	*c.watched = watchState{watcher: *watcher}
}

// entersNext reports whether Next was called by a handler. It then goes on in watchedNext, which calls Next once more for
// what Next does without a watcher. This way, a request without a watcher does not pay for the defer.
func (w *watchState) entersNext() bool {
	w.isInNext = !w.isInNext
	return w.isInNext
}

// watchedNext is Next for an app with a watcher.
func (c *DefaultCtx) watchedNext() error {
	c.watched.isNextDone = false
	defer c.watchNextDone()
	return c.Next()
}

// watchNextDone notes that Next has returned to the handler that called it. It is deferred, because a middleware may
// recover from a panic behind Next.
func (c *DefaultCtx) watchNextDone() {
	if !c.isAbandoned.Load() {
		c.watched.isNextDone = true
	}
}

// core makes a custom context, which embeds a DefaultCtx, return it. It is declared outside of ctx.go, req.go and
// res.go, so Ctx does not have it, and neither does a mock that embeds Ctx.
func (c *DefaultCtx) core() *DefaultCtx { return c }

// watchedCore returns the DefaultCtx that c is or embeds, if its app has a watcher. It returns nil for a mock, whose
// methods may not work.
func watchedCore(c Ctx) *DefaultCtx {
	core, ok := c.(*DefaultCtx)
	if !ok {
		custom, isReal := c.(interface{ core() *DefaultCtx })
		if !isReal {
			return nil
		}
		core = custom.core()
	}
	if core == nil || core.watched == nil {
		return nil
	}
	return core
}

// runningHandler returns the index of the handler of c.route that runs, for a context whose app has a watcher. It
// returns false if that is not certain.
func (c *DefaultCtx) runningHandler() (int, bool) {
	// The handler that keeps an abandoned context runs at the same time as those in front of it. Once these are done,
	// it is the only one, as with the stream of the sse middleware, unless a timeout gave up on it.
	if c.isAbandoned.Load() && (!c.watched.isReleased.Load() || c.fasthttp.LastTimeoutErrorResponse() != nil) {
		return 0, false
	}
	if c.watched.isNextDone || c.route == nil || c.indexHandler >= len(c.route.Handlers) {
		return 0, false
	}
	return c.indexHandler, true
}

// watchBind tells the watcher of the app that a handler binds.
func watchBind(c Ctx, bind BindData) {
	core := watchedCore(c)
	if core == nil {
		return
	}
	if handler, ok := core.runningHandler(); ok {
		core.watched.watcher.Bind(core.ctxForHandlers(), handler, bind)
	}
}

// watchRead tells the watcher of the app that a handler reads a value by name and parses it into typ.
func watchRead(c Ctx, source, key string, typ reflect.Type) {
	core := watchedCore(c)
	if core == nil {
		return
	}
	if handler, ok := core.runningHandler(); ok {
		core.watched.watcher.Read(core.ctxForHandlers(), requestwatch.Read{Type: typ, Key: key, Source: source, Handler: handler})
	}
}

// foundRoute reports whether the router found a route for the request. It did not if it ran out of routes behind a
// middleware.
func (c *DefaultCtx) foundRoute() bool {
	return c.route != nil && (!c.route.use || c.indexHandler < len(c.route.Handlers))
}

// watchEncode tells the watcher of the app that value was written to the response. After a timeout has answered, the
// value is not sent.
func watchEncode(c *DefaultCtx, value any) {
	if c.watched != nil && !c.isAbandoned.Load() && c.foundRoute() {
		c.watched.watcher.Encode(c.ctxForHandlers(), value, &c.watched.note)
	}
}

// watchResponse tells the watcher of the app that the response to the request of c is complete. After a timeout has
// answered, the server sends another response, and the handler may still be writing to the one of c.
func watchResponse(c Ctx) {
	if core := watchedCore(c); core != nil && core.fasthttp.LastTimeoutErrorResponse() == nil && core.foundRoute() {
		core.watched.watcher.Respond(core.ctxForHandlers(), &core.watched.note)
	}
}

// pauseWatch is called before an ErrorHandler or a hook runs, which is not one of the handlers of c.route. Pass the
// result to resumeWatch afterwards.
func pauseWatch(c Ctx) (wasDone bool) { //nolint:nonamedreturns // it reads better named
	if core := watchedCore(c); core != nil && !core.isAbandoned.Load() {
		wasDone, core.watched.isNextDone = core.watched.isNextDone, true
	}
	return wasDone
}

// resumeWatch undoes pauseWatch.
func resumeWatch(c Ctx, wasDone bool) { //nolint:revive // flag-parameter: it is what pauseWatch returned
	if core := watchedCore(c); core != nil && !core.isAbandoned.Load() {
		core.watched.isNextDone = wasDone
	}
}
