package apptest

import (
	"errors"
	"fmt"
	"net"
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
	*fasthttputil.InmemoryListener
	closed chan struct{}
	once   sync.Once
}

func (ln *servedListener) Close() error {
	ln.once.Do(func() { close(ln.closed) })
	return ln.InmemoryListener.Close() //nolint:wrapcheck // the listener's own
}

// Serve serves app on an in-memory listener until tb ends, when the app is shut down, unless the
// test did so itself, and the error Listener returned is checked. It returns the listener, ready
// to dial: a server that stops before it serves, as one whose BeforeServeFunc fails does, fails the
// test with its error instead of leaving a dial waiting for an accept that never comes.
func Serve[C any](tb testing.TB, app Server[C], config ...C) *fasthttputil.InmemoryListener {
	tb.Helper()

	ln := &servedListener{InmemoryListener: fasthttputil.NewInmemoryListener(), closed: make(chan struct{})}
	var listenErr error
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		listenErr = app.Listener(ln, config...)
		// A dial the server will never accept fails at once; a server that served closed ln already.
		_ = ln.Close() //nolint:errcheck // closed already when the server served
	}()
	tb.Cleanup(func() {
		select {
		case <-ln.closed: // shut down already: another shutdown would run the app's hooks once more
		default:
			require.NoError(tb, app.Shutdown())
		}
		<-stopped
		if listenErr != nil && !errors.Is(listenErr, net.ErrClosed) {
			require.NoError(tb, listenErr)
		}
	})
	require.Eventually(tb, func() bool {
		select {
		case <-stopped:
			return true // reported below
		default:
			conn, err := ln.Dial()
			return err == nil && conn.Close() == nil
		}
	}, time.Second, 5*time.Millisecond, "the server did not start serving")
	select {
	case <-stopped:
		require.NoError(tb, listenErr, "the server stopped before it served")
		require.FailNow(tb, "the server stopped before it served")
	default:
	}
	return ln.InmemoryListener
}

// Dial opens a connection to ln with a five-second deadline, closed when tb ends, for a test
// that writes raw requests and reads what comes back.
func Dial(tb testing.TB, ln *fasthttputil.InmemoryListener) net.Conn {
	tb.Helper()

	conn, err := ln.Dial()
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
