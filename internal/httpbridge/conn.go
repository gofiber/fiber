package httpbridge

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// answerConn is the net.Conn handed to fasthttp's RequestCtx for a request that a net/http server has read. That server alone
// has the connection to the client: what is written to this one is discarded, such as the 103 of c.SendEarlyHints behind
// FiberApp, where the fakeAddrer that RequestCtx.Init installs panics. The response goes to the http.ResponseWriter of the
// request, once the handlers have returned (see Exchange.Answer) or before that, if c.End asks for it. The write deadline is
// that of the response, and Close drops the request.
type answerConn struct {
	writeBy    time.Time // the write deadline
	remoteAddr net.Addr
	localAddr  net.Addr            // the address net/http's server took the connection on, nil when it names none
	writer     http.ResponseWriter // nil once the exchange is over, as net/http's must not be used then
	request    *http.Request
	server     *fasthttp.Server // whose settings hold for the response
	stream     *StreamConn      // that this is part of, nil unless server has read the request itself
	ending     chan struct{}    // closed as End returns, nil unless it was called
	writing    sync.Mutex       // held by what writes to writer
	mutex      sync.Mutex       // guards writeBy and the flags, writer together with writing, and what cutLater keeps in stream
	hasWriteBy bool             // the handler has set one
	isClosed   bool             // see Close
	isWriting  bool
	isAnswered bool // the response was sent, or is being sent
	endsStream bool // End sends a body stream
	isEnded    bool // End has sent the response
	drained    bool // the response was sent, and its body stream read to the end
}

// open has c answer r with w, as server would.
func (c *answerConn) open(w http.ResponseWriter, r *http.Request, server *fasthttp.Server, remoteAddr, localAddr net.Addr) {
	c.writer, c.request, c.server, c.remoteAddr, c.localAddr = w, r, server, remoteAddr, localAddr
}

// reset lets go of the request, but not of the addresses, which a handler can still ask for.
func (c *answerConn) reset() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.writeBy, c.request, c.server = time.Time{}, nil, nil
	c.hasWriteBy, c.isClosed, c.isWriting, c.isAnswered, c.isEnded, c.drained = false, false, false, false, false, false
	c.ending = nil
}

// ClientLeft returns the channel that is closed when the client gives up the request or leaves, see requesthold.ClientLeft.
func (c *answerConn) ClientLeft() <-chan struct{} { return c.request.Context().Done() }

// IsShared reports whether the client can run other requests on its connection at the same time, see requesthold.IsShared.
func (c *answerConn) IsShared() bool { return c.request.ProtoMajor >= 2 }

func (*answerConn) Read([]byte) (int, error) { return 0, io.EOF }

// Write discards p. It fails once the exchange is over, which ends a handler that hijacked the connection and writes until
// a write fails.
func (c *answerConn) Write(p []byte) (int, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil {
		return 0, net.ErrClosed
	}
	return len(p), nil
}

// Close drops the request, as closing the connection does over HTTP/1.1: the client gets no response, or no more of the
// one that is being sent. Once the exchange is over it does nothing.
func (c *answerConn) Close() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil {
		return nil
	}
	c.isClosed = true
	c.stream.endUpload()
	if c.isWriting {
		// This frees a write that waits for the client. Over HTTP/2, net/http resets the stream.
		_ = http.NewResponseController(c.writer).SetWriteDeadline(time.Unix(1, 0)) //nolint:errcheck // one that takes none is not freed
		c.stream.cutLater(time.Now())
	}
	return nil
}

func (c *answerConn) LocalAddr() net.Addr {
	if c.localAddr == nil {
		return &net.TCPAddr{}
	}
	return c.localAddr
}

func (c *answerConn) RemoteAddr() net.Addr {
	if c.remoteAddr == nil {
		return &net.TCPAddr{}
	}
	return c.remoteAddr
}

// SetDeadline sets the write deadline: behind FiberApp the body was read before the handlers run.
func (c *answerConn) SetDeadline(deadline time.Time) error { return c.SetWriteDeadline(deadline) }

// SetReadDeadline does nothing, see SetDeadline.
func (*answerConn) SetReadDeadline(time.Time) error { return nil }

// SetWriteDeadline sets the deadline for writing the response. As on a connection, it bounds the writes and not the time
// between them, in which net/http would end the exchange (see pause).
func (c *answerConn) SetWriteDeadline(deadline time.Time) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil {
		return net.ErrClosed
	}
	if holds := c.isWriting; holds || (c.stream == nil && !c.hasWriteBy) {
		until := deadline
		if !holds {
			until = time.Time{} // it takes the place of the net/http server's WriteTimeout, which runs since the request came
		}
		if err := http.NewResponseController(c.writer).SetWriteDeadline(until); err != nil {
			return err //nolint:wrapcheck // as a connection's
		}
		if holds {
			c.stream.cutLater(deadline)
		}
	}
	c.writeBy, c.hasWriteBy = deadline, true
	return nil
}

// begin has the caller write the response, or what goes ahead of it, until it pauses. It reports false once a response was
// begun, or if the request was dropped or is over: then nothing can be written.
func (c *answerConn) begin(isAnswer bool) bool { //nolint:revive // flag-parameter: what is written
	c.mutex.Lock()
	if c.isAnswered {
		c.mutex.Unlock()
		return false
	}
	c.isAnswered = isAnswer
	if c.stream != nil && !c.hasWriteBy && c.stream.timeout > 0 {
		c.writeBy = time.Now().Add(c.stream.timeout)
	}
	c.mutex.Unlock()
	c.resume()
	if !c.isWriting {
		c.writing.Unlock()
		return false
	}
	return true
}

// pause lets go of writer, and lifts net/http's deadline.
func (c *answerConn) pause() {
	c.mutex.Lock()
	if c.isWriting {
		c.isWriting = false
		c.stream.cutLater(time.Time{})
		if !c.writeBy.IsZero() {
			_ = http.NewResponseController(c.writer).SetWriteDeadline(time.Time{}) //nolint:errcheck // it took the deadline
		}
	}
	c.mutex.Unlock()
	c.writing.Unlock()
}

// resume takes writer again, and has the deadline hold for what is written now. isWriting stays false if the request was
// dropped or is over meanwhile: then nothing can be written.
func (c *answerConn) resume() {
	c.writing.Lock()
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil || c.isClosed {
		return
	}
	c.isWriting = true
	if c.stream != nil && c.stream.hasOwnDeadline() {
		c.stream.cutLater(c.writeBy)
	}
	if !c.writeBy.IsZero() {
		_ = http.NewResponseController(c.writer).SetWriteDeadline(c.writeBy) //nolint:errcheck // net/http's stream takes one
	}
}

// readPart reads the next part of a body stream, which can wait for long, and lets go of writer meanwhile.
func (c *answerConn) readPart(p *streamPart) {
	func() {
		c.pause()
		defer c.resume()
		p.read()
	}()
	if !c.isWriting {
		panic(http.ErrAbortHandler) // c.Drop closed the connection, to which fasthttp's server could write no more
	}
}

// End sends resp at once, so that nothing changes it any more, as fiber.Ctx.End does. The exchange ends when the handlers
// return: net/http has no other way. isInTime is asked right before anything is sent, and reports whether no timeout has answered. End
// reports whether any of resp may have gone out: if not, another response can.
func (c *answerConn) End(resp *fasthttp.Response, isInTime func() bool) (isSent bool, err error) { //nolint:nonamedreturns // the deferred function sets err
	isStream := resp.IsBodyStream()
	ending := c.beginEnd(isStream)
	if ending == nil {
		return false, net.ErrClosed
	}
	defer close(ending)
	defer func() { _ = resp.CloseBodyStream() }() //nolint:errcheck // not needed. It can wait for the handler, so it comes last
	var first *streamPart
	if isStream && !resp.ImmediateHeaderFlush && c.request.Method != http.MethodHead && !hasNoBody(resp.StatusCode()) {
		// Until the stream has something to send, the client can still get another response: that of a timeout, or of the error handler
		// if the stream fails.
		first = new(streamPart)
		first.open(resp)
		defer first.release()
		first.read()
		if first.hasFailed() {
			return false, first.err
		}
	}
	if !isInTime() || !c.begin(true) {
		return false, net.ErrClosed
	}
	isSent = true
	defer c.pause() // the handler may go on for longer than the deadline
	defer func() {
		rec := recover()
		if rec == http.ErrAbortHandler { //nolint:errorlint,err113 // the value net/http compares with
			err = net.ErrClosed // Answer panics with it, where net/http waits for that
		} else if rec != nil {
			panic(rec)
		}
	}()
	if !isStream && (len(resp.Body()) > 0 || c.request.Method != http.MethodHead) {
		resp.Header.SetContentLength(len(resp.Body())) // which net/http finds out only for a response that ends with the handler
	}
	if c.stream == nil {
		resp.SetConnectionClose()
	}
	drained, err := c.send(resp, first)
	if err != nil {
		return isSent, err
	}
	if err = flush(c.writer); c.request.Method == http.MethodHead || errors.Is(err, http.ErrNotSupported) {
		err = nil // the header has ended the exchange of a HEAD request, which net/http takes for a failure
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.isClosed { // while a client took nothing, as by Answer for a timeout
		return isSent, net.ErrClosed
	}
	c.isEnded, c.drained = true, drained
	c.stream.endUpload()
	return isSent, err
}

// beginEnd returns the channel that End closes as it returns, or nil if it can send no response.
func (c *answerConn) beginEnd(isStream bool) chan struct{} { //nolint:revive // flag-parameter: what the response has
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.writer == nil || c.isClosed || c.isAnswered {
		return nil
	}
	c.ending, c.endsStream = make(chan struct{}), isStream
	return c.ending
}

// endGrace is how long a body stream that End is sending has left to end once a timeout has answered.
const endGrace = 50 * time.Millisecond

// hasEnded reports whether End has sent the response, as far as the client took it. It waits for End, but for a body stream, which may
// not end, no longer than endGrace.
func (c *answerConn) hasEnded() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if ending := c.ending; ending != nil {
		var limit <-chan time.Time
		if c.endsStream {
			limit = time.After(endGrace)
		}
		c.mutex.Unlock()
		select {
		case <-ending:
		case <-limit:
		}
		c.mutex.Lock()
	}
	return c.isEnded
}

// detach ends the use of the ResponseWriter, and returns it. It reports whether another request can use the ctx, see drained.
func (c *answerConn) detach() (http.ResponseWriter, bool) {
	c.writing.Lock()
	defer c.writing.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()
	w := c.writer
	c.writer, c.isWriting = nil, false
	c.stream.cutLater(time.Time{})
	return w, c.drained
}

// tlsAnswerConn is the answerConn of a request that came over TLS, which fasthttp tells by the ConnectionState method, for a
// net/http server that the app is mounted into.
type tlsAnswerConn struct {
	state *tls.ConnectionState
	answerConn
}

func (c *tlsAnswerConn) ConnectionState() tls.ConnectionState {
	return *c.state
}

// IsEarly reports whether the request came before the handshake was complete, see requesthold.IsEarly. The state of an earlier
// version is one that code in front has made up, to say that the client uses TLS.
func (c *tlsAnswerConn) IsEarly() bool {
	return c.request.ProtoMajor >= 3 && !c.state.HandshakeComplete
}

// Handshake is a no-op; net/http already performed the real one.
func (*tlsAnswerConn) Handshake() error {
	return nil
}

// requestConn is the connection of one request for a net/http server that the app is mounted into, together with the
// address of its client, so that the two cost one allocation.
//
// It is deliberately not pooled: c.RequestCtx().Conn() and RemoteAddr() hand both to user code, which may legitimately
// keep them past the handler — an async access log, a connection registry, a timer that closes the connection — and must
// not reach the request of another client then. So every request gets its own.
type requestConn struct {
	tlsAnswerConn
	addr tcpAddrBuf
}

// tcpAddrBuf co-locates a net.TCPAddr with the storage for its IP.
type tcpAddrBuf struct {
	addr net.TCPAddr
	ip   [16]byte
}

// set returns the TCPAddr of buf, backed by inline IP storage. The IP slice is
// capped at its length so appending to it allocates instead of writing into
// the rest of the buffer.
func (buf *tcpAddrBuf) set(ip []byte, port int, zone string) *net.TCPAddr {
	n := copy(buf.ip[:], ip)
	buf.addr.IP = buf.ip[:n:n]
	buf.addr.Port = port
	buf.addr.Zone = zone
	return &buf.addr
}

var (
	ErrRemoteAddrEmpty   = errors.New("remote address cannot be empty")
	ErrRemoteAddrTooLong = errors.New("remote address too long")
)

func isUnixNetwork(network string) bool {
	return network == "unix" || network == "unixgram" || network == "unixpacket"
}

// parseDecimalPort parses a purely numeric port string. Anything else —
// signs, service names like "http", overflow — reports ok=false.
func parseDecimalPort(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	port := 0
	for i := 0; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return 0, false
		}
		port = port*10 + int(d)
	}
	return port, port <= 65535
}

// resolveRemoteAddr returns the address of the client, which buf holds if it is an IP address. A Unix socket has none but its
// own. net/http names an IP address and a port, which code in front that goes by a header of a proxy may leave out. A name is not
// looked up: the request would wait for the answer, which is not the client's address.
func resolveRemoteAddr(remoteAddr string, localAddr any, buf *tcpAddrBuf) (net.Addr, error) {
	if addr, ok := localAddr.(net.Addr); ok && isUnixNetwork(addr.Network()) {
		return addr, nil
	}
	if remoteAddr == "" {
		return nil, ErrRemoteAddrEmpty
	}
	if len(remoteAddr) > 253 { // the longest name of a host
		return nil, ErrRemoteAddrTooLong
	}
	port, isPort := 80, true
	host, number, hasPort := utils.SplitHostPort(remoteAddr)
	if !hasPort {
		host = strings.TrimSuffix(strings.TrimPrefix(remoteAddr, "["), "]")
	} else if number != "" {
		port, isPort = parseDecimalPort(number)
	}
	if isPort {
		if ip, ok := utils.ParseIPv4(host); ok {
			a := ip.As4()
			return buf.set(a[:], port, ""), nil
		}
		if ip, ok := utils.ParseIPv6(host); ok {
			a := ip.As16()
			return buf.set(a[:], port, ip.Zone()), nil
		}
	}
	return nil, fmt.Errorf("remote address %q is no IP address", remoteAddr)
}
