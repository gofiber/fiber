package bodystream

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/requesthold"
)

// ErrEnded is what a read gets once the request is over.
var ErrEnded = fmt.Errorf("bodystream: request body read after the request ended: %w", io.ErrUnexpectedEOF)

// Guard stands in for the body stream of fasthttp's server on a request. The server takes its stream back when it is
// done with the request, and no read may reach it from then on. The callback of SendStreamWriter, or a goroutine that a
// handler has left behind, can still read at that time: Guard then answers with an error.
//
// The server takes the stream back before it closes the user values if the connection stays open, and after it
// otherwise. So Leave and the stream of Until end the reads in the first case, and closer does in the second.
//
// It is no io.Closer: fasthttp closes one as soon as a handler replaces the body, and the handler may read on.
type Guard struct {
	stream io.Reader
	fctx   *fasthttp.RequestCtx
	ahead  []byte      // all of the body, if the server has read it before the handlers run
	mu     sync.Mutex  // held during a read
	ended  atomic.Bool // set before end waits for mu, so that no other read gets ahead of it
	left   atomic.Bool // the handlers have returned
	eof    bool        // stream is read to its end, and not asked again
}

type guardKey struct{}

// Protect puts a Guard in place of the body stream on ctx and returns it, or nil if there is nothing to guard: only
// fasthttp's server takes a stream back, which is no io.Closer, and a handler of another app may be called on a request
// that has a Guard already.
func Protect(ctx *fasthttp.RequestCtx) *Guard {
	stream := ctx.Request.BodyStream()
	if _, closes := stream.(io.Closer); closes || stream == nil || ctx.ConnRequestNum() == 0 || guardOf(ctx) != nil {
		return nil
	}
	g, size := &Guard{stream: stream, fctx: ctx}, ctx.Request.Header.ContentLength()
	ctx.Request.CloseBodyStream() //nolint:errcheck // no io.Closer: the stream stays the server's
	if ahead := ctx.Request.Body(); len(ahead) == size {
		g.ahead = ahead
	}
	ctx.Request.SetBodyStream(g, size)
	ctx.Request.KeepBodyBuffer = true // the stream may still read from the buffer, so nothing else gets it
	ctx.SetUserValue(guardKey{}, closer{g})
	return g
}

func guardOf(ctx *fasthttp.RequestCtx) *Guard {
	c, ok := ctx.UserValue(guardKey{}).(closer)
	if !ok {
		return nil
	}
	return c.guard
}

// Read reads from the stream while the request lasts.
func (g *Guard) Read(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.eof {
		return 0, io.EOF
	}
	if g.ended.Load() {
		return 0, ErrEnded
	}
	n, err := g.stream.Read(p)
	g.eof = errors.Is(err, io.EOF)
	return n, err //nolint:wrapcheck // io.Reader passes io.EOF through as is
}

// ReadAhead returns the body of req if it is a stream that the server has read all of before the handlers ran, or nil.
// The client that sends such a request takes the stream off, and SetBodyRaw can put the body back.
func ReadAhead(req *fasthttp.Request) []byte {
	if g, ok := req.BodyStream().(*Guard); ok {
		return g.ahead
	}
	return nil
}

// Unwrap returns the stream that g guards.
func (g *Guard) Unwrap() io.Reader { return g.stream }

// Leave is called when the handlers have returned. It ends the reads unless the response is still to be streamed, which
// may take the upload, or the server does not take the stream back: after a hijack, and after a timeout, whose handler
// may still write the response.
func (g *Guard) Leave() {
	if g.fctx.LastTimeoutErrorResponse() != nil || g.fctx.Hijacked() {
		return
	}
	g.left.Store(true)
	if limited, ok := Sent(g.fctx.Response.BodyStream()).(*io.LimitedReader); ok && g.fctx.Response.Header.ContentLength() < 0 &&
		limited.N >= 0 && limited.N <= math.MaxInt {
		g.fctx.Response.Header.SetContentLength(int(limited.N)) // fasthttp only finds it on a stream of this very type
	}
	stream := g.fctx.Response.BodyStream()
	if (stream == nil || isRegularFile(stream) || requesthold.SendsNoBody(g.fctx)) && g.end() {
		g.fctx.SetConnectionClose()
	}
}

// isRegularFile reports whether stream is a file that needs nothing of the upload. A pipe is an *os.File too, and a
// goroutine may copy the upload into it.
func isRegularFile(stream io.Reader) bool {
	file, ok := stream.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode().IsRegular()
}

// end has every read from now on fail, and interrupts one that is under way, which may be waiting for the client. It
// reports whether that one was cut off before the end of the body: the connection then has to close.
func (g *Guard) end() bool {
	g.ended.Store(true)
	if g.mu.TryLock() {
		g.mu.Unlock()
		return false
	}
	if g.fctx.LastTimeoutErrorResponse() != nil {
		return false // the server keeps neither the stream nor the connection, and refuses the deadline
	}
	if g.fctx.SetReadDeadline(time.Unix(1, 0)) != nil {
		_ = g.fctx.Conn().Close() //nolint:errcheck // closed already, or of no use without deadlines
	}
	g.mu.Lock() // once the read is done
	unread := !g.eof
	g.mu.Unlock()
	return unread
}

// closer ends the reads of guard as a user value of the request, which fasthttp closes when it resets the request.
type closer struct{ guard *Guard }

func (c closer) Close() error {
	c.guard.end()
	return nil
}

// CtxCopyOmits leaves the guard out of a copy of the request (see fiber.CopyCtx), which has no body.
func (closer) CtxCopyOmits() bool { return true }

// Until returns the body stream to set on the response to ctx, with size, for stream: its Close also ends the reads of
// the upload once the handlers have returned. Without a Guard on ctx that is stream itself, as it is for the Guard, which
// is read as the response, and for a regular file, which fasthttp treats by its type.
func Until(ctx *fasthttp.RequestCtx, stream io.Reader, size int) io.Reader {
	g := guardOf(ctx)
	if g == nil || stream == nil || stream == io.Reader(g) {
		return stream
	}
	if isRegularFile(stream) {
		return stream // Leave ends the reads
	}
	if file, ok := stream.(*os.File); ok && size >= 0 {
		// Of a file that is longer, fasthttp sends size bytes. It refuses any other stream that is.
		stream = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(file, int64(size)), file}
	}
	return &response{Reader: stream, guard: g}
}

// Sent returns the stream that a handler has sent, given the body stream of the response.
func Sent(stream io.Reader) io.Reader {
	if r, ok := stream.(*response); ok {
		return r.Reader
	}
	return stream
}

type response struct {
	io.Reader
	guard *Guard
}

func (r *response) Close() error {
	var err error
	if stream, ok := r.Reader.(io.Closer); ok {
		err = stream.Close()
	}
	if r.guard.left.Load() { // else a handler has replaced the response, and the next one may read the upload
		r.guard.end()
	}
	return err //nolint:wrapcheck // the stream's own
}

// CloseWithError hands the error that stopped the response on to a stream that takes it, which fasthttp asks for.
func (r *response) CloseWithError(err error) error {
	if stream, ok := r.Reader.(fasthttp.ReadCloserWithError); ok {
		return stream.CloseWithError(err)
	}
	return nil
}
