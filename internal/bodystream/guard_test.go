package bodystream_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

// readByte reads a byte from upload, which has to be an io.Reader, and returns a panic as an error.
func readByte(upload any) (err error) { //nolint:nonamedreturns // recover sets it
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	_, err = upload.(io.Reader).Read(make([]byte, 1)) //nolint:errcheck,forcetypeassert // a panic is returned
	return err                                        //nolint:wrapcheck // the test looks at the reader's own
}

// sendPipe returns a handler that sends size bytes of a pipe that holds two, or all with -1.
func sendPipe(size int) fiber.Handler {
	return func(c fiber.Ctx) error {
		r, w, err := os.Pipe()
		if err != nil {
			return err //nolint:wrapcheck // the test needs none
		}
		_, err = w.WriteString("ok")
		return errors.Join(err, w.Close(), c.SendStream(r, size))
	}
}

// The server takes the stream of an upload back once it is done with the request. A stream writer or a goroutine that
// reads on by then gets an error, also if the client has left, and however the handler got the stream.
func Test_Guard_ReadAfterRequest(t *testing.T) {
	t.Parallel()
	bodyStream := func(c fiber.Ctx) io.Reader { return c.BodyStream() }
	untilClientLeaves := func(w *bufio.Writer) {
		for {
			if _, err := w.WriteString("x"); err != nil || w.Flush() != nil {
				return
			}
		}
	}
	write := func(c fiber.Ctx) error { return c.SendStreamWriter(untilClientLeaves) }
	const declared, chunked = "Content-Length: 100000\r\n\r\n", "Transfer-Encoding: chunked\r\n\r\n186a0\r\n"
	part, whole := strings.Repeat("a", 10000), strings.Repeat("a", 100000)
	for name, tc := range map[string]struct {
		stream  func(fiber.Ctx) io.Reader
		answer  fiber.Handler
		request string
		stays   bool // the client does, and the connection with it
	}{
		"Ctx.BodyStream":     {stream: bodyStream, answer: write, request: declared + part},
		"Request.BodyStream": {stream: func(c fiber.Ctx) io.Reader { return c.Request().BodyStream() }, answer: write, request: declared + part},
		"RequestCtx.RequestBodyStream": {
			stream: func(c fiber.Ctx) io.Reader { return c.RequestCtx().RequestBodyStream() }, answer: write, request: declared + part,
		},
		"chunked":   {stream: bodyStream, answer: write, request: chunked + part},
		"goroutine": {stream: bodyStream, answer: func(c fiber.Ctx) error { return c.SendString("ok") }, request: declared + whole, stays: true},
		"goroutine of a writer": {stream: bodyStream, answer: func(c fiber.Ctx) error {
			return c.SendStreamWriter(func(*bufio.Writer) {})
		}, request: declared + whole, stays: true},
		"goroutine of a stream": {stream: bodyStream, answer: func(c fiber.Ctx) error {
			return c.SendStream(strings.NewReader("ok"))
		}, request: declared + whole, stays: true},
		"goroutine of a file": {stream: bodyStream, answer: func(c fiber.Ctx) error {
			f, err := os.Open("guard.go")
			if err != nil {
				return err //nolint:wrapcheck // the test needs none
			}
			return c.SendStream(f)
		}, request: declared + whole, stays: true},
		"goroutine of a pipe":             {stream: bodyStream, answer: sendPipe(-1), request: declared + whole, stays: true},
		"goroutine of a pipe with a size": {stream: bodyStream, answer: sendPipe(1), request: declared + whole, stays: true},
		"answer without a body": {stream: bodyStream, answer: func(c fiber.Ctx) error {
			c.Status(fiber.StatusNoContent).Response().SetBodyStreamWriter(untilClientLeaves)
			return nil
		}, request: declared + whole, stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var uploads sync.Map // by connection
			late := make(chan error, 1)
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", func(c fiber.Ctx) error {
				uploads.Store(c.RequestCtx().Conn(), tc.stream(c))
				return tc.answer(c)
			})
			// The server calls it right after it has let go of the request.
			app.Server().ConnState = func(conn net.Conn, state fasthttp.ConnState) {
				if state != fasthttp.StateIdle && state != fasthttp.StateClosed {
					return
				}
				if upload, ok := uploads.LoadAndDelete(conn); ok {
					late <- readByte(upload)
				}
			}
			conn := apptest.Dial(t, apptest.Serve(t, app))
			_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: example.com\r\n"+tc.request)
			require.NoError(t, err)
			_, err = conn.Read(make([]byte, 1))
			require.NoError(t, err)
			if !tc.stays {
				require.NoError(t, conn.Close())
			}
			require.ErrorIs(t, apptest.Recv(t, late, 10*time.Second), io.ErrUnexpectedEOF)
		})
	}
}

// waitingConn closes waits when the server reads on after the left bytes that the client sends. It takes no read
// deadline if refuses is set.
type waitingConn struct {
	net.Conn
	waits   chan struct{}
	left    int
	refuses bool
}

func (c *waitingConn) Read(p []byte) (int, error) {
	if c.left == 0 {
		close(c.waits)
	}
	n, err := c.Conn.Read(p)
	c.left -= n
	return n, err //nolint:wrapcheck // the connection's own
}

func (c *waitingConn) SetReadDeadline(deadline time.Time) error {
	if c.refuses {
		return net.ErrClosed
	}
	return c.Conn.SetReadDeadline(deadline) //nolint:wrapcheck // the connection's own
}

// A handler or a goroutine it leaves behind can wait for the rest of an upload the client does not send. The answer does
// not wait for it, and the read fails.
func Test_Guard_EndsWaitingRead(t *testing.T) {
	t.Parallel()
	const request = "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 10000\r\n\r\n"
	for name, tc := range map[string]struct {
		answer  string
		refuses bool
		timeout bool
	}{
		"goroutine":               {answer: "\r\n\r\nok"},
		"timeout":                 {answer: "\r\n\r\nService Unavailable", timeout: true},
		"goroutine, no deadlines": {refuses: true}, // only the end of the connection ends the read
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, client := net.Pipe()
			require.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
			sent := request + strings.Repeat("a", 9000)
			conn := &waitingConn{Conn: server, waits: make(chan struct{}), left: len(sent), refuses: tc.refuses}
			done := make(chan error, 1)
			read := func(upload io.Reader) {
				_, err := io.Copy(io.Discard, upload)
				done <- err
			}
			handler := func(c fiber.Ctx) error {
				go read(c.BodyStream())
				<-conn.waits
				return c.SendString("ok")
			}
			if tc.timeout {
				handler = timeout.New(func(c fiber.Ctx) error {
					read(c.BodyStream())
					return nil
				}, timeout.Config{Timeout: 20 * time.Millisecond})
			}
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", handler)
			app.Handler() // builds the routes, as Listener would
			go func() {
				_ = app.Server().ServeConn(conn) //nolint:errcheck // that of a connection that was closed
				_ = server.Close()               //nolint:errcheck // closed already in one case
			}()
			_, err := io.WriteString(client, sent)
			require.NoError(t, err)
			answer, err := io.ReadAll(client)
			require.NoError(t, err)
			require.True(t, strings.HasSuffix(string(answer), tc.answer), string(answer))
			require.Equal(t, !tc.refuses, strings.Contains(string(answer), "Connection: close"))
			require.Error(t, apptest.Recv(t, done, 10*time.Second))
		})
	}
}

// sentStream records how the response was closed.
type sentStream struct {
	io.Reader
	closed chan error
}

func (s sentStream) CloseWithError(err error) error {
	s.closed <- err
	return nil
}

// SendStream sends a stream with a streamed upload on the request as it does without one.
func Test_Until_KeepsWhatTheStreamDeclares(t *testing.T) {
	t.Parallel()
	closed := make(chan error, 1)
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/limited", func(c fiber.Ctx) error {
		stream := io.LimitReader(strings.NewReader("hello"), 4)
		if err := c.SendStream(stream); err != nil {
			return err
		}
		_, err := stream.Read(make([]byte, 1)) // the length is that of the rest
		return err                             //nolint:wrapcheck // the test needs none
	})
	app.Post("/closed", func(c fiber.Ctx) error {
		return c.SendStream(sentStream{Reader: strings.NewReader("hello"), closed: closed})
	})
	app.Post("/file", func(c fiber.Ctx) error {
		f, err := os.Open("guard.go") // longer than the size, as a log that grows is
		if err != nil {
			return err //nolint:wrapcheck // the test needs none
		}
		return c.SendStream(f, 7)
	})
	app.Post("/pipe", sendPipe(1))
	req := apptest.Req(fiber.MethodPost, "/limited")
	req.Body = io.NopCloser(strings.NewReader("a"))
	resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, "ell")
	require.Equal(t, "3", resp.Header.Get(fiber.HeaderContentLength))

	req = apptest.Req(fiber.MethodPost, "/closed")
	req.Body = io.NopCloser(strings.NewReader("a"))
	apptest.ExpectBody(t, app, req, fiber.StatusOK, "hello")
	require.NoError(t, apptest.Recv(t, closed, 10*time.Second))

	for path, body := range map[string]string{"/file": "package", "/pipe": "o"} {
		req = apptest.Req(fiber.MethodPost, path)
		req.Body = io.NopCloser(strings.NewReader("a"))
		apptest.ExpectBody(t, app, req, fiber.StatusOK, body)
	}
}

// A pipe is an *os.File like the file of a handler, but it can bring the upload, which is read once the handler returned.
func Test_Guard_LastsForAPipe(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/", func(c fiber.Ctx) error {
		r, w, err := os.Pipe()
		if err != nil {
			return err //nolint:wrapcheck // the test needs none
		}
		upload := c.BodyStream()
		go func() {
			_, copyErr := io.Copy(w, upload)
			assert.NoError(t, copyErr)
			assert.NoError(t, w.Close())
		}()
		return c.SendStream(r)
	})
	upload := strings.Repeat("a", 1<<20)
	req := apptest.Req(fiber.MethodPost, "/")
	req.Body = io.NopCloser(strings.NewReader(upload))
	apptest.ExpectBody(t, app, req, fiber.StatusOK, upload)
}
