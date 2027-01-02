package fiber

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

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

// upload sends a request in parts, as a write that the system takes whole does not fail, and then reads the answer.
func upload(t *testing.T, conn net.Conn, reader *bufio.Reader, request string) *http.Response {
	t.Helper()

	_, err := io.Copy(conn, io.LimitReader(strings.NewReader(request), int64(len(request))))
	require.NoError(t, err)
	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	return resp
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
	stream := func(c Ctx, _ error) error {
		return c.Status(StatusRequestEntityTooLarge).SendStream(strings.NewReader("Request Entity Too Large"))
	}
	for name, tc := range map[string]struct {
		server, client *tls.Config
		errorHandler   ErrorHandler
		request        string
		maxConnsPerIP  int
	}{
		"declared":          {request: declared},
		"declared over TLS": {request: declared, server: server, client: client},
		"chunked":           {request: post + "Transfer-Encoding: chunked\r\n\r\n1000000\r\n" + body + "\r\n0\r\n\r\n"},
		"streamed answer":   {request: declared, errorHandler: stream},
		"no half-close":     {request: declared, maxConnsPerIP: 8}, // wraps the connection
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{BodyLimit: 1 << 10, ErrorHandler: tc.errorHandler})
			app.Server().MaxConnsPerIP = tc.maxConnsPerIP
			dial := serveTCP(t, app, tc.server, tc.client)
			refused := func() error {
				conn := dial()
				defer conn.Close() //nolint:errcheck // the answer was read

				resp := upload(t, conn, bufio.NewReader(conn), tc.request)
				require.Equal(t, StatusRequestEntityTooLarge, resp.StatusCode)
				require.Equal(t, "Request Entity Too Large", apptest.Body(t, resp))
				require.True(t, resp.Close)
				return nil
			}
			require.NoError(t, refused())
			app.Hooks().OnPreShutdown(refused) // serveTCP shuts the app down, which serves until its hooks are done
		})
	}
}

// The client also gets an answer that a handler gives before it has read all of a streamed body. The connection serves
// the next request if fasthttp has read the rest, which it does with up to 256 KiB.
func Test_App_RequestBody_EarlyAnswer(t *testing.T) {
	t.Parallel()
	app := New(Config{BodyLimit: 1 << 10, StreamRequestBody: true})
	app.Post("/unread", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
	app.Post("/over-limit", func(c Ctx) error { return c.Send(c.Body()) })
	app.Post("/taken-off", func(c Ctx) error {
		c.Request().ResetBody()
		return c.SendStatus(StatusUnauthorized)
	})
	app.Post("/echo", func(c Ctx) error { return c.SendStream(io.LimitReader(c.BodyStream(), 5)) })
	late := func(c Ctx) error { // too late for fasthttp, which looks at it before it sends the answer
		fctx := c.RequestCtx()
		return c.SendStream(readerFunc(func([]byte) (int, error) { fctx.SetConnectionClose(); return 0, io.EOF }))
	}
	app.Post("/late", late)
	app.Post("/taken-off-late", func(c Ctx) error {
		c.Request().ResetBody()
		return late(c)
	})
	dial := serveTCP(t, app, nil, nil)

	for size, requests := range map[int]int{streamedBodyHead: 1, 100 << 10: 2, 16 << 20: 1} {
		body := strings.Repeat("a", size)
		for framing, rest := range map[string]string{
			"declared": fmt.Sprintf("Content-Length: %d\r\n\r\n%s", size, body),
			"chunked":  fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", size, body),
		} {
			for path, status := range map[string]int{
				"/unread": StatusUnauthorized, "/taken-off": StatusUnauthorized, "/taken-off-late": StatusOK,
				"/over-limit": StatusRequestEntityTooLarge, "/echo": StatusOK, "/late": StatusOK,
			} {
				small := size == streamedBodyHead // but over the BodyLimit, so that some of it is left
				if requests == 1 && strings.HasSuffix(path, "late") || small && path == "/echo" {
					continue // closed at once, see refusedBody.Close
				}
				request := "POST " + path + " HTTP/1.1\r\nHost: example.com\r\n"
				if small || requests == 1 && path == "/taken-off" && framing == "chunked" {
					request += "Connection: close\r\n" // nothing else ends the connection, or tells that fasthttp does
				}
				t.Run(fmt.Sprint(path, " ", framing, " ", size), func(t *testing.T) {
					t.Parallel()
					conn := dial()
					reader := bufio.NewReader(conn)
					for range requests {
						resp := upload(t, conn, reader, request+rest)
						require.Equal(t, status, resp.StatusCode)
						apptest.Body(t, resp)
					}
					if requests == 1 {
						_, err := reader.ReadByte()
						require.ErrorIs(t, err, io.EOF)
					}
				})
			}
		}
	}
}

// The server does not wait for the client if nothing of the body is left. Nor does it wait for one that does not know
// that the connection ends, and would send its next request on it: there is no half-close with MaxConnsPerIP, and the
// answer to a chunked body does not say it.
func Test_App_RequestBody_EarlyAnswerClosesAtOnce(t *testing.T) {
	t.Parallel()
	app := New(Config{StreamRequestBody: true})
	app.Server().MaxConnsPerIP = 8 // wraps the connection
	app.Post("/unread", func(c Ctx) error { return c.SendStatus(StatusOK) })
	app.Post("/read", func(c Ctx) error {
		_, err := io.Copy(io.Discard, c.BodyStream())
		return errors.Join(err, c.SendStatus(StatusOK))
	})
	app.Post("/form", func(c Ctx) error { // takes the body off the request
		_, err := c.MultipartForm()
		return errors.Join(err, c.SendStatus(StatusOK))
	})
	app.Post("/echo", func(c Ctx) error { return c.SendStream(c.BodyStream()) })
	dial := serveTCP(t, app, nil, nil)
	const last = " HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n"
	for name, request := range map[string]string{
		"read":          "/read" + last + "Content-Length: 5\r\n\r\nhello",
		"read, chunked": "/read" + last + "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		"form, chunked": "/form" + last + "Content-Type: multipart/form-data; boundary=b\r\n" +
			"Transfer-Encoding: chunked\r\n\r\n9\r\n--b--\r\n\r\n\r\n0\r\n\r\n",
		"small":    "/unread" + last + "Content-Length: 5\r\n\r\nhello",
		"unread":   "/unread" + last + "Content-Length: 10000\r\n\r\n" + strings.Repeat("a", 10000),
		"streamed": "/echo" + last + "Content-Length: 10000\r\n\r\n" + strings.Repeat("a", 10000),
		"unread, chunked": "/unread HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n80000\r\n" +
			strings.Repeat("a", 512<<10) + "\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, start := dial(), time.Now()
			_, _ = io.WriteString(conn, "POST "+request) //nolint:errcheck // the server can reset the connection
			_, _ = io.Copy(io.Discard, conn)             //nolint:errcheck // as above
			require.Less(t, time.Since(start), refusedBodyIdle)
		})
	}
}

// The server leaves alone a connection that a handler has hijacked, and a request that timed out, whose handler may
// still read the body: -race would catch a conflict.
func Test_App_RequestBody_EarlyAnswerLeftAlone(t *testing.T) {
	t.Parallel()
	answer := strings.Repeat("a", 16<<20) // more than the buffers of a connection take
	pause := func() { time.Sleep(100 * time.Millisecond) }
	app := New(Config{StreamRequestBody: true})
	app.Server().KeepHijackedConns = true
	app.Post("/timeout", fasthttp.TimeoutHandler(func(fctx *fasthttp.RequestCtx) {
		pause()
		fctx.PostBody()
	}, 50*time.Millisecond, answer))
	app.Post("/hijack", func(c Ctx) error {
		c.RequestCtx().HijackSetNoResponse(true)
		c.RequestCtx().Hijack(func(conn net.Conn) {
			go func() {
				defer conn.Close() //nolint:errcheck // the test checks the answer
				pause()
				_, _ = io.WriteString(conn, "HTTP/1.1 408 Request Timeout\r\n\r\n"+answer) //nolint:errcheck // as above
			}()
		})
		return nil
	})
	dial := serveTCP(t, app, nil, nil)
	for _, path := range []string{"/timeout", "/hijack"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			conn := dial()
			_, err := io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: a.test\r\nContent-Length: 10000\r\n\r\n"+
				strings.Repeat("a", 10000))
			require.NoError(t, err)
			pause()
			pause()
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.Equal(t, StatusRequestTimeout, resp.StatusCode)
			require.Len(t, apptest.Body(t, resp), len(answer))
		})
	}
}

// Over HTTP/2, an early answer with "Connection: close" must not end the other requests on its connection.
func Test_App_RequestBody_EarlyAnswerOverHTTP2(t *testing.T) {
	t.Parallel()
	app, started, finish := New(Config{StreamRequestBody: true}), make(chan struct{}), make(chan struct{})
	app.Get("/", func(c Ctx) error {
		close(started)
		<-finish
		return c.SendString("whole")
	})
	app.Post("/", func(c Ctx) error {
		c.Set(HeaderConnection, "close")
		return c.SendStatus(StatusUnauthorized)
	})
	url, client := listenHTTP2(t, app), protocolClient(t, true)
	other := make(chan error, 1)
	go func() {
		resp, err := client.Get(url) //nolint:noctx // the client has a timeout
		if err == nil {
			err = resp.Body.Close()
		}
		other <- err
	}()
	<-started
	resp, err := client.Post(url, MIMEOctetStream, strings.NewReader(strings.Repeat("a", 1<<20))) //nolint:noctx // as above
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, StatusUnauthorized, resp.StatusCode)
	time.Sleep(refusedBodyIdle/10 + 200*time.Millisecond) // for as long as the server waits for the rest of a body
	close(finish)
	require.NoError(t, apptest.Recv(t, other, 5*time.Second, "no answer"))
}

// A second start does not wrap the handler again, and an app whose server no longer streams gets the bodies in memory.
func Test_App_RequestBody_StreamHook_Reinstalled(t *testing.T) {
	t.Parallel()
	app := New(Config{StreamRequestBody: true})
	app.Post("/", func(c Ctx) error { return c.SendString(strconv.FormatBool(c.BodyStream() != nil)) })
	app.hookServer()
	installed := app.Server().Handler
	for _, stream := range []bool{true, false} {
		app.Server().StreamRequestBody = stream
		req := httptest.NewRequest(MethodPost, "/", strings.NewReader("hello"))
		apptest.ExpectBody(t, app, req, StatusOK, strconv.FormatBool(stream))
		require.Equal(t, stream, sameFunc(app.Server().Handler, installed))
	}
}

// The answer ends with the server's side of the connection. The other side closes when the time of a request to arrive
// is over or the server shuts down, even while the client goes on sending.
func Test_App_RequestBody_RefusalEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end     func(app *App) error
		timeout time.Duration
		stream  bool
	}{
		"ReadTimeout":                  {end: func(*App) error { return nil }, timeout: 2 * time.Second},
		"shutdown":                     {end: (*App).Shutdown},
		"shutdown, streamed body":      {end: (*App).Shutdown, stream: true},
		"shutdown of the server alone": {end: func(app *App) error { return app.Server().Shutdown() }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{BodyLimit: 1 << 10, ReadTimeout: tc.timeout, StreamRequestBody: tc.stream})
			app.Post("/", func(Ctx) error { return ErrRequestEntityTooLarge })
			conn := serveTCP(t, app, nil, nil)()
			_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1048576\r\n\r\n"+
				strings.Repeat("a", streamedBodyHead))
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
				var fctx fasthttp.RequestCtx
				fctx.Init2(slowHalfClose{server}, nil, false)
				// This body is at its end, but Close must not ask it, as the answer may still read it.
				fctx.Request.SetBodyStream(strings.NewReader(""), 0)
				body := &refusedBody{fctx: &fctx, upload: fctx.Request.BodyStream(), streamed: true, limit: limit}
				start := time.Now()
				require.NoError(t, body.Close())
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
