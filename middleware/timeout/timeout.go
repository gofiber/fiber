package timeout

import (
	"context"
	"errors"
	"io"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/gofiber/fiber/v3/internal/ctxlocal"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/internal/personalheader"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/log"
)

type contextKey int

const (
	// timeoutContextKey holds the context a timeout.New handed to its handler goroutine.
	timeoutContextKey contextKey = iota
	// requestKey holds the *request the timeout.New of one request share.
	requestKey
)

// request is shared by the nested timeout.New of one request, whose timers fire on different goroutines.
type request struct {
	held     *fasthttp.Response       // the timeout response a fasthttp route handler answered with first, under answer
	answer   wiretarget.TimeoutAnswer // locked while one of them answers, so only one writes the timeout response
	answered atomic.Bool              // set once one has started to answer
	adopted  bool                     // whether answer adopted held, under answer
}

// CtxCopyOmits leaves it out of a copy of the request (see fiber.CopyCtx): a timeout.New that runs on the copy answers
// for the copy alone.
func (*request) CtxCopyOmits() bool { return true }

// snapshot is what OnTimeout sees after the deadline, or the header alone without one, taken before the handler
// starts: from then on the handler owns ctx and may still write any of it.
type snapshot struct {
	layers  *cookielayer.State
	request wiretarget.Request
	locals  []local
	req     fasthttp.RequestHeader
	uri     fasthttp.URI
	resp    fasthttp.ResponseHeader
}

type local struct{ key, value any }

var snapshotPool = sync.Pool{New: func() any { return new(snapshot) }}

// New enforces a timeout for each incoming request. It replaces the request's
// context with one that has the configured deadline, which is exposed through
// c.Context(). Handlers can detect the timeout by listening on c.Context().Done()
// and return early.
//
// When a timeout occurs, the middleware returns immediately with fiber.ErrServiceUnavailable
// (or the error OnTimeout returns, if it returns one). The status is 503, not 408: a slow handler
// is a server-side delay, and 408 (RFC 9110 §15.5.9) invites the client to resend a
// request whose handler may still be running. The handler goroutine can continue
// safely, and resources are recycled when it finishes via the Abandon/ForceRelease
// mechanism.
func New(h fiber.Handler, config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	wiretarget.UseTimeouts()

	return handlerinfo.Describe(func(ctx fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(ctx) {
			return h(ctx)
		}

		timeout := cfg.Timeout
		if timeout <= 0 {
			return h(ctx)
		}

		// Create timeout context - handler can check c.Context().Done()
		parent := ctx.Context()
		deadline := time.Now().Add(timeout)
		req, nested := ctx.Locals(requestKey).(*request)
		// An enclosing timeout.New whose deadline fires first, or one that already answered,
		// leaves nothing to guard: a goroutine of our own would time the ctx out a second time.
		if nested && (req.answered.Load() || enclosingFiresFirst(parent, ctx, deadline)) {
			var snap *snapshot
			// Once answered, an abandoned handler may still write to ctx, and OnTimeout will not run.
			if cfg.OnTimeout != nil && !req.answered.Load() {
				snap = takeSnapshot(ctx.RequestCtx())
				defer snap.release()
			}
			err := runInline(h, ctx)
			if parent.Err() != nil || req.answered.Load() {
				// The enclosing timeout.New answers this request.
				return err
			}
			return handleResult(err, ctx, cfg, snap)
		}
		if !nested {
			req = new(request)
			_ = ctxlocal.Set(ctx, requestKey, req)
			_ = ctxlocal.Set(ctx, wiretarget.TimeoutAnswerKey, &req.answer)
		}
		outer, run := answer.RunOf(ctx.RequestCtx()), new(answer.Run)
		_ = ctxlocal.Set(ctx, answer.RunKey, run)
		// The deadline enclosingFiresFirst judged, not a later time.Now().
		tCtx, cancel := context.WithDeadline(parent, deadline)
		ctx.SetContext(tCtx)
		_ = ctxlocal.Set(ctx, timeoutContextKey, tCtx)
		var snap *snapshot
		if cfg.OnTimeout != nil {
			snap = takeSnapshot(ctx.RequestCtx())
		} else {
			snap = takeHeader(ctx.RequestCtx())
		}
		defer snap.release()

		// Taken before the handler runs, which may write the locals once it was given up on.
		watch := wiretarget.TimeoutWatchOf(ctx.RequestCtx())

		// Channel for handler result, fiber.ErrInternalServerError after a panic
		done := make(chan error, 1)
		// handlerDone is closed once the handler goroutine has fully exited
		// (covering both the normal and panic paths). It tells the timeout path
		// when the goroutine has stopped touching the context, which is what makes
		// reclaiming the abandoned context race-free.
		handlerDone := make(chan struct{})
		// Read before the handler can change the method. A HEAD response carries no body
		// (RFC 9110 §9.3.2), and fasthttp sends the timeout response from a fresh RequestCtx
		// that never saw the request, so it cannot tell a HEAD apart there.
		isHead := ctx.RequestCtx().IsHead()

		// Run handler in goroutine so we can race against the timeout
		go func() {
			defer close(handlerDone)
			defer func() {
				if p := recover(); p != nil {
					log.Errorw("panic recovered in timeout handler", "panic", p, "stack", string(debug.Stack()))
					select {
					case done <- fiber.ErrInternalServerError:
					default:
						// Middleware already returned, panic discarded
					}
				}
			}()
			err := h(ctx)
			select {
			case done <- err:
			default:
				// Middleware already returned, error discarded
			}
		}()

		// Wait for handler completion, panic, or timeout
		select {
		case err := <-done:
			// Handler finished or panicked - cleanup and return
			if outer.Inherit(run) || req.answered.Load() {
				// An inner timeout.New answered, or a fasthttp.TimeoutHandler. The handler it gave up on may still read
				// the context and the locals.
				cancel()
				return err
			}
			if ctx.Response().IsBodyStream() {
				// What it sends may be read with the context, which ends at its deadline at the latest.
				ends := cancelOnClose(cancel)
				if earlier, ok := ctx.Locals(endKey{}).(cancelOnClose); ok { // of a route that c.RestartRouting has left
					ends = func() { cancel(); earlier() }
				}
				_ = ctxlocal.Set(ctx, endKey{}, ends)
			} else {
				cancel()
			}
			_ = ctxlocal.Set(ctx, answer.RunKey, outer)
			ctx.SetContext(parent)
			return handleResult(err, ctx, cfg, snap)

		case <-tCtx.Done():
			// Timeout occurred - abandon context and return immediately.
			// Reclamation is scheduled so the abandoned fiber.Ctx is returned to
			// the pool once the handler goroutine finishes, instead of leaking.
			run.Leave()
			outer.GiveUp()
			err := handleTimeout(ctx, cancel, handlerDone, req, snap, cfg, isHead)
			fctx := ctx.RequestCtx()
			if req.answer.Foreign(fctx) {
				watch.Keep(fctx) // a handler called ctx.TimeoutError, so nothing tells when the request is over
			}
			watch.GiveUp(fctx.LastTimeoutErrorResponse().StatusCode())
			return err
		}
	}, &handlerinfo.Info{MediaType: fiber.MIMETextPlainCharsetUTF8}) // an error that OnTimeout returns is sent as text too
}

type endKey struct{}

// cancelOnClose is a local that cancels a context as fasthttp closes the request, once the response was sent.
type cancelOnClose context.CancelFunc

func (cancel cancelOnClose) Close() error {
	cancel()
	return nil
}

// CtxCopyOmits leaves it out of a copy of the request (see fiber.CopyCtx).
func (cancelOnClose) CtxCopyOmits() bool { return true }

// enclosingFiresFirst reports whether parent's deadline is that of an enclosing timeout.New
// and comes no later than deadline. A deadline set elsewhere does not count: nothing answers when it fires.
func enclosingFiresFirst(parent context.Context, ctx fiber.Ctx, deadline time.Time) bool {
	enclosing, ok := ctx.Locals(timeoutContextKey).(context.Context)
	if !ok {
		return false
	}
	parentDeadline, ok := parent.Deadline()
	if !ok || parentDeadline.After(deadline) {
		return false
	}
	enclosingDeadline, ok := enclosing.Deadline()
	return ok && enclosingDeadline.Equal(parentDeadline)
}

// runInline runs h on the calling goroutine with the panic handling of the goroutine path.
func runInline(h fiber.Handler, ctx fiber.Ctx) (err error) { //nolint:nonamedreturns // Uses recover() to overwrite the error
	defer func() {
		if p := recover(); p != nil {
			log.Errorw("panic recovered in timeout handler", "panic", p, "stack", string(debug.Stack()))
			err = fiber.ErrInternalServerError
		}
	}()
	return h(ctx)
}

// handleResult processes the handler's return value
func handleResult(err error, ctx fiber.Ctx, cfg Config, snap *snapshot) error {
	if err != nil && isTimeoutError(err, cfg.Errors) {
		return invokeOnTimeout(ctx, cfg, snap)
	}
	return err
}

// sendTimeoutResponse hands fasthttp the response it sends once the handler returns.
// TimeoutErrorWithResponse copies resp, so the active RequestCtx response is never
// read, and sends the copy from a fresh RequestCtx whose request is empty, so the
// body of a response to a HEAD request is skipped here rather than there.
// It leaves a timeout response a fasthttp route handler answered with in place, and returns it.
func sendTimeoutResponse(ctx fiber.Ctx, req *request, resp *fasthttp.Response, isHead bool) *fasthttp.Response {
	// Read right before the write: the handler may answer while OnTimeout runs.
	held := ctx.RequestCtx().LastTimeoutErrorResponse()
	if held == nil {
		// Or kept as OnTimeout set it: a response it meant to send without a body goes without one.
		resp.SkipBody = resp.SkipBody || isHead
		// The handler given up on keeps the connection and may still write to it (c.End, a hijack).
		resp.SetConnectionClose()
		// fasthttp sends the copy as it is, so a 205 is left without content here, as Fiber leaves one a
		// handler sends (RFC 9110 Section 15.3.6).
		if resp.StatusCode() == fiber.StatusResetContent {
			resp.ResetBody()
			resp.Header.Del(fiber.HeaderContentLength)
			resp.Header.Del(fiber.HeaderTransferEncoding)
		}
		req.answer.Set(ctx.RequestCtx(), resp)
	} else {
		held = wiretarget.CloseAfterTimeout(ctx.RequestCtx(), held)
	}
	// The copy carries no body stream, and nothing else closes one OnTimeout left on resp.
	_ = resp.CloseBodyStream() //nolint:errcheck // the stream is never sent, so its error has no reader
	return held
}

// handleTimeout handles the timeout case using the Abandon mechanism
func handleTimeout(
	ctx fiber.Ctx,
	cancel context.CancelFunc,
	handlerDone <-chan struct{},
	req *request,
	snap *snapshot,
	cfg Config,
	isHead bool,
) error {
	req.answer.Begin(ctx.RequestCtx())
	defer req.answer.Mu.Unlock()

	var timeoutErr error
	var held *fasthttp.Response
	ended := answer.Of(false, ctx.RequestCtx()).Ended()
	switch {
	case req.answered.Swap(true):
		// Another timeout.New of this request answered and fasthttp holds its response,
		// so only wait for our goroutine too.
		held, timeoutErr = req.held, fiber.ErrServiceUnavailable
	case ended != nil:
		// c.End has sent the response of the handler in time, and only the handler goes on.
		var resp fasthttp.Response
		ended.CopyTo(&resp)
		held = sendTimeoutResponse(ctx, req, &resp, isHead)
		timeoutErr = fiber.NewError(ended.StatusCode())
	default:
		var resp *fasthttp.Response
		if cfg.OnTimeout != nil {
			var fctx *fasthttp.RequestCtx
			fctx, timeoutErr = snap.runOnTimeout(ctx, cfg)
			resp = &fctx.Response
			defer closeLocals(fctx)
		} else {
			resp, timeoutErr = snap.unavailable()
		}

		// ResetBody closes a body stream rather than draining it, so a reader OnTimeout
		// never finishes writing cannot block this path. The fields that describe that
		// body go with it: the answer to HEAD would name a length or framing the GET does
		// not have (RFC 9110 Section 8.6), and the default body below is not encoded.
		unwritten := timeoutResponseUnwritten(resp)
		if unwritten {
			resp.ResetBody()
			resp.Header.Del(fiber.HeaderContentLength)
			resp.Header.Del(fiber.HeaderTransferEncoding)
			resp.Header.Del(fiber.HeaderContentEncoding)
		}

		// If the response is still the default 200/empty, ensure a sensible timeout
		// response is captured for fasthttp to send. The same goes for a 206, which
		// has to carry its range (RFC 9110 Section 15.3.7).
		if unwritten && (resp.StatusCode() == fiber.StatusOK || resp.StatusCode() == fiber.StatusPartialContent) {
			resp.Header.Del(fiber.HeaderContentRange)
			// An error OnTimeout returned is the response the client will see.
			status, message := fiber.StatusServiceUnavailable, fiber.ErrServiceUnavailable.Message
			var fiberErr *fiber.Error
			if errors.As(timeoutErr, &fiberErr) && fiberErr != nil {
				status, message = fiberErr.Code, fiberErr.Message
			}
			resp.SetStatusCode(status)
			resp.Header.SetContentType(fiber.MIMETextPlainCharsetUTF8)
			resp.SetBodyString(message)
		}

		// Tell fasthttp to not recycle the RequestCtx - it will acquire a new one
		// for the response and send the captured payload from OnTimeout. All ctx
		// mutations after this call are ignored by fasthttp.
		held = sendTimeoutResponse(ctx, req, resp, isHead)
		if timeoutErr == nil {
			// An error keeps the middleware before us off the response the handler still writes.
			timeoutErr = fiber.ErrServiceUnavailable
		}
	}
	if held != nil {
		// That handler still runs on the request, and those in front of it still run here.
		timeoutErr = fiber.NewError(held.StatusCode())
		if req.held == nil {
			req.held, req.adopted = held, req.answer.Adopt(ctx.RequestCtx(), held)
		}
		if !req.adopted {
			// Leave the context to the garbage collector, as abandonTimedOut does.
			ctx.Abandon()
			cancel()
			return timeoutErr
		}
	}

	// Schedule race-free reclamation of the abandoned context. The context is
	// returned to the pool only after BOTH the handler goroutine finishes AND
	// Fiber's requestHandler releases the context (after any ErrorHandler runs),
	// so we never race with goroutines still using it. This fixes the unbounded
	// fiber.Ctx leak that previously affected every timed-out request (#4359).
	ctx.ScheduleReclaim(handlerDone, cancel)
	return timeoutErr
}

// timeoutResponseUnwritten reports whether the response still carries nothing a
// client could use. A stream counts as unwritten, since Response.CopyTo does not
// carry one over, and is checked first because Body would drain it.
func timeoutResponseUnwritten(resp *fasthttp.Response) bool {
	return resp.IsBodyStream() || len(resp.Body()) == 0
}

// takeHeader takes what there is to know of ctx for the default answer: the header set in front.
func takeHeader(fctx *fasthttp.RequestCtx) *snapshot {
	snap, ok := snapshotPool.Get().(*snapshot)
	if !ok {
		snap = new(snapshot)
	}
	snap.layers = cookielayer.Of(fctx)
	fctx.Response.Header.CopyTo(&snap.resp)
	return snap
}

func takeSnapshot(fctx *fasthttp.RequestCtx) *snapshot {
	snap := takeHeader(fctx)
	snap.request = wiretarget.RequestOf(fctx)
	// The body is left out: copying it would cost every request, and aliasing it is unsafe.
	fctx.Request.URI().CopyTo(&snap.uri)
	fctx.Request.Header.CopyTo(&snap.req)
	fctx.VisitUserValuesAll(func(key, value any) {
		_, closes := value.(io.Closer)
		if _, clones := value.(ctxcopy.Cloner); closes && !clones && ctxcopy.Omits(value) {
			return // state of Fiber's for one goroutine, which the request returns to a pool
		}
		snap.locals = append(snap.locals, local{key: key, value: ctxcopy.Own(value)})
	})
	return snap
}

// runOnTimeout runs OnTimeout on a ctx of its own and returns that, with the response it wrote.
// A panic there answers 500, so handleTimeout still hands fasthttp a response and abandons ctx.
func (s *snapshot) runOnTimeout(ctx fiber.Ctx, cfg Config) (fctx *fasthttp.RequestCtx, err error) { //nolint:nonamedreturns // Uses recover() to overwrite the error
	orig := ctx.RequestCtx()
	fctx = new(fasthttp.RequestCtx)
	resp := &fctx.Response
	defer func() {
		if p := recover(); p != nil {
			answerPanic(resp, "OnTimeout", p)
			err = fiber.ErrInternalServerError
		}
		// The response goes out past the middleware in front, whose layers of encryption its cookies are to get (encryptcookie).
		if layerErr := encryptCookies(resp, func() error { return cookielayer.PutOn(fctx) }); layerErr != nil {
			err = errors.Join(err, layerErr)
		}
	}()
	// The real conn keeps IsTLS, LocalAddr and the TLS state; fctx is never served on it.
	fctx.Init2(orig.Conn(), nil, true)
	fctx.SetRemoteAddr(orig.RemoteAddr())
	wiretarget.StandFor(fctx, s.request)
	s.req.CopyTo(&fctx.Request.Header)
	s.uri.CopyTo(fctx.Request.URI())
	s.resp.CopyTo(&fctx.Response.Header)
	for _, l := range s.locals {
		requesthold.Lend(fctx, l.key, l.value)
	}

	app := ctx.App()
	c := app.AcquireCtx(fctx)
	defer func() {
		// Kept out of the pool: the error and the response may hold views of it, as c.Path returns one.
		c.Abandon()
		app.ReleaseCtx(c)
	}()
	return fctx, cfg.OnTimeout(c)
}

// closeLocals closes what OnTimeout has stored in the locals of fctx, as the server does after the response of any other request.
func closeLocals(fctx *fasthttp.RequestCtx) {
	// An app that OnTimeout called and that timed out may have left a handler which still uses them.
	if fctx.LastTimeoutErrorResponse() == nil {
		go httpbridge.LogPanic("the close of a local of OnTimeout", fctx.ResetUserValues) // a Close may take its time
	}
}

// unavailable returns the default answer, which the caller gives its status and body. It is no part of the response of ctx, which the
// handler can still be writing: that could disclose what it has buffered there.
func (s *snapshot) unavailable() (*fasthttp.Response, error) {
	resp := new(fasthttp.Response)
	s.resp.CopyTo(&resp.Header)
	resp.SetStatusCode(fiber.StatusOK) // whatever was set in front
	if err := encryptCookies(resp, func() error { return s.layers.Encrypt(&resp.Header) }); err != nil {
		return resp, errors.Join(fiber.ErrServiceUnavailable, err)
	}
	return resp, fiber.ErrServiceUnavailable
}

// restoreHeader gives resp the header the handler started with, after a handler that returned.
func (s *snapshot) restoreHeader(ctx fiber.Ctx, resp *fasthttp.Response) {
	// The close flag is about the connection, not the response the handler gave up on.
	closeConn := resp.ConnectionClose()
	var left fasthttp.ResponseHeader
	resp.Header.CopyTo(&left)
	s.resp.CopyTo(&resp.Header)
	// OnTimeout still has the locals of the handler, so its response can be as personal as the one of the handler was.
	freshness.Retain(&resp.Header, &left)
	personalheader.MarkResponse(ctx.RequestCtx())
	if closeConn {
		resp.SetConnectionClose()
	}
	// The middleware behind the snapshot are done with the header they saw, so have them encrypt the cookies of this one
	// (encryptcookie). Those in front of it still do on the way back.
	if err := encryptCookies(resp, func() error { return cookielayer.PutOnAgain(ctx.RequestCtx(), s.layers) }); err != nil {
		// The cookies that could not be encrypted are gone, so OnTimeout can still answer.
		log.Errorw("failed to encrypt cookies in timeout handler", "error", err)
	}
}

// encryptCookies has encrypt do so with the cookies of resp. A panic there answers 500 without them.
func encryptCookies(resp *fasthttp.Response, encrypt func() error) (err error) { //nolint:nonamedreturns // Uses recover() to overwrite the error
	defer func() {
		if p := recover(); p != nil {
			resp.Header.DelAllCookies()
			answerPanic(resp, "cookie encryption", p)
			err = fiber.ErrInternalServerError
		}
	}()
	return encrypt()
}

// answerPanic logs a panic recovered in what of the timeout response and makes resp the 500 response.
func answerPanic(resp *fasthttp.Response, what string, p any) {
	log.Errorw("panic recovered in timeout "+what, "panic", p, "stack", string(debug.Stack()))
	resp.ResetBody()
	resp.SetStatusCode(fiber.StatusInternalServerError)
	resp.SetBodyString(fiber.ErrInternalServerError.Message)
}

func (s *snapshot) release() {
	s.uri.Reset()
	s.req.Reset()
	s.resp.Reset()
	clear(s.locals)
	s.locals = s.locals[:0]
	s.layers = nil
	snapshotPool.Put(s)
}

// invokeOnTimeout calls the OnTimeout handler if configured.
// snap holds the response headers the handler started with.
func invokeOnTimeout(ctx fiber.Ctx, cfg Config, snap *snapshot) error {
	if cfg.OnTimeout != nil {
		// OnTimeout starts from an empty response, as after the deadline, so what the
		// handler wrote before it gave up is never sent as the timeout response.
		resp := ctx.Response()
		snap.restoreHeader(ctx, resp)
		resp.ResetBody()
		resp.SkipBody = false
		resp.ImmediateHeaderFlush = false
		resp.SetStatusCode(fiber.StatusOK)
		err := cfg.OnTimeout(ctx)
		// Left as it is, the response would go out as an empty 200. A stream is a
		// written response here: nothing copies the response on this path, so it is sent.
		// So is one marked to go without its body, as the file server marks the answer to HEAD.
		if err == nil && resp.StatusCode() == fiber.StatusOK && !resp.SkipBody && !resp.IsBodyStream() && len(resp.Body()) == 0 {
			return fiber.ErrServiceUnavailable
		}
		return err
	}
	return fiber.ErrServiceUnavailable
}

// isTimeoutError checks if err is a timeout-like error (context.DeadlineExceeded
// or any of the custom errors).
func isTimeoutError(err error, customErrors []error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if len(customErrors) > 0 {
		for _, e := range customErrors {
			if errors.Is(err, e) {
				return true
			}
		}
	}
	return false
}
