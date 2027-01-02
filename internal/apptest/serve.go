package apptest

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"
)

// Server is the part of an app that serves a listener and shuts down, as *fiber.App does.
type Server[C any] interface {
	Listener(ln net.Listener, config ...C) error
	Shutdown() error
}

// servedListener tells when it was closed, as the shutdown of the app it serves does.
type servedListener struct {
	net.Listener
	config *tls.Config
	closed chan struct{}
	once   sync.Once
}

func (ln *servedListener) Close() error {
	ln.once.Do(func() { close(ln.closed) })
	return ln.Listener.Close() //nolint:wrapcheck // the listener's own
}

// TLSConfig is where an app looks for what the listener offers.
func (ln *servedListener) TLSConfig() *tls.Config { return ln.config }

// serving is an app that serves a listener.
type serving struct {
	err     error         // what Listener returned, once stopped is closed
	stopped chan struct{} // closed when it has
}

// start serves app on listener, whose TLS config is config, until tb ends (see Serve).
func start[C any](tb testing.TB, app Server[C], listener net.Listener, config *tls.Config, configs []C) *serving {
	tb.Helper()

	ln := &servedListener{Listener: listener, config: config, closed: make(chan struct{})}
	s := &serving{stopped: make(chan struct{})}
	go func() {
		defer close(s.stopped)
		s.err = app.Listener(ln, configs...)
		// A dial the server will never accept fails at once; a server that served closed ln already.
		_ = ln.Close() //nolint:errcheck // closed already when the server served
	}()
	tb.Cleanup(func() {
		select {
		case <-ln.closed: // shut down already: another shutdown would run the app's hooks once more
		default:
			require.NoError(tb, app.Shutdown())
		}
		<-s.stopped
		if s.err != nil && !errors.Is(s.err, net.ErrClosed) {
			require.NoError(tb, s.err)
		}
	})
	return s
}

// Serve serves app on an in-memory listener until tb ends, when the app is shut down, unless the
// test did so itself, and the error Listener returned is checked. It returns the listener, ready
// to dial: a server that stops before it serves, as one whose BeforeServeFunc fails does, fails the
// test with its error instead of leaving a dial waiting for an accept that never comes.
func Serve[C any](tb testing.TB, app Server[C], config ...C) *fasthttputil.InmemoryListener {
	tb.Helper()

	ln := fasthttputil.NewInmemoryListener()
	s := start(tb, app, ln, nil, config)
	require.Eventually(tb, func() bool {
		select {
		case <-s.stopped:
			return true // reported below
		default:
			conn, err := ln.Dial()
			return err == nil && conn.Close() == nil
		}
	}, time.Second, 5*time.Millisecond, "the server did not start serving")
	select {
	case <-s.stopped:
		require.NoError(tb, s.err, "the server stopped before it served")
		require.FailNow(tb, "the server stopped before it served")
	default:
	}
	return ln
}

// ServeHTTP2 is Serve over TCP and TLS, where the listener offers HTTP/2 only. config has to turn it on in the app. It
// returns the URL of app, and a client that speaks HTTP/2 to it.
func ServeHTTP2[C any](tb testing.TB, app Server[C], config C) (string, *http.Client) {
	tb.Helper()

	// A server for its certificate, and a client that trusts that: tlstest makes new keys, which takes a second.
	certified := httptest.NewUnstartedServer(nil)
	certified.EnableHTTP2 = true
	certified.StartTLS()
	client := certified.Client()
	client.Timeout = 10 * time.Second
	certified.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // it opens at once
	require.NoError(tb, err)
	tlsConfig := &tls.Config{Certificates: certified.TLS.Certificates, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12}
	start(tb, app, tls.NewListener(ln, tlsConfig), tlsConfig, []C{config})
	tb.Cleanup(client.CloseIdleConnections) // before the shutdown, which would wait for them
	return "https://" + ln.Addr().String(), client
}

// Dial opens a connection to ln with a five-second deadline, closed when tb ends, for a test
// that writes raw requests and reads what comes back.
func Dial(tb testing.TB, ln net.Listener) net.Conn {
	tb.Helper()

	dial := func() (net.Conn, error) { return net.Dial(ln.Addr().Network(), ln.Addr().String()) } //nolint:noctx // as above
	if inMemory, ok := ln.(*fasthttputil.InmemoryListener); ok {
		dial = inMemory.Dial
	}
	conn, err := dial()
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = conn.Close() }) //nolint:errcheck // usually closed by the server already
	require.NoError(tb, conn.SetDeadline(time.Now().Add(5*time.Second)))
	return conn
}

// FieldLines returns n header lines named prefix followed by the line's index, each holding
// value, for a raw request or response with more lines than a limit allows.
func FieldLines(prefix, value string, n int) string {
	var lines strings.Builder
	for i := range n {
		fmt.Fprintf(&lines, "%s%d: %s\r\n", prefix, i, value)
	}
	return lines.String()
}
