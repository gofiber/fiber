package proxy

import (
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

// uploadBound ends the read of a request body the server streams (StreamRequestBody) when the exchange it is
// forwarded in has run out of time.
//
// fasthttp's client reads such a body from the client's connection while it writes the request to the upstream,
// and the deadline it holds that write to is on the upstream's connection. A client that stops sending keeps the
// write waiting on a read no deadline covers, unless the app has a ReadTimeout, and then until that one passes:
// the bound of the request goes by unnoticed, and the upstream connection stays out of its pool for as long as
// the client keeps its own open. As many idle clients as the pool has connections then stop the proxy from
// reaching that upstream.
//
// So once the bound has passed, the read deadline of the client's connection is set to that moment. The read
// that waits fails, fasthttp's client gives the request up with fasthttp.ErrTimeout, as it does when the upstream
// is the one that stalls, and closes the upstream connection; the server closes the client's after the answer,
// since the rest of the body is still to come on it. Nothing is set before the bound has passed, so a ReadTimeout
// of the app, which may end the read sooner, stays as the server armed it, and release hands the read back to it.
type uploadBound struct {
	timer       *time.Timer
	fctx        *fasthttp.RequestCtx // nil once the exchange is over
	readTimeout time.Duration        // the server's
	mu          sync.Mutex
	fired       bool // the deadline was set
}

// holdUpload holds the read of the body of c's request to bound, the time its exchange with the upstream has
// from now on, until release is called. It returns nil, which release takes, for a body that is not a stream, for
// an exchange without a bound and for a context fasthttp's server is not serving on a connection.
func holdUpload(c fiber.Ctx, bound time.Duration) *uploadBound {
	fctx := c.RequestCtx()
	// fasthttp's server numbers the requests of a connection from one, and what such a connection brings next is
	// the body of the request being served. A context it does not serve, as one built with Init or Init2, has no
	// number: what its connection carries is not known, and it need not have one at all. Setting a deadline on the
	// one Init leaves panics, and expire would do so on the timer's goroutine, where it takes the process down.
	if bound <= 0 || !fctx.Request.IsBodyStream() || fctx.ConnRequestNum() == 0 {
		return nil
	}
	b := &uploadBound{fctx: fctx, readTimeout: c.App().Server().ReadTimeout}
	b.timer = time.AfterFunc(bound, b.expire)
	return b
}

// expire runs when the bound has passed. The lock keeps it off a context whose handler has returned, which
// fasthttp hands to another request.
func (b *uploadBound) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fctx != nil {
		// fasthttp refuses the deadline once its own timeout has answered for the handler, and then closes the
		// connection itself.
		b.fired = b.fctx.SetReadDeadline(time.Now()) == nil
	}
}

// release ends the hold. It has to run before the handler returns, also when the exchange panicked: expire must
// not find the context of another request. A bound that passed gives way to the server's own deadline again, so the
// server reads what is left of the body as it would have, instead of failing on the bound after a keep-alive answer.
func (b *uploadBound) release() {
	if b == nil {
		return
	}
	b.timer.Stop()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fctx != nil && b.fired {
		var deadline time.Time // none, as without a ReadTimeout
		if b.readTimeout > 0 {
			// The server armed its own before it called the handler, so this one ends no sooner.
			deadline = b.fctx.Time().Add(b.readTimeout)
		}
		b.fctx.SetReadDeadline(deadline) //nolint:errcheck // a connection that is gone needs no deadline
	}
	b.fctx = nil
}
