package fiber

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/tlstest"
)

// serveTCP serves app on a TCP listener until t ends and returns a function that connects to it. A connection of an
// in-memory listener is never reset.
func serveTCP(t *testing.T, app *App, server, client *tls.Config) func() net.Conn {
	t.Helper()

	ln, err := net.Listen(NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	if server != nil {
		ln = tls.NewListener(ln, server)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- app.Listener(ln, ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		require.NoError(t, app.Shutdown())
		require.NoError(t, apptest.Recv(t, stopped, listenWait))
	})

	return func() net.Conn {
		conn, dialErr := net.Dial(NetworkTCP4, addr)
		require.NoError(t, dialErr)
		if client != nil {
			conn = tls.Client(conn, client)
		}
		t.Cleanup(func() { _ = conn.Close() }) //nolint:errcheck // closed by the test already
		require.NoError(t, conn.SetDeadline(time.Now().Add(refusedBodyTime)))
		return conn
	}
}

// A client that sends all of its body before it reads the answer, as a browser does, gets the 413.
func Test_App_RequestBody_RefusalReachesClient(t *testing.T) {
	t.Parallel()
	server, client, err := tlstest.GetTLSConfigs()
	require.NoError(t, err)
	client.ServerName = "127.0.0.1"

	const post = "POST / HTTP/1.1\r\nHost: example.com\r\n"
	body := strings.Repeat("a", 16<<20) // more than the buffers of a connection take
	declared := post + "Content-Length: 16777216\r\n\r\n" + body
	for name, tc := range map[string]struct {
		server, client *tls.Config
		request        string
		maxConnsPerIP  int
	}{
		"declared":          {request: declared},
		"declared over TLS": {request: declared, server: server, client: client},
		"chunked":           {request: post + "Transfer-Encoding: chunked\r\n\r\n1000000\r\n" + body + "\r\n0\r\n\r\n"},
		"no half-close":     {request: declared, maxConnsPerIP: 8}, // wraps the connection
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{BodyLimit: 1 << 10})
			app.Server().MaxConnsPerIP = tc.maxConnsPerIP
			dial := serveTCP(t, app, tc.server, tc.client)
			upload := func() error {
				conn := dial()
				defer conn.Close() //nolint:errcheck // the answer was read

				// in parts, as a write that the system takes whole does not fail
				_, writeErr := io.Copy(conn, io.LimitReader(strings.NewReader(tc.request), int64(len(tc.request))))
				require.NoError(t, writeErr)
				resp, readErr := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, readErr)
				require.Equal(t, StatusRequestEntityTooLarge, resp.StatusCode)
				require.Equal(t, "Request Entity Too Large", apptest.Body(t, resp))
				require.True(t, resp.Close)
				return nil
			}
			require.NoError(t, upload())
			app.Hooks().OnPreShutdown(upload) // serveTCP shuts the app down, which serves until its hooks are done
		})
	}
}

// The answer ends with the server's side of the connection. The other side closes when the time of a request to arrive
// is over or the server shuts down, even while the client goes on sending.
func Test_App_RequestBody_RefusalEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end     func(app *App) error
		timeout time.Duration
	}{
		"ReadTimeout":                  {end: func(*App) error { return nil }, timeout: 2 * time.Second},
		"shutdown":                     {end: (*App).Shutdown},
		"shutdown of the server alone": {end: func(app *App) error { return app.Server().Shutdown() }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{BodyLimit: 1 << 10, ReadTimeout: tc.timeout})
			conn := serveTCP(t, app, nil, nil)()
			_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1048576\r\n\r\nhello")
			require.NoError(t, err)
			answer, err := io.ReadAll(conn)
			require.NoError(t, err)
			require.Contains(t, string(answer), "HTTP/1.1 413 Request Entity Too Large\r\n")

			ended := make(chan error, 1)
			go func() { ended <- tc.end(app) }()
			require.Eventually(t, func() bool {
				_, writeErr := conn.Write([]byte("a"))
				return writeErr != nil
			}, refusedBodyIdle, 10*time.Millisecond, "the server did not close the connection")
			require.NoError(t, apptest.Recv(t, ended, listenWait))
		})
	}
}

// slowHalfClose takes as long to close the server's side as TLS does when the client does not read.
type slowHalfClose struct{ net.Conn }

func (slowHalfClose) CloseWrite() error {
	time.Sleep(5 * time.Second)
	return nil
}

// The time that the half-close takes counts toward the limit.
func Test_App_RequestBody_RefusalLimit(t *testing.T) {
	t.Parallel()
	for limit, took := range map[time.Duration]time.Duration{
		2 * time.Second: 5 * time.Second, // nothing is left for the rest of the body
		7 * time.Second: 7 * time.Second,
	} {
		t.Run(limit.String(), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				server, client := net.Pipe()
				defer client.Close() //nolint:errcheck // never fails
				start := time.Now()
				require.NoError(t, (&refusedBody{conn: slowHalfClose{server}, limit: limit}).Close())
				require.Equal(t, took, time.Since(start))
			})
		})
	}
}

func Test_App_RequestBody_DropRest(t *testing.T) {
	t.Parallel()
	const short, long = 200 * time.Millisecond, time.Minute
	stopped := make(chan struct{})
	close(stopped)
	for name, tc := range map[string]struct {
		client      func(conn net.Conn)
		stop        <-chan struct{}
		limit, idle time.Duration
	}{
		//nolint:errcheck // never fails
		"closed by the client": {limit: long, idle: long, client: func(conn net.Conn) { _ = conn.Close() }},
		"silent":               {limit: long, idle: short, client: func(net.Conn) {}},
		"never done": {limit: short, idle: long, client: func(conn net.Conn) {
			for {
				if _, err := conn.Write([]byte("a")); err != nil {
					return
				}
			}
		}},
		"stopped": {limit: long, idle: long, client: func(net.Conn) {}, stop: stopped},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, client := net.Pipe()
			defer server.Close() //nolint:errcheck // never fails
			go tc.client(client)
			apptest.Bounded(t, listenWait, "dropRest", func() { dropRest(server, tc.limit, tc.idle, tc.stop) })
		})
	}
}
