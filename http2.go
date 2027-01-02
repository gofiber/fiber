package fiber

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	stdlog "log" //nolint:depguard // for http.Server.ErrorLog, which is one of its loggers
	"math"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/log"
)

// alpnHTTP2 is the ALPN protocol ID of HTTP/2 over TLS (RFC 9113 Section 3.2).
const alpnHTTP2 = "h2"

// offersHTTP2 reports whether a server with config offers HTTP/2.
func offersHTTP2(config *tls.Config) bool {
	return config != nil && slices.Contains(config.NextProtos, alpnHTTP2)
}

// offerHTTP2 has a server with config offer HTTP/2, and HTTP/1.1 to the clients that do not speak it.
func offerHTTP2(config *tls.Config) {
	if offersHTTP2(config) {
		return
	}
	protocols := []string{alpnHTTP2} // the server's order decides
	if !slices.Contains(config.NextProtos, alpnHTTP11) {
		protocols = append(protocols, alpnHTTP11)
	}
	config.NextProtos = append(protocols, config.NextProtos...)
}

// withdrawHTTP2 has a server with config no longer offer HTTP/2.
func withdrawHTTP2(config *tls.Config) {
	protocols := slices.Clone(config.NextProtos) // a clone of the config shares the slice
	config.NextProtos = slices.DeleteFunc(protocols, func(protocol string) bool { return protocol == alpnHTTP2 })
}

// hasHTTP2Cipher reports whether a client that negotiates HTTP/2 over TLS 1.2 finds a cipher suite that is allowed there
// (RFC 9113 Section 9.2.2). Without one it breaks off, and does not fall back to HTTP/1.1.
func hasHTTP2Cipher(config *tls.Config) bool {
	return config.CipherSuites == nil || config.MinVersion >= tls.VersionTLS13 ||
		slices.Contains(config.CipherSuites, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256) ||
		slices.Contains(config.CipherSuites, tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256)
}

// hasAmbiguousFields reports whether r has a Host, Content-Length or Content-Type that HTTP/1.1 refuses. net/http takes the
// first of them or none at all, and up to Go 1.26 a length without a body.
func hasAmbiguousFields(r *http.Request) bool {
	hosts, lengths := r.Header[HeaderHost], r.Header[HeaderContentLength]
	if len(hosts) > 1 || len(lengths) > 1 || httpbridge.HasTwoTypes(r) {
		return true
	}
	if len(hosts) == 1 && !utils.EqualFold(hosts[0], r.Host) { // Host differs from :authority (RFC 9113 Section 8.3.1)
		return true
	}
	if len(lengths) == 1 {
		length, err := strconv.ParseUint(lengths[0], 10, 63)
		return err != nil || int64(length) != r.ContentLength
	}
	return false
}

// hasValidTarget reports whether r asks for a path, with or without a query, or for what else :path can be (RFC 9113
// Section 8.3.1). net/http lets a space and a fragment through, and up to Go 1.26 a whole URI. An upstream would read a
// space as the end of the path.
func hasValidTarget(r *http.Request) bool {
	switch {
	case r.Method == MethodConnect: // which has no :path
		return true
	case r.RequestURI == "*":
		return r.Method == MethodOptions
	default:
		return strings.HasPrefix(r.RequestURI, "/") && !strings.ContainsAny(r.RequestURI, " #")
	}
}

// http2Server serves the HTTP/2 connections of a run of the app. fasthttp speaks HTTP/1.x only, so it hands over a
// connection that has negotiated HTTP/2 (see App.serveHTTP2). net/http's server, which takes the http2Server for its
// listener, reads the requests, and App.answerHTTP2 answers them.
type http2Server struct {
	server *http.Server
	addr   string // of the listener of the run
	conns  chan net.Conn
	closed chan struct{}
	left   sync.Map  // the net.Conn that server has, each with its *http2Conn
	once   sync.Once // closes closed
	stop   sync.Once
}

// http2Conn is a connection that the server has.
type http2Conn struct {
	net.Conn               // as fasthttp has handed it over
	done     chan struct{} // closed once nothing holds the connection any more
	holds    atomic.Int64  // net/http holds it until it has closed it, and each request until its handler has returned
	first    atomic.Int32  // what has come first, see closeSilent
}

// What can come first on an http2Conn: that its client says something, or that closeSilent closes it.
const (
	clientFirst int32 = iota + 1
	closeFirst
)

func newHTTP2Conn(conn net.Conn) *http2Conn {
	c := &http2Conn{Conn: conn, done: make(chan struct{})}
	c.holds.Store(1)
	return c
}

// hold has the server wait for a request that begins on c, until Release. net/http does not wait for one when the client
// has left, and begins it so late that nothing may hold c any more: hold reports false then, and if closeSilent has closed c.
func (c *http2Conn) hold() bool {
	for c.first.Load() != closeFirst {
		holds := c.holds.Load()
		if holds == 0 {
			return false
		}
		if c.holds.CompareAndSwap(holds, holds+1) {
			return true
		}
	}
	return false
}

// Release ends a hold.
func (c *http2Conn) Release() {
	if c.holds.Add(-1) == 0 {
		close(c.done)
	}
}

// closeSilent closes c if its client has not said anything yet. net/http waits ten seconds for that, whatever the timeouts
// are, and goes on waiting when it shuts down.
func (c *http2Conn) closeSilent() {
	if c.first.CompareAndSwap(0, closeFirst) {
		_ = c.Close() //nolint:errcheck // there is nobody to tell
	}
}

// http2ConnKey is the context key of the http2Conn a request over HTTP/2 arrived on.
type http2ConnKey struct{}

// newHTTP2Server returns the server for a run that begins now, with the settings app.Server() has. A client can have streams
// requests open at once on a connection.
func (app *App) newHTTP2Server(streams int) *http2Server {
	s := &http2Server{conns: make(chan net.Conn), closed: make(chan struct{})}
	s.server = &http.Server{
		Handler:        http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.answerHTTP2(s, w, r) }),
		ReadTimeout:    app.server.ReadTimeout,
		IdleTimeout:    app.server.IdleTimeout,
		MaxHeaderBytes: 19 * app.server.ReadBufferSize, // never less than answerHTTP2 allows: 2 bytes there can be 38 here
		// The write timeout of net/http begins with the request. The one of fasthttp begins with the response, see
		// answerHTTP2. This one ends a connection that takes nothing at all.
		//
		// The buffer of a connection is several of those of a request, so that an upload which the app does not read, or a
		// proxy in it cannot pass on, does not hold up the others. It is the largest that net/http documents as valid.
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams: streams, WriteByteTimeout: app.server.WriteTimeout, MaxReceiveBufferPerConnection: 4<<20 - 1,
		},
		Protocols:                    new(http.Protocols),
		DisableGeneralOptionsHandler: true,                          // "OPTIONS *" is for the app
		ErrorLog:                     stdlog.New(io.Discard, "", 0), // as fasthttp's: a client can fail as often as it likes
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			c, _ := s.left.Load(conn)
			return context.WithValue(ctx, http2ConnKey{}, c)
		},
		ConnState: func(conn net.Conn, state http.ConnState) {
			value, _ := s.left.Load(conn)
			c, ok := value.(*http2Conn)
			switch {
			case !ok || state == http.StateNew: // ok is false once the connection is closed
			case state == http.StateClosed:
				s.left.Delete(conn)
				c.Release()
			default:
				c.first.CompareAndSwap(0, clientFirst)
			}
		},
	}
	// Go 1.27 also limits the number of fields, to 500 by default. A header that fits into ReadBufferSize has fewer fields
	// than that has bytes, so this leaves the limit to answerHTTP2.
	if count := reflect.ValueOf(s.server).Elem().FieldByName("MaxHeaderValueCount"); count.IsValid() {
		count.SetInt(int64(app.server.ReadBufferSize))
	}
	s.server.SetKeepAlivesEnabled(!app.server.DisableKeepalive)
	s.server.Protocols.SetHTTP2(true)
	s.server.Protocols.SetUnencryptedHTTP2(true) // see wrappedConn
	return s
}

// wrappedConn is a TLS connection that is no *tls.Conn, as fasthttp wraps one for Server.MaxConnsPerIP. Up to Go 1.26,
// net/http does not serve HTTP/2 on it, so it is told nothing of the TLS, and serves unencrypted HTTP/2.
type wrappedConn struct {
	net.Conn
	mutex    sync.Mutex
	isClosed bool
}

// Close ends every read and write, and leaves it to fasthttp to close the connection, which does not count for
// Server.MaxConnsPerIP from then on: handlers may still run.
func (c *wrappedConn) Close() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.isClosed = true
	return c.Conn.SetDeadline(time.Unix(1, 0)) //nolint:wrapcheck // the connection's own error
}

// ifOpen calls set, which sets a deadline, unless c is closed.
func (c *wrappedConn) ifOpen(set func(time.Time) error, deadline time.Time) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.isClosed {
		return net.ErrClosed
	}
	return set(deadline)
}

// SetDeadline, SetReadDeadline and SetWriteDeadline fail once c is closed: a later one would undo what Close has set.
func (c *wrappedConn) SetDeadline(t time.Time) error {
	return c.ifOpen(c.Conn.SetDeadline, t)
}

func (c *wrappedConn) SetReadDeadline(t time.Time) error {
	return c.ifOpen(c.Conn.SetReadDeadline, t)
}

func (c *wrappedConn) SetWriteDeadline(t time.Time) error {
	return c.ifOpen(c.Conn.SetWriteDeadline, t)
}

// Accept, Close and Addr make s the listener of its server.
func (s *http2Server) Accept() (net.Conn, error) {
	select {
	case conn := <-s.conns:
		return conn, nil
	case <-s.closed:
		return nil, net.ErrClosed
	}
}

func (s *http2Server) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func (*http2Server) Addr() net.Addr { return &net.TCPAddr{} }

// serve has the server serve conn, and returns once it is done with it and every handler has returned. It reports false if
// the server has stopped.
func (s *http2Server) serve(conn net.Conn) bool {
	c := newHTTP2Conn(conn)
	if _, ok := conn.(*tls.Conn); !ok {
		conn = &wrappedConn{Conn: conn}
	}
	s.left.Store(conn, c)
	if s.server.ReadTimeout > 0 {
		defer time.AfterFunc(s.server.ReadTimeout, c.closeSilent).Stop()
	}
	select {
	case s.conns <- conn:
		<-c.done
		return true
	case <-s.closed:
		s.left.Delete(conn)
		return false
	}
}

// shutdown has each connection end once it has answered the requests it has, and tells its client to send no more (RFC
// 9113 Section 6.8). It does not wait for that: fasthttp's shutdown does, for every connection it has handed over.
func (s *http2Server) shutdown() {
	s.stop.Do(func() {
		_ = s.Close() //nolint:errcheck // it returns none
		s.left.Range(func(_, c any) bool {
			c.(*http2Conn).closeSilent() //nolint:forcetypeassert,errcheck // serve stores nothing else
			return true
		})
		go func() {
			// A connection that the server is about to serve does not hear of the shutdown, so it takes more than one.
			err := context.DeadlineExceeded
			for errors.Is(err, context.DeadlineExceeded) {
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				err = s.server.Shutdown(ctx)
				cancel()
			}
		}()
	})
}

// serveHTTP2 is what fasthttp hands a connection to that has negotiated HTTP/2. It returns once the connection is done,
// and fasthttp closes it then.
func (app *App) serveHTTP2(conn net.Conn) error {
	for _, server := range app.http2Servers(conn.LocalAddr()) {
		if server.serve(conn) {
			break
		}
	}
	return nil
}

// http2Servers returns the server of every run that has one, which none does whose listener offers HTTP/2 without
// ListenConfig.HTTP2. The first is that of the listener which has accepted a connection to addr, for its limit of streams.
// If the addresses do not tell, any of them will do.
func (app *App) http2Servers(addr net.Addr) []*http2Server {
	app.mutex.Lock()
	var servers []*http2Server
	for run := range app.runs {
		if run.http2 != nil {
			servers = append(servers, run.http2)
		}
	}
	app.mutex.Unlock()

	if len(servers) < 2 || addr == nil {
		return servers
	}

	// Where the listener can be, the most likely last. "[::]" includes IPv4, but not next to a listener that has it.
	var at []string
	if tcp, ok := addr.(*net.TCPAddr); ok {
		port := strconv.Itoa(tcp.Port)
		at = append(at, "[::]:"+port)
		if tcp.IP.To4() != nil {
			at = append(at, "0.0.0.0:"+port)
		}
	}
	at = append(at, addr.String())
	slices.SortFunc(servers, func(a, b *http2Server) int { return slices.Index(at, b.addr) - slices.Index(at, a.addr) })
	return servers
}

// answerHTTP2 answers a request that the server of s has read, as fasthttp's server does with one it reads itself:
// with the callbacks, the settings and the handler of app.Server(). Expect is left to net/http, which asks for the body
// once it is read.
func (app *App) answerHTTP2(s *http2Server, w http.ResponseWriter, r *http.Request) {
	defer func() {
		// net/http's server goes on after a panic, and resets the stream. It would log the panic to its own logger.
		if rec := recover(); rec != nil {
			if rec != http.ErrAbortHandler { //nolint:errorlint,err113 // the value net/http compares with
				log.Errorw("panic recovered in a request over HTTP/2", "panic", rec, "stack", string(debug.Stack()))
			}
			panic(http.ErrAbortHandler)
		}
	}()
	conn := r.Context().Value(http2ConnKey{}).(*http2Conn) //nolint:forcetypeassert,errcheck // ConnContext has set it
	if !conn.hold() {
		panic(http.ErrAbortHandler)
	}
	x, server := httpbridge.Acquire(), app.server
	defer x.Release(conn)
	x.BeginStream(w, r, conn.Conn, server, s.closed)
	fctx := &x.Ctx

	target, isValid := r.RequestURI, hasValidTarget(r) && fieldname.IsToken(utils.UnsafeBytes(r.Method))
	if !isValid {
		target = "/" // "GET /" is what the middleware sees of a request line that fasthttp cannot read
		fctx.Request.Header.SetMethod(MethodGet)
	}
	length := min(r.ContentLength, math.MaxInt) // one that an int cannot hold is past every limit
	switch {
	case !x.SetHeader(r, target, length) || (server.ReadBufferSize > 0 && x.HeaderLen(r) > server.ReadBufferSize):
		x.DropHeader(r, target, length)
		app.refuse(fctx, fasthttp.ErrSmallReadBuffer)
	case !isValid || r.Host == "" || !x.ParsesHost(r.Host) || hasAmbiguousFields(r): // a request has to name a host (RFC 9113 Section 8.3.1)
		app.refuse(fctx, ErrBadRequest)
	default:
		var config fasthttp.RequestConfig
		if server.HeaderReceived != nil {
			config = server.HeaderReceived(&fctx.Request.Header)
		}
		if config.WriteTimeout > 0 {
			x.LimitWrite(config.WriteTimeout)
		}
		if config.ReadTimeout > 0 {
			_ = fctx.SetReadDeadline(time.Now().Add(config.ReadTimeout)) //nolint:errcheck // net/http's stream takes one
		}
		if server.GetOnly && !fctx.IsGet() && !fctx.IsHead() {
			app.refuse(fctx, fasthttp.ErrGetOnly)
			break
		}
		if length != 0 && r.Method != MethodConnect { // for which it is the tunnel, which ends when the client leaves
			body := &http2Body{Reader: r.Body}
			defer body.isOver.Store(true) // after the answer: the handler may have left something behind that reads on
			if err := app.streamHTTP2(&fctx.Request, body, int(length)); err != nil {
				app.refuseBody(fctx, err)
				break
			}
		}
		server.Handler(fctx)
	}
	x.Answer()
}

// http2Body is the body of a request over HTTP/2.
type http2Body struct {
	io.Reader
	isOver atomic.Bool // the request is
	isRead bool        // to its end
}

// Read fails as one of a request over HTTP/1.1 does: once the read deadline has passed, for which the app answers with a 408, if the
// client breaks the upload off, and once the request is over.
func (b *http2Body) Read(p []byte) (int, error) {
	if b.isOver.Load() && !b.isRead {
		return 0, bodystream.ErrEnded
	}
	n, err := b.Reader.Read(p)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF):
		b.isRead = true
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = &net.OpError{Op: "read", Net: NetworkTCP, Err: os.ErrDeadlineExceeded}
	default:
		err = fmt.Errorf("%w: %w", io.ErrUnexpectedEOF, err)
	}
	return n, err
}

// streamHTTP2 gives req body as a stream, which readBody reads and limits unless Config.StreamRequestBody leaves it to
// the app. The stream is no io.Closer, because it is net/http's to close.
//
// Of one that is left to the app it reads the start, as fasthttp's server does. So the server, and not the app, answers for
// an upload of a few KB that breaks off, and req still holds one once the stream was read, for a proxy that sends it again.
func (app *App) streamHTTP2(req *fasthttp.Request, body *http2Body, length int) error {
	var head []byte
	if n := min(length, 8<<10); n > 0 && app.server.StreamRequestBody && !app.readsBody {
		head = make([]byte, n)
		if _, err := io.ReadFull(body, head); err != nil {
			return err //nolint:wrapcheck // refuseBody tells the errors of a connection apart
		}
		if n < length {
			body.Reader = io.MultiReader(bytes.NewReader(head), body.Reader)
		} else {
			body.Reader = bytes.NewReader(head)
		}
	}
	req.SetBodyStream(body, length)
	if len(head) != length {
		return nil
	}
	return req.ReadBody(bufio.NewReaderSize(bytes.NewReader(head), 0), length, 0) // never fails
}
