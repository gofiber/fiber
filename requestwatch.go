package fiber

import (
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3/internal/requestwatch"
)

// requestWatcher is told what the handlers of an app do with its requests. openapi.Learn attaches one.
type requestWatcher = requestwatch.Watcher[Ctx]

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
	}, func(a any) bool {
		c, ok := a.(Ctx)
		return ok && watching.Load() && holdsWatchedValue(c)
	}, func(a any) {
		if c, ok := a.(Ctx); ok {
			watchRecoded(c)
		}
	})
}

// watchState is what a context keeps for the watcher of its app.
type watchState struct {
	watchedRequest
	// mu is held while the watcher is called, because it looks at the route of the context. Two goroutines can use an
	// abandoned context: the handler that keeps it, and those in front of it. So Abandon waits for a call that is still
	// being made, and so does whoever then calls Next.
	mu sync.Mutex
}

// watchedRequest is the part of watchState that starts over with each request. mu does not, because a goroutine that a
// handler left behind without calling Abandon can be holding it.
type watchedRequest struct {
	watcher requestWatcher
	note    requestwatch.Note
	// isReleased is set once the request handler is done with an abandoned context.
	isReleased atomic.Bool
	// isNextDone is set once a Next has returned since the last handler started. In contrast to DefaultCtx.isNextDone,
	// that includes a Next that stayed within the route.
	isNextDone bool
	isPaused   bool // an ErrorHandler runs, which is not one of the handlers of c.route
	isRoutedOn bool // a handler called Next on the abandoned context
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
	c.watched.watchedRequest = watchedRequest{watcher: *watcher}
}

// entersNext reports whether Next was called by a handler. It then goes on in watchedNext, which calls Next once more for
// what Next does without a watcher. This way, a request without a watcher does not pay for the defer.
func (w *watchState) entersNext() bool {
	w.isInNext = !w.isInNext
	return w.isInNext
}

// watchedNext is Next for an app with a watcher.
func (c *DefaultCtx) watchedNext() error {
	defer c.watchNextDone(c.watchNext())
	return c.Next()
}

// watchNext notes that a handler calls Next or RestartRouting. The result is for watchNextDone.
func (c *DefaultCtx) watchNext() (wasAbandoned bool) { //nolint:nonamedreturns // it reads better named
	wasAbandoned = c.isAbandoned.Load()
	if wasAbandoned {
		c.watched.mu.Lock()
		c.watched.isRoutedOn = true
		c.watched.mu.Unlock()
	}
	c.watched.isNextDone, c.watched.isPaused = false, false
	return wasAbandoned
}

// watchNextDone notes that Next has returned to the handler that called it. It is deferred, because a middleware may
// recover from a panic behind Next. If a handler behind Next has abandoned the context, that one still runs.
func (c *DefaultCtx) watchNextDone(wasAbandoned bool) { //nolint:revive // flag-parameter: it is what watchNext returned
	if wasAbandoned || !c.isAbandoned.Load() {
		c.watched.isNextDone = true
	}
}

// core makes a custom context, which embeds a DefaultCtx, return it. It is declared outside of ctx.go, req.go and
// res.go, so Ctx does not have it, and neither does a mock that embeds Ctx.
func (c *DefaultCtx) core() *DefaultCtx { return c }

// lockWatched returns the DefaultCtx that c is, embeds or wraps, if its app has a watcher, and locks its watched.mu,
// which the caller has to unlock. It returns nil for a mock, whose methods may not work.
//
// The watcher is given this DefaultCtx, even if the app has a custom context: the methods of that one can do anything,
// and a read by name would wait for the lock forever.
func lockWatched(c Ctx) *DefaultCtx {
	core, ok := c.(*DefaultCtx)
	if !ok {
		if wrapper, isWrapper := c.(requestwatch.Wrapper[Ctx]); isWrapper {
			return lockWatched(wrapper.Wrapped(requestwatch.Token{}))
		}
		custom, isReal := c.(interface{ core() *DefaultCtx })
		if !isReal {
			return nil
		}
		core = custom.core()
	}
	if core == nil || core.watched == nil {
		return nil
	}
	core.watched.mu.Lock()
	return core
}

// isShared reports whether another goroutine may be using the abandoned context. Once the request handler is done with
// it, only the handler that keeps it is left, as with the stream of the sse middleware. That is not certain if a timeout
// gave up on the handler, because timeouts can be nested.
func (c *DefaultCtx) isShared() bool {
	return c.isAbandoned.Load() && (!c.watched.isReleased.Load() || c.fasthttp.LastTimeoutErrorResponse() != nil)
}

// runningHandler returns the index of the handler of c.route that runs. It returns false if that is not certain.
func (c *DefaultCtx) runningHandler() (int, bool) {
	if c.isShared() || c.watched.isNextDone || c.watched.isPaused || c.route == nil || c.indexHandler >= len(c.route.Handlers) {
		return 0, false
	}
	return c.indexHandler, true
}

// watchBind tells the watcher of the app that a handler binds.
func watchBind(c Ctx, bind requestwatch.Bind) {
	core := lockWatched(c)
	if core == nil {
		return
	}
	defer core.watched.mu.Unlock()
	if handler, ok := core.runningHandler(); ok {
		core.watched.watcher.Bind(core, handler, bind)
	}
}

// watchRead tells the watcher of the app that a handler reads a value by name and parses it into typ.
func watchRead(c Ctx, source, key string, typ reflect.Type) {
	core := lockWatched(c)
	if core == nil {
		return
	}
	defer core.watched.mu.Unlock()
	if handler, ok := core.runningHandler(); ok {
		core.watched.watcher.Read(core, requestwatch.Read{Type: typ, Key: key, Source: source, Handler: handler})
	}
}

// foundRoute reports whether the router found a route for the request. It did not if it ran out of routes behind a
// middleware.
func (c *DefaultCtx) foundRoute() bool {
	return c.route != nil && (!c.route.use || c.indexHandler < len(c.route.Handlers))
}

// watchEncode tells the watcher of the app that value was written to the response. After a timeout has answered, the
// value is not sent.
func watchEncode(c Ctx, value any) {
	core := lockWatched(c)
	if core == nil {
		return
	}
	defer core.watched.mu.Unlock()
	if !core.isAbandoned.Load() && core.foundRoute() {
		core.watched.watcher.Encode(core, value, &core.watched.note)
	}
}

// holdsWatchedValue reports whether the body of the response still is the value that was encoded last.
func holdsWatchedValue(c Ctx) bool {
	core := lockWatched(c)
	if core == nil {
		return false
	}
	defer core.watched.mu.Unlock()
	resp := &core.fasthttp.Response
	return !resp.IsBodyStream() && core.watched.note.HasBody(resp.Body())
}

// watchRecoded notes that the body of the response is the same value in another content coding now.
func watchRecoded(c Ctx) {
	core := lockWatched(c)
	if core == nil {
		return
	}
	defer core.watched.mu.Unlock()
	if resp := &core.fasthttp.Response; !resp.IsBodyStream() {
		core.watched.note.SetBody(resp.Body())
	}
}

// watchResponse tells the watcher of the app that the response to the request of c is complete.
func watchResponse(c Ctx) {
	core := lockWatched(c)
	if core == nil {
		return
	}
	defer core.watched.mu.Unlock()
	switch {
	case core.fasthttp.LastTimeoutErrorResponse() != nil:
		// The server sends another response, and the handler may still be writing to the one of c.
	case core.watched.isRoutedOn || !core.foundRoute():
	case core.isAbandoned.Load() && core.route.use:
		// The middleware that keeps the context can change the path and route again at any time.
	default:
		core.watched.watcher.Respond(core, &core.watched.note)
	}
	core.watched.note = requestwatch.Note{} // a context in the pool must not hold on to what was sent
}

// pauseWatch is called before an ErrorHandler runs, which is not one of the handlers of c.route. Pass the
// result to resumeWatch afterwards.
func pauseWatch(c Ctx) (wasPaused bool) { //nolint:nonamedreturns // it reads better named
	if core := lockWatched(c); core != nil {
		defer core.watched.mu.Unlock()
		if !core.isShared() {
			wasPaused, core.watched.isPaused = core.watched.isPaused, true
		}
	}
	return wasPaused
}

// resumeWatch undoes pauseWatch.
func resumeWatch(c Ctx, wasPaused bool) { //nolint:revive // flag-parameter: it is what pauseWatch returned
	if core := lockWatched(c); core != nil {
		defer core.watched.mu.Unlock()
		if !core.isShared() {
			core.watched.isPaused = wasPaused
		}
	}
}
