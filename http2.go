package fiber

import (
	"context"
	"crypto/tls"
	"errors"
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
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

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

// hasAmbiguousFields reports whether r has a Host or Content-Length that HTTP/1.1 refuses, and of which net/http takes
// the first or none at all.
func hasAmbiguousFields(r *http.Request) bool {
	hosts, lengths := r.Header[HeaderHost], r.Header[HeaderContentLength]
	if len(hosts) > 1 || len(lengths) > 1 {
		return true
	}
	if len(hosts) == 1 && !utils.EqualFold(hosts[0], r.Host) { // Host differs from :authority (RFC 9113 Section 8.3.1)
		return true
	}
	if len(lengths) == 1 {
		_, err := strconv.ParseUint(lengths[0], 10, 63)
		return err != nil
	}
	return false
}

// http2Server serves the HTTP/2 connections of a run of the app. fasthttp speaks HTTP/1.x only, so it hands over a
// connection that has negotiated HTTP/2 (see App.serveHTTP2). net/http's server, which takes the http2Server for its
// listener, reads the requests, and App.answerHTTP2 answers them.
type http2Server struct {
	server *http.Server
	conns  chan net.Conn
	closed chan struct{}
	left   sync.Map  // the net.Conn that server has, each with a channel that is closed once server is done with it
	once   sync.Once // closes closed
	stop   sync.Once
}

// http2ConnKey is the context key of the connection a request over HTTP/2 arrived on.
type http2ConnKey struct{}

// newHTTP2Server returns the server for a run that begins now, with the settings app.Server() has.
func (app *App) newHTTP2Server() *http2Server {
	s := &http2Server{conns: make(chan net.Conn), closed: make(chan struct{})}
	s.server = &http.Server{
		Handler:        http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.answerHTTP2(s, w, r) }),
		ReadTimeout:    app.server.ReadTimeout,
		IdleTimeout:    app.server.IdleTimeout,
		MaxHeaderBytes: 19 * app.server.ReadBufferSize, // never less than answerHTTP2 allows: 2 bytes there can be 38 here
		// The write timeout of net/http begins with the request. The one of fasthttp begins with the response, see
		// answerHTTP2. This one ends a connection that takes nothing at all.
		HTTP2:                        &http.HTTP2Config{WriteByteTimeout: app.server.WriteTimeout},
		Protocols:                    new(http.Protocols),
		DisableGeneralOptionsHandler: true,                          // "OPTIONS *" is for the app
		ErrorLog:                     stdlog.New(io.Discard, "", 0), // as fasthttp's: a client can fail as often as it likes
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			if wrapped, ok := conn.(wrappedConn); ok {
				conn = wrapped.Conn
			}
			return context.WithValue(ctx, http2ConnKey{}, conn)
		},
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				if done, ok := s.left.LoadAndDelete(conn); ok {
					close(done.(chan struct{})) //nolint:forcetypeassert,errcheck // serve stores nothing else
				}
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
type wrappedConn struct{ net.Conn }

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

// serve has the server serve conn, and returns once it is done with it. It reports false if the server has stopped.
func (s *http2Server) serve(conn net.Conn) bool {
	if _, ok := conn.(*tls.Conn); !ok {
		conn = wrappedConn{conn}
	}
	done := make(chan struct{})
	s.left.Store(conn, done)
	select {
	case s.conns <- conn:
		<-done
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
	app.mutex.Lock()
	var servers []*http2Server
	for run := range app.runs {
		if run.http2 != nil {
			servers = append(servers, run.http2)
		}
	}
	app.mutex.Unlock()

	// Any of them will do. There is none if the listener offers HTTP/2 without ListenConfig.HTTP2.
	for _, server := range servers {
		if server.serve(conn) {
			break
		}
	}
	return nil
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
	conn := r.Context().Value(http2ConnKey{}).(net.Conn) //nolint:forcetypeassert,errcheck // ConnContext has set it
	x, server := httpbridge.Acquire(), app.server
	defer x.Release()
	x.BeginStream(w, r, conn, server, s.closed)
	fctx := &x.Ctx

	length := min(r.ContentLength, math.MaxInt) // one that an int cannot hold is past every limit
	switch {
	case !x.SetHeader(r, r.RequestURI, length) || (server.ReadBufferSize > 0 && x.HeaderLen(r) > server.ReadBufferSize):
		app.refuse(fctx, fasthttp.ErrSmallReadBuffer)
	case r.Host == "" || !x.ParsesHost(r.Host) || hasAmbiguousFields(r): // a request has to name a host (RFC 9113 Section 8.3.1)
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
		if length != 0 {
			// As a stream, which readBody reads and limits unless Config.StreamRequestBody leaves it to the app. It is
			// no io.Closer, because it is net/http's to close.
			fctx.Request.SetBodyStream(&http2Body{r.Body}, int(length))
		}
		server.Handler(fctx)
	}
	x.Answer(w, r)
}

// http2Body is the body of a request over HTTP/2.
type http2Body struct{ io.Reader }

// Read fails as a read from a connection does once the read deadline has passed, for which the app answers with a 408.
func (b *http2Body) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = &net.OpError{Op: "read", Net: NetworkTCP, Err: os.ErrDeadlineExceeded}
	}
	return n, err
}
