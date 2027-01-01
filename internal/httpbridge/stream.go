package httpbridge

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/textproto"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
)

// StreamConn is the connection handed to fasthttp's RequestCtx for a request over HTTP/2 that a server of the app itself
// has read. It stands for the stream of the request: it has the addresses and the TLS state of the connection, which the
// stream shares with others, and the deadlines of the stream alone. Reads and writes are those of a noopConn.
//
// Each request gets one of its own, and none is used again: a handler that timed out can still ask it, and the sse
// middleware closes it from another goroutine, which must not reach a later request.
type StreamConn struct {
	writeBy    time.Time // the write deadline
	conn       net.Conn
	writer     http.ResponseWriter // nil once the exchange is over, as net/http's must not be used then
	server     *fasthttp.Server
	serverDone <-chan struct{}
	request    *http.Request
	noopConn
	timeout    time.Duration // for writing the response, unless the handler has set a deadline
	sending    sync.Mutex    // held by what writes to the stream
	mutex      sync.Mutex    // guards writer, writeBy, hasWriteBy, isWriting and isAnswered
	hasWriteBy bool          // the handler has set one
	isWriting  bool
	isAnswered bool // the response was sent, or is being sent
	isAborted  bool // End could not send it whole. Guarded by sending
}

// ServerDone returns the channel that is closed when the server of the stream shuts down, see requesthold.ServerDone.
func (c *StreamConn) ServerDone() <-chan struct{} { return c.serverDone }

// NetConn returns the connection that crypto/tls runs on, as tls.Conn.NetConn does.
func (c *StreamConn) NetConn() net.Conn {
	if conn, ok := c.conn.(interface{ NetConn() net.Conn }); ok {
		return conn.NetConn()
	}
	return c.conn
}

// ConnectionState returns the TLS state of the connection. fasthttp tells TLS by this method.
func (c *StreamConn) ConnectionState() tls.ConnectionState {
	if conn, ok := c.conn.(interface{ ConnectionState() tls.ConnectionState }); ok {
		return conn.ConnectionState()
	}
	return tls.ConnectionState{HandshakeComplete: true} // it has negotiated HTTP/2
}

// Handshake does nothing: the connection has negotiated HTTP/2 in it.
func (*StreamConn) Handshake() error { return nil }

// Close drops the request, as closing the connection does over HTTP/1.1: the client gets no response, or no more of the
// one that is being sent.
func (c *StreamConn) Close() error {
	c.closed.Store(true)
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer != nil && c.isWriting {
		// net/http then resets the stream, which frees a write that waits for the client.
		_ = http.NewResponseController(c.writer).SetWriteDeadline(time.Unix(1, 0)) //nolint:errcheck // its stream takes one
	}
	return nil
}

// SetDeadline sets both deadlines of the stream.
func (c *StreamConn) SetDeadline(deadline time.Time) error {
	if err := c.SetReadDeadline(deadline); err != nil {
		return err
	}
	return c.SetWriteDeadline(deadline)
}

// SetReadDeadline sets the deadline for reading the request body.
func (c *StreamConn) SetReadDeadline(deadline time.Time) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil {
		return net.ErrClosed
	}
	return http.NewResponseController(c.writer).SetReadDeadline(deadline) //nolint:wrapcheck // as a connection's
}

// SetWriteDeadline sets the deadline for writing the response. As on a connection, it bounds the writes and not the time
// between them, in which net/http would end the stream (see writes).
func (c *StreamConn) SetWriteDeadline(deadline time.Time) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil {
		return net.ErrClosed
	}
	c.writeBy, c.hasWriteBy = deadline, true
	if c.isWriting {
		return http.NewResponseController(c.writer).SetWriteDeadline(deadline) //nolint:wrapcheck // as a connection's
	}
	return nil
}

// writes tells that something is written to the stream from now on, or not any more, and sets or lifts net/http's
// deadline for it. A nil StreamConn has none.
func (c *StreamConn) writes(isWriting bool) { //nolint:revive // flag-parameter: the state
	if c == nil {
		return
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.isWriting == isWriting {
		return
	}
	c.isWriting = isWriting
	if c.writeBy.IsZero() {
		return
	}
	var deadline time.Time
	if isWriting {
		deadline = c.writeBy
	}
	_ = http.NewResponseController(c.writer).SetWriteDeadline(deadline) //nolint:errcheck // net/http's stream takes one
}

// EarlyHints sends links in a 103 response (RFC 8297), as fasthttp.RequestCtx.EarlyHints does on HTTP/1.1.
func (c *StreamConn) EarlyHints(links [][]byte) error {
	var hints []string
	for _, link := range links {
		if link = textproto.TrimBytes(link); len(link) > 0 {
			hints = append(hints, string(link))
		}
	}
	if len(hints) == 0 {
		return nil
	}
	if !c.sending.TryLock() {
		return fasthttp.ErrTimeout
	}
	defer c.sending.Unlock()
	if !c.begin(false) {
		return fasthttp.ErrTimeout
	}
	defer c.writes(false)
	header := c.writer.Header()
	header[fasthttp.HeaderLink] = hints
	c.writer.WriteHeader(http.StatusEarlyHints)
	delete(header, fasthttp.HeaderLink) // the response has the links again
	return nil
}

// End sends resp at once, so that nothing changes it any more, as fiber.Ctx.End does. The stream ends when the handlers
// return: net/http has no other way. isSent tells whether any of resp may have gone out.
func (c *StreamConn) End(resp *fasthttp.Response) (isSent bool, err error) { //nolint:nonamedreturns // the deferred function sets err
	// What sends already can be the stream that the response is read from, which then ends itself.
	if !c.sending.TryLock() {
		return false, net.ErrClosed
	}
	defer c.sending.Unlock()
	if c.dropped() || !c.begin(true) {
		return false, net.ErrClosed
	}
	isSent = true
	defer c.writes(false) // the handler may go on for longer than the deadline
	c.isAborted = true
	defer func() {
		rec := recover()
		if rec == http.ErrAbortHandler { //nolint:errorlint,err113 // the value net/http compares with
			err = net.ErrClosed // Answer panics with it, where net/http waits for that
		} else if rec != nil {
			panic(rec)
		}
	}()
	send(c.writer, c.request, resp, c)
	c.isAborted = false
	return isSent, flush(c.writer)
}

// begin begins to write to the stream, the response or what goes ahead of it. It reports false once the response was
// sent. The caller holds sending.
func (c *StreamConn) begin(isAnswer bool) bool { //nolint:revive // flag-parameter: what is written
	c.mutex.Lock()
	if c.writer == nil || c.isAnswered {
		c.mutex.Unlock()
		return false
	}
	c.isAnswered = isAnswer
	if !c.hasWriteBy && c.timeout > 0 {
		c.writeBy = time.Now().Add(c.timeout)
	}
	c.mutex.Unlock()
	c.writes(true)
	return true
}

// detach ends the use of the ResponseWriter.
func (c *StreamConn) detach() {
	c.sending.Lock()
	defer c.sending.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.writer = nil
}

// BeginStream is Begin for a request over HTTP/2 that was read from conn for server, whose settings hold for it.
// serverDone is closed when that shuts down.
func (x *Exchange) BeginStream(
	w http.ResponseWriter, r *http.Request, conn net.Conn, server *fasthttp.Server, serverDone <-chan struct{},
) {
	x.stream = &StreamConn{
		conn: conn, server: server, serverDone: serverDone, request: r, writer: w, timeout: server.WriteTimeout,
	}
	x.stream.reset(conn.RemoteAddr(), conn.LocalAddr())
	x.used = &x.stream.noopConn
	x.Ctx.Init2(x.stream, server.Logger, true)
	x.Ctx.Request.Header.SetMethod(r.Method)
	x.Ctx.Response.Header.SetNoDefaultContentType(server.NoDefaultContentType)
}

// LimitWrite has the response take no longer than timeout to be written, in place of the WriteTimeout of the server. Call
// it before the handler runs.
func (x *Exchange) LimitWrite(timeout time.Duration) { x.stream.timeout = timeout }

// HeaderLen returns the length the header of r has on HTTP/1.1, once SetHeader has read it. HTTP/2 counts 32 bytes more
// for each field (RFC 9113 Section 6.5.2).
func (x *Exchange) HeaderLen(r *http.Request) int {
	return len(r.Method) + len(r.RequestURI) + len(r.Host) + len(x.received) + len("  HTTP/1.1\r\nHost: \r\n\r\n")
}
