package httpbridge

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/textproto"
	"time"

	"github.com/valyala/fasthttp"
)

// StreamConn is the connection handed to fasthttp's RequestCtx for a request over HTTP/2 that a server of the app itself
// has read. It stands for the stream of the request: it has the addresses and the TLS state of the connection, which the
// stream shares with others, and the deadlines of the stream alone.
//
// Each request gets one of its own, and none is used again: a handler that timed out can still ask it, and the sse
// middleware closes it from another goroutine, which must not reach a later request.
type StreamConn struct {
	cutAt      time.Time   // when cut looks next, zero while it is not to
	stall      *time.Timer // see cutLater
	conn       net.Conn
	serverDone <-chan struct{}
	answerConn
	timeout time.Duration // for writing the response, unless the handler has set a deadline
	unsent  int           // of conn, as cut looked last
	looks   int           // how often cut has looked since the deadline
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

// endUpload has each read of the request body fail from now on, as after the connection was closed on HTTP/1.1. The caller holds
// mutex. A nil StreamConn has no such body: it was read before the handlers ran.
func (c *StreamConn) endUpload() {
	if c != nil && c.writer != nil {
		_ = http.NewResponseController(c.writer).SetReadDeadline(time.Unix(1, 0)) //nolint:errcheck // net/http's stream takes one
	}
}

// hasOwnDeadline reports whether the write deadline is one of the stream alone, and not the WriteTimeout of the server, for
// which net/http closes a connection that takes nothing by itself.
func (c *StreamConn) hasOwnDeadline() bool {
	return c.hasWriteBy || c.timeout != c.server.WriteTimeout
}

const (
	// stallTime is how long a client can take nothing off its connection after the write deadline of a stream.
	stallTime = time.Second
	// maxLooks is how many times stallTime the stream can take to end while the client does take something.
	maxLooks = 60
)

// cutLater has cut called at deadline, or now if that has passed. net/http resets the stream then, but it cannot send the
// reset, and frees no write, while the client takes nothing off the connection. The server closes the connection once its
// handlers have returned, and until then it counts for the limits. A deadline that is zero does away with an earlier one.
// The caller holds mutex. A nil StreamConn has no connection to close.
func (c *StreamConn) cutLater(deadline time.Time) {
	if c == nil {
		return
	}
	if deadline.IsZero() {
		c.cutAt = time.Time{}
		if c.stall != nil {
			c.stall.Stop()
		}
		return
	}
	wait := max(time.Until(deadline), 0)
	c.cutAt, c.unsent, c.looks = time.Now().Add(wait), -1, 0
	if c.stall == nil {
		c.stall = time.AfterFunc(wait, c.cut)
	} else {
		c.stall.Reset(wait)
	}
}

// cut ends every read and write on the connection, unless net/http could end the stream: then the client takes what is
// sent, and only the handler goes on. A slow client can take what it is sent, too, and still leave a write waiting for long:
// the kernel lets one go on only once a third of its buffer, which can be megabytes, is free. So cut looks every stallTime
// whether the client has taken anything, since its other requests end with the connection.
//
// It closes the connection below TLS: a tls.Conn tells the client first, and waits up to five seconds for one that takes
// nothing, before net/http frees the handler. fasthttp counts the connection for Server.MaxConnsPerIP until it closes its own.
func (c *StreamConn) cut() {
	c.mutex.Lock()
	defer c.mutex.Unlock() // so that the write does not end meanwhile
	if c.cutAt.IsZero() || time.Now().Before(c.cutAt) {
		return // it has ended as the timer fired, or another one has begun
	}
	if c.writer != nil && c.request.Context().Err() != nil {
		return
	}
	if left := unsent(c.NetConn()); left != c.unsent && c.looks < maxLooks {
		c.unsent, c.looks, c.cutAt = left, c.looks+1, time.Now().Add(stallTime)
		c.stall.Reset(stallTime)
		return
	}
	if conn, ok := c.conn.(interface{ NetConn() net.Conn }); ok {
		_ = conn.NetConn().Close() //nolint:errcheck // there is nobody to tell
		return
	}
	_ = c.conn.SetDeadline(time.Unix(1, 0)) //nolint:errcheck // there is nobody to tell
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
	if !c.begin(false) {
		return fasthttp.ErrTimeout
	}
	defer c.pause()
	header := c.writer.Header()
	header[fasthttp.HeaderLink] = hints
	// For this field, which a 103 cannot have, net/http sends a copy. Of the header itself it can still read once it has
	// returned, if the client has reset the request, and a map that is written then ends the process.
	header[fasthttp.HeaderContentLength] = nil
	c.writer.WriteHeader(http.StatusEarlyHints)
	delete(header, fasthttp.HeaderContentLength)
	delete(header, fasthttp.HeaderLink) // the response has the links again
	return nil
}

// limitEnd has the write deadline hold for the end of the response, too, which net/http sends once the handler of w has
// returned: the last 4 KB, or all of a shorter one. Call it as that returns.
func (c *StreamConn) limitEnd(w http.ResponseWriter) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if !c.hasOwnDeadline() || c.writeBy.IsZero() {
		return
	}
	notifier, ok := w.(http.CloseNotifier) //nolint:staticcheck // the context of the request ends with the handler, before that
	if !ok {
		return
	}
	c.cutLater(c.writeBy)
	ended := notifier.CloseNotify()
	go func() {
		<-ended // or cut off
		// Only then does net/http send the last of the response, which this waits for once that has begun. It writes nothing.
		time.Sleep(stallTime / 10)
		_, _ = c.conn.Write(nil) //nolint:errcheck // the connection is over then
		c.mutex.Lock()
		defer c.mutex.Unlock()
		c.cutLater(time.Time{})
	}()
}

// BeginStream is Begin for a request over HTTP/2 that was read from conn for server, whose settings hold for it.
// serverDone is closed when that shuts down.
func (x *Exchange) BeginStream(
	w http.ResponseWriter, r *http.Request, conn net.Conn, server *fasthttp.Server, serverDone <-chan struct{},
) {
	x.stream = &StreamConn{conn: conn, serverDone: serverDone, timeout: server.WriteTimeout}
	x.stream.stream = x.stream
	x.conn = &x.stream.answerConn
	x.conn.open(w, r, server, conn.RemoteAddr(), conn.LocalAddr())
	x.Ctx.Init2(x.stream, server.Logger, true)
	if server.DisableHeaderNamesNormalizing {
		x.Ctx.Request.Header.DisableNormalizing()
		x.Ctx.Response.Header.DisableNormalizing()
	}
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
