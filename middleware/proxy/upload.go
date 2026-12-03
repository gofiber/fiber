package proxy

import (
	"io"
	"sync"
	"time"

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
// of the app, which may end the read sooner, stays as the server armed it.
type uploadBound struct {
	timer *time.Timer
	fctx  *fasthttp.RequestCtx // nil once the exchange is over
	body  io.Reader            // kept, since fasthttp's client takes the stream off the request once it wrote it
	mu    sync.Mutex
	fired bool // the deadline was set
}

// holdUpload holds the read of the body of fctx's request to bound, the time its exchange with the upstream has
// from now on, until release is called. It returns nil, which release takes, for a body that is not read from
// the connection and for an exchange without a bound.
func holdUpload(fctx *fasthttp.RequestCtx, bound time.Duration) *uploadBound {
	if bound <= 0 || !fctx.Request.IsBodyStream() {
		return nil
	}
	b := &uploadBound{fctx: fctx, body: fctx.RequestBodyStream()}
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
		// connection itself. It lifts a deadline set here once the answer is out.
		b.fired = b.fctx.SetReadDeadline(time.Now()) == nil
	}
}

// release ends the hold. It has to run before the handler returns, also when the exchange panicked: expire must
// not find the context of another request.
func (b *uploadBound) release() {
	if b == nil {
		return
	}
	b.timer.Stop()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fctx != nil && b.fired {
		// Past the deadline only buffered bytes still read: the copy ends the body or fails the stream, and a failed
		// stream makes the server answer with Connection: close instead of dropping the connection after the answer.
		io.Copy(io.Discard, b.body) //nolint:errcheck // the stream keeps the error for the server
	}
	b.fctx = nil
}
