package fiber

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// toFiberHandler converts a supported handler type to a Fiber handler.
func toFiberHandler(handler any) (Handler, bool) {
	if handler == nil {
		return nil, false
	}

	switch handler.(type) {
	case Handler, func(Ctx): // (1)-(2) Fiber handlers
		return adaptFiberHandler(handler)
	case func(Req, Res) error, func(Req, Res), func(Req, Res, func() error) error, func(Req, Res, func() error), func(Req, Res, func()) error, func(Req, Res, func()), func(Req, Res, func(error)), func(Req, Res, func(error)) error, func(Req, Res, func(error) error), func(Req, Res, func(error) error) error: // (3)-(12) Express-style request handlers
		return adaptExpressHandler(handler)
	case http.HandlerFunc, http.Handler, func(http.ResponseWriter, *http.Request): // (13)-(15) net/http handlers
		return adaptHTTPHandler(handler)
	case fasthttp.RequestHandler, func(*fasthttp.RequestCtx) error: // (16)-(17) fasthttp handlers
		return adaptFastHTTPHandler(handler)
	default: // (18) unsupported handler type
		return nil, false
	}
}

func adaptFiberHandler(handler any) (Handler, bool) {
	switch h := handler.(type) {
	case Handler: // (1) direct Fiber handler
		if h == nil {
			return nil, false
		}
		return h, true
	case func(Ctx): // (2) Fiber handler without error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			h(c)
			return nil
		}, true
	default:
		return nil, false
	}
}

func adaptExpressHandler(handler any) (Handler, bool) {
	switch h := handler.(type) {
	case func(Req, Res) error: // (3) Express-style handler with error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			return h(c.Req(), c.Res())
		}, true
	case func(Req, Res): // (4) Express-style handler without error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			h(c.Req(), c.Res())
			return nil
		}, true
	case func(Req, Res, func() error) error: // (5) Express-style handler with error-returning next callback and error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			err := h(c.Req(), c.Res(), func() error {
				nextErr = c.Next()
				return nextErr
			})
			if err != nil {
				return err
			}
			return nextErr
		}, true
	case func(Req, Res, func() error): // (6) Express-style handler with error-returning next callback
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			h(c.Req(), c.Res(), func() error {
				nextErr = c.Next()
				return nextErr
			})
			return nextErr
		}, true
	case func(Req, Res, func()) error: // (7) Express-style handler with no-arg next callback and error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			err := h(c.Req(), c.Res(), func() {
				nextErr = c.Next()
			})
			if err != nil {
				return err
			}
			return nextErr
		}, true
	case func(Req, Res, func()): // (8) Express-style handler with no-arg next callback
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			h(c.Req(), c.Res(), func() {
				nextErr = c.Next()
			})
			return nextErr
		}, true
	case func(Req, Res, func(error)): // (9) Express-style handler with error-accepting next callback
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			h(c.Req(), c.Res(), func(err error) {
				if err != nil {
					nextErr = err
					return
				}
				nextErr = c.Next()
			})
			return nextErr
		}, true
	case func(Req, Res, func(error)) error: // (10) Express-style handler with error-accepting next callback and error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			err := h(c.Req(), c.Res(), func(nextErrArg error) {
				if nextErrArg != nil {
					nextErr = nextErrArg
					return
				}
				nextErr = c.Next()
			})
			if err != nil {
				return err
			}
			return nextErr
		}, true
	case func(Req, Res, func(error) error): // (11) Express-style handler with error-accepting next callback that returns an error
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			h(c.Req(), c.Res(), func(nextErrArg error) error {
				if nextErrArg != nil {
					nextErr = nextErrArg
					return nextErrArg
				}
				nextErr = c.Next()
				return nextErr
			})
			return nextErr
		}, true
	case func(Req, Res, func(error) error) error: // (12) Express-style handler with error-accepting next callback that returns an error and error return
		if h == nil {
			return nil, false
		}
		return func(c Ctx) error {
			var nextErr error
			err := h(c.Req(), c.Res(), func(nextErrArg error) error {
				if nextErrArg != nil {
					nextErr = nextErrArg
					return nextErrArg
				}
				nextErr = c.Next()
				return nextErr
			})
			if err != nil {
				return err
			}
			return nextErr
		}, true
	default:
		return nil, false
	}
}

func adaptHTTPHandler(handler any) (Handler, bool) {
	switch h := handler.(type) {
	case http.HandlerFunc: // (13) net/http HandlerFunc
		if h == nil {
			return nil, false
		}
		return wrapHTTPHandler(h), true
	case http.Handler: // (14) net/http Handler implementation
		if h == nil {
			return nil, false
		}
		hv := reflect.ValueOf(h)
		if isNilableKind(hv.Kind()) && hv.IsNil() {
			return nil, false
		}
		return wrapHTTPHandler(h), true
	case func(http.ResponseWriter, *http.Request): // (15) net/http function handler
		if h == nil {
			return nil, false
		}
		return wrapHTTPHandler(http.HandlerFunc(h)), true
	default:
		return nil, false
	}
}

func isNilableKind(kind reflect.Kind) bool {
	switch kind {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Interface, reflect.Slice, reflect.UnsafePointer:
		return true
	default:
		return false
	}
}

func adaptFastHTTPHandler(handler any) (Handler, bool) {
	switch h := handler.(type) {
	case fasthttp.RequestHandler: // (16) fasthttp handler
		if h == nil {
			return nil, false
		}
		wiretarget.UseTimeouts() // h may be a fasthttp.TimeoutHandler
		return func(c Ctx) error {
			front := wiretarget.TimeoutInFrontOf(c.RequestCtx())
			// Like a net/http handler, it reads the path the router matched, not the request line as it arrived.
			if !serveNative(c, h, front) {
				return ErrNotFound
			}
			holdForStream(c.RequestCtx())
			return abandonTimedOut(c, front)
		}, true
	case func(*fasthttp.RequestCtx) error: // (17) fasthttp handler with error return
		if h == nil {
			return nil, false
		}
		wiretarget.UseTimeouts()
		return func(c Ctx) error {
			var err error
			front := wiretarget.TimeoutInFrontOf(c.RequestCtx())
			if !serveNative(c, func(ctx *fasthttp.RequestCtx) { err = h(ctx) }, front) {
				return ErrNotFound
			}
			holdForStream(c.RequestCtx())
			if timeoutErr := abandonTimedOut(c, front); timeoutErr != nil {
				return timeoutErr
			}
			return err
		}, true
	default:
		return nil, false
	}
}

// holdForStream records that the fasthttp handler may go on: one of fasthttpadaptor that flushed or hijacked does, and uses what the
// handlers in front left in the Locals, such as a path that c.Params returned.
func holdForStream(fctx *fasthttp.RequestCtx) {
	// A handler that timed out may still write the response.
	if fctx.LastTimeoutErrorResponse() == nil && (fctx.Response.IsBodyStream() || fctx.Hijacked()) {
		requesthold.RunsOn(fctx)
	}
}

// abandonTimedOut abandons c when the fasthttp handler answered with a timeout response of its own
// (fasthttp.TimeoutHandler) and so still runs on the request, as timeout.New does, and returns its status.
func abandonTimedOut(c Ctx, front wiretarget.TimeoutInFront) error {
	// In this order, as in wiretarget.restoreNative: a timeout.New in front answers for the request itself.
	fctx, abandoned, inFront := c.RequestCtx(), c.IsAbandoned(), front.Answer
	switch {
	case inFront != nil && !abandoned && inFront.Mu.TryLock():
		defer inFront.Mu.Unlock()
	case inFront != nil && (abandoned || front.Run.Left()):
		if inFront.Foreign(fctx) {
			front.Run.GiveUp()
		} else if inFront.Sent() {
			front.Run.GiveUpIf(func() bool { return wiretarget.TimeoutHandlerRuns(fctx, front.Run.Left()) })
		}
		return nil
	case abandoned:
		return nil
	default: // no timeout.New, or one behind answers, which the fasthttp.TimeoutHandler gave up on: c does not know yet
	}
	resp := fctx.LastTimeoutErrorResponse()
	if resp == nil {
		return nil
	}
	resp = wiretarget.CloseAfterTimeout(fctx, resp)
	// Nothing tells when the handler is done, so c is left to the garbage collector, as fasthttp leaves the RequestCtx.
	c.Abandon()
	front.Run.GiveUp()
	c.timeoutWatch().GiveUp(resp.StatusCode())
	return NewError(resp.StatusCode())
}

// serveNative runs a fasthttp route handler on the routed path, but leaves a request target that is not a path alone:
// the asterisk form of OPTIONS and the authority form of CONNECT. fasthttp and the router read the same path for
// them, so there is nothing to guard, and the handler needs the target as sent ("*", "example.com:443").
func serveNative(c Ctx, h fasthttp.RequestHandler, front wiretarget.TimeoutInFront) bool {
	// A view of the line, as c.OriginalURL() copies it under Immutable and it is only read here.
	req := c.Request()
	if wiretarget.NoPath(utils.UnsafeString(req.Header.RequestURI()), req.Header.IsConnect()) {
		h(c.RequestCtx())
		return true
	}
	return wiretarget.ServeNative(c, h, front)
}

// wrapHTTPHandler adapts a net/http handler to a Fiber handler.
func wrapHTTPHandler(handler http.Handler) Handler {
	if handler == nil {
		return nil
	}

	adapted := requesthold.NewEndpointHandler(handler)

	// Same routed-path handling as adaptor.HTTPHandler: net/http decodes and cleans the raw line its own way.
	return func(c Ctx) error {
		// fasthttpadaptor reads a streamed body whatever its size.
		if err := bodystream.Buffer(c.Request(), c.App().config.BodyLimit); err != nil {
			var fe *Error
			switch {
			case errors.Is(err, fasthttp.ErrBodyTooLarge):
				return ErrRequestEntityTooLarge
			case errors.Is(err, os.ErrDeadlineExceeded): // the upload has stalled
				return ErrRequestTimeout
			case errors.As(err, &fe): // a stream that fails with a status keeps it
				return fe
			}
			return ErrBadRequest
		}
		offer := offerRoute(c)
		outcome := wiretarget.Serve(c, adapted)
		requesthold.Withdraw(c.RequestCtx())
		if err := offer.Failure(); err != nil { // the handler panicked
			return err
		}
		switch outcome {
		case wiretarget.BadRequest: // as net/http's server answers a "%" that begins no escape
			return ErrBadRequest
		case wiretarget.NotFound:
			return ErrNotFound
		default:
			return nil
		}
	}
}

// offerRoute leaves c.Context() and the route c runs, its path as the pattern and its params as the path values, for
// the net/http handler about to run on the request (see requesthold.Offer), and returns the offer. A context that runs
// no route is offered none: Route would build one out of the request path.
func offerRoute(c Ctx) *requesthold.Context {
	var (
		pattern string
		names   []string
	)
	if c.Matched() || c.IsMiddleware() {
		route := c.Route()
		pattern, names = route.Path, route.Params
	}
	return requesthold.Offer(c, c.App(), pattern, names, c.App().config.UnescapePath)
}

// collectHandlers converts a slice of handler arguments to Fiber handlers.
// The context string is used to provide informative panic messages when an
// unsupported handler type is encountered.
func collectHandlers(context string, args ...any) []Handler {
	handlers := make([]Handler, 0, len(args))

	for i, arg := range args {
		handler, ok := toFiberHandler(arg)

		if !ok {
			panic(fmt.Sprintf("%s: invalid handler #%d (%T)\n", context, i, arg))
		}
		handlers = append(handlers, handler)
	}

	return handlers
}
