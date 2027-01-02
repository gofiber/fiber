package proxy

import (
	"errors"
	"sync"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/requesthold"
)

// errUploadSent is what the body of a request fails with once it was streamed to an upstream.
var errUploadSent = errors.New("proxy: the request body was already streamed to an upstream")

// sentUpload is such a body.
type sentUpload struct{}

func (sentUpload) Read([]byte) (int, error) { return 0, errUploadSent }

// sendUpload runs an exchange that sends req. If it has read a body that the server streams (StreamRequestBody), only what
// the server had read ahead is left of it, at most 8 KiB. If that is the whole, req has it again, for another exchange and for
// later middleware. Otherwise the body then fails with errUploadSent, until a handler or a hook sets another one.
func sendUpload(req *fasthttp.Request, exchange func() error) error {
	if req.IsBodyStream() {
		declared, ahead := req.Header.ContentLength(), bodystream.ReadAhead(req)
		defer func() {
			putBack(req, ahead)
			if !req.IsBodyStream() && !holdsBody(req, declared) {
				req.SetBodyStream(sentUpload{}, declared)
			}
		}()
	}
	return exchange()
}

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
// is the one that stalls, and closes the upstream connection; the answer closes the client's, see end. Nothing is
// set before the bound has passed, so a ReadTimeout of the app, which may end the read sooner, stays as the server
// armed it.
type uploadBound struct {
	timer *time.Timer
	fctx  *fasthttp.RequestCtx
	mu    sync.Mutex
	over  bool // the exchange is over: expire must not touch fctx, which fasthttp may hand to another request
	fired bool // the deadline was set
}

// holdUpload holds the read of the body of fctx's request to bound, the time its exchange with the upstream has
// from now on, until release is called. It returns nil, which release takes, for a body that is not a stream, for
// an exchange without a bound and for a context that no server of the app serves.
func holdUpload(fctx *fasthttp.RequestCtx, bound time.Duration) *uploadBound {
	// What the connection of a request that a server of the app serves brings next is the body of that request. Of
	// any other context, as one built with Init or Init2, it is not known what its connection carries, and it need
	// not have one at all. Setting a deadline on the one Init leaves panics, and expire would do so on the timer's
	// goroutine, where it takes the process down.
	if bound <= 0 || !fctx.Request.IsBodyStream() || !requesthold.Served(fctx) {
		return nil
	}
	b := &uploadBound{fctx: fctx}
	b.timer = time.AfterFunc(bound, b.expire)
	return b
}

// expire runs when the bound has passed.
func (b *uploadBound) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.over {
		// fasthttp refuses the deadline once its own timeout has answered for the handler, and then closes the
		// connection itself.
		b.fired = b.fctx.SetReadDeadline(time.Now()) == nil
	}
}

// release ends the hold once the exchange is over, so that a bound passing later sets nothing.
func (b *uploadBound) release() {
	if b == nil {
		return
	}
	b.timer.Stop()
	b.mu.Lock()
	b.over = true
	b.mu.Unlock()
}

// end releases the hold and, when the bound has passed, has the answer close the connection: whatever is left of the
// body cannot be read past that deadline. It has to run before the handler returns, also when the exchange panicked,
// and after the response is adopted, which resets it on an error.
func (b *uploadBound) end() {
	if b == nil {
		return
	}
	b.release()
	if b.fired {
		// Bridge: fasthttp has no way to read back or restore the deadline its server armed, which would keep the
		// connection when the body was read whole. Once it has, set that one again here instead.
		b.fctx.SetConnectionClose()
	}
}
