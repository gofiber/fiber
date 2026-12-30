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
// stream shares with others, and the deadlines of the stream alone. Reads, writes and Close are those of a noopConn.
//
// Each request gets one of its own, and none is used again: a handler that timed out can still ask it, and the sse
// middleware closes it from another goroutine, which must not reach a later request.
type StreamConn struct {
	conn   net.Conn
	writer http.ResponseWriter // nil once the exchange is over, as net/http's must not be used then
	noopConn
	mutex         sync.Mutex
	writeDeadline bool // the handler has set one
	isAnswered    bool // the response is being written, which a handler that timed out can outlive
}

// OwnServer tells requesthold.Served that a server of the app serves the request.
func (*StreamConn) OwnServer() {}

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
	return tls.ConnectionState{}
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
	return c.control(func(stream *http.ResponseController) error { return stream.SetReadDeadline(deadline) })
}

// SetWriteDeadline sets the deadline for writing the response.
func (c *StreamConn) SetWriteDeadline(deadline time.Time) error {
	return c.control(func(stream *http.ResponseController) error {
		c.writeDeadline = true
		return stream.SetWriteDeadline(deadline)
	})
}

func (c *StreamConn) control(set func(stream *http.ResponseController) error) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil {
		return net.ErrClosed
	}
	return set(http.NewResponseController(c.writer))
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

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil || c.isAnswered {
		return fasthttp.ErrTimeout
	}
	header := c.writer.Header()
	header[fasthttp.HeaderLink] = hints
	c.writer.WriteHeader(http.StatusEarlyHints)
	delete(header, fasthttp.HeaderLink) // the response has the links again
	return nil
}

// answer ends what the handler may still write by itself.
func (c *StreamConn) answer() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.isAnswered = true
}

// end ends the use of the ResponseWriter.
func (c *StreamConn) end() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.writer = nil
}

// BeginStream is Begin for a request over HTTP/2 that the server of the app has read from conn.
func (x *Exchange) BeginStream(w http.ResponseWriter, r *http.Request, conn net.Conn, logger fasthttp.Logger) {
	x.stream = &StreamConn{conn: conn, writer: w}
	x.stream.reset(conn.RemoteAddr(), conn.LocalAddr())
	x.used = &x.stream.noopConn
	x.Ctx.Init2(x.stream, logger, true)
	x.Ctx.Request.Header.SetMethod(r.Method)
}

// HeaderLen returns the length the header of r has on HTTP/1.1, once SetHeader has read it. HTTP/2 counts 32 bytes more
// for each field (RFC 9113 Section 6.5.2).
func (x *Exchange) HeaderLen(r *http.Request) int {
	return len(r.Method) + len(r.RequestURI) + len(r.Host) + len(x.received) + len("  HTTP/1.1\r\nHost: \r\n\r\n")
}

// LimitWrite gives the response timeout to be written, unless the handler has set a deadline for that.
func (x *Exchange) LimitWrite(timeout time.Duration) {
	x.stream.mutex.Lock()
	hasDeadline := x.stream.writeDeadline
	x.stream.mutex.Unlock()
	if !hasDeadline {
		_ = x.stream.SetWriteDeadline(time.Now().Add(timeout)) //nolint:errcheck // net/http's stream takes one
	}
}
