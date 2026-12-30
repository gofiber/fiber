package bodystream_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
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

// A goroutine that a handler leaves behind can wait for the rest of an upload the client does not send. The answer does
// not wait for it, and the read fails.
func Test_Guard_EndsWaitingRead(t *testing.T) {
	t.Parallel()
	read := make(chan error, 1)
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/", func(c fiber.Ctx) error {
		upload, reading := c.BodyStream(), make(chan struct{})
		go func() {
			_, err := io.CopyN(io.Discard, upload, 9000)
			assert.NoError(t, err)
			close(reading)
			_, err = io.Copy(io.Discard, upload)
			read <- err
		}()
		<-reading
		time.Sleep(20 * time.Millisecond) // for the read to wait, though it fails either way
		return c.SendString("ok")
	})
	conn := apptest.Dial(t, apptest.Serve(t, app))
	_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 10000\r\n\r\n"+strings.Repeat("a", 9000))
	require.NoError(t, err)
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(answer), "Connection: close")
	require.True(t, strings.HasSuffix(string(answer), "\r\n\r\nok"))
	require.Error(t, apptest.Recv(t, read, 10*time.Second))
}
