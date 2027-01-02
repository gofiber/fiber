package fiber

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
)

// copyCloser is a Local that counts the times it was closed.
type copyCloser struct{ closed atomic.Int32 }

func (c *copyCloser) Close() error {
	c.closed.Add(1)
	return nil
}

// copyOf serves a request with a method, a target, a header and Locals to a handler that copies its context, and
// returns the copy once the request was answered and another was served, which reuses the request's context.
func copyOf(t *testing.T, app *App, during func(c Ctx)) *CtxCopy {
	t.Helper()
	copies := make(chan *CtxCopy, 1)
	app.Use(func(c Ctx) error {
		c.Locals("user", "alice")
		c.SetContext(context.WithValue(c.Context(), copyKey{}, "trace"))
		return c.Next()
	})
	app.Post("/items/:id", func(c Ctx) error {
		if during != nil {
			during(c)
		}
		copies <- CopyCtx(c)
		c.Locals("user", "changed since the copy")
		return c.SendStatus(StatusAccepted)
	})
	app.Get("/other", func(c Ctx) error { return c.SendString("other") })
	req := httptest.NewRequest(MethodPost, "/items/7?page=2", strings.NewReader("body"))
	req.Header.Set("X-Custom", "value")
	apptest.Expect(t, app, req, StatusAccepted)
	apptest.Expect(t, app, "/other", StatusOK)
	k := apptest.Recv(t, copies, time.Second, "the handler made no copy")
	t.Cleanup(k.Release)
	return k
}

// copyKey is the key of a value of the request's context.
type copyKey struct{}

// Test_CopyCtx gives a context built of a copy what the request held when it was copied, once the request was
// answered and its own context serves another: the method, the target, the headers, the Locals and the values of
// its context. The body, the response and the params of the route are not copied.
func Test_CopyCtx(t *testing.T) {
	t.Parallel()
	app := New()
	k := copyOf(t, app, nil)
	c, done := k.Ctx()
	defer done()

	require.Same(t, app, c.App())
	require.Equal(t, MethodPost, c.Method())
	require.Equal(t, "/items/7", c.Path())
	require.Equal(t, "/items/7?page=2", c.OriginalURL())
	require.Equal(t, "2", c.Query("page"))
	require.Equal(t, "value", c.Get("X-Custom"))
	require.Equal(t, "example.com", c.Host())
	require.Equal(t, "http", c.Scheme())
	require.Equal(t, "alice", c.Locals("user"))
	require.Equal(t, "trace", c.Context().Value(copyKey{}))
	require.Empty(t, c.Body())
	require.Empty(t, c.Params("id"))
	require.Equal(t, StatusOK, c.Response().StatusCode())
}

// Test_CopyCtx_Independent builds contexts that share nothing a handler writes: a Local, a context or a response
// one of them sets is not another's, nor a later one's.
func Test_CopyCtx_Independent(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	first, doneFirst := k.Ctx()
	second, doneSecond := k.Ctx()
	require.NotSame(t, first, second)

	first.Locals("user", "bob")
	first.Locals("own", 1)
	first.SetContext(context.Background())
	require.NoError(t, first.Status(StatusTeapot).SendString("written"))
	require.Equal(t, "alice", second.Locals("user"))
	require.Nil(t, second.Locals("own"))
	require.Equal(t, "trace", second.Context().Value(copyKey{}))
	require.Equal(t, StatusOK, second.Response().StatusCode())
	doneFirst()
	doneSecond()

	for range 4 { // which are built on what the two gave back
		c, done := k.Ctx()
		require.Equal(t, "alice", c.Locals("user"))
		require.Nil(t, c.Locals("own"))
		require.Equal(t, "trace", c.Context().Value(copyKey{}))
		require.Equal(t, StatusOK, c.Response().StatusCode())
		require.Empty(t, c.Response().Body())
		done()
	}
}

// Test_CopyCtx_Concurrent builds and gives back contexts of one copy on many goroutines at once.
func Test_CopyCtx_Concurrent(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			c, done := k.Ctx()
			defer done()
			c.Locals("own", i)
			if c.Locals("user") != "alice" || c.Locals("own") != i || c.Get("X-Custom") != "value" {
				t.Errorf("context %d does not hold the copy and its own Local", i)
			}
		})
	}
	wg.Wait()
}

// Test_CopyCtx_ClosesNothing closes neither a Local of the request nor one a handler stored on a context built
// of the copy: the request closes its own as it ends, once, and what a handler stores is the handler's to close.
func Test_CopyCtx_ClosesNothing(t *testing.T) {
	t.Parallel()
	lent, stored := new(copyCloser), new(copyCloser)
	k := copyOf(t, New(), func(c Ctx) { c.Locals("lent", lent) })
	require.Equal(t, int32(1), lent.closed.Load(), "the request closes its Local as it ends")

	c, done := k.Ctx()
	require.Same(t, lent, c.Locals("lent"))
	c.Locals("stored", stored)
	c.Locals("lent", stored)
	done()
	require.Equal(t, int32(1), lent.closed.Load())
	require.Zero(t, stored.closed.Load())

	c, done = k.Ctx()
	defer done()
	require.Same(t, lent, c.Locals("lent"))
	require.Nil(t, c.Locals("stored"))
}

// Test_CopyCtx_ClosesNothing_OddKeys closes nothing either when a handler stored a Local under a key that cannot
// be taken off again, one that does not equal itself or cannot be compared: what the context was built on is then
// left to the garbage collector, which closes nothing, rather than reset.
func Test_CopyCtx_ClosesNothing_OddKeys(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]any{"a key that does not equal itself": math.NaN(), "a key that cannot be compared": []int{1}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := copyOf(t, New(), nil)
			stored := new(copyCloser)
			c, done := k.Ctx()
			c.Locals(key, stored)
			c.Locals("plain", stored)
			require.NotPanics(t, done)
			require.Zero(t, stored.closed.Load())

			c, done = k.Ctx()
			defer done()
			require.Nil(t, c.Locals("plain"))
		})
	}
}

// copyTestConn is a connection with addresses and, as fasthttp tells a TLS connection, a TLS state.
type copyTestConn struct {
	net.Conn
	state tls.ConnectionState
}

func (*copyTestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 4711}
}

func (*copyTestConn) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443} }
func (*copyTestConn) Handshake() error    { return nil }

func (c *copyTestConn) ConnectionState() tls.ConnectionState { return c.state }

// Test_CopyCtx_Connection gives a context built of a copy the addresses and the TLS state of the request's
// connection, and a connection that carries no bytes: what a handler reads of it is the end, and what it writes to
// it is lost, where the request's would break the response.
func Test_CopyCtx_Connection(t *testing.T) {
	t.Parallel()
	app := New()
	fctx := new(fasthttp.RequestCtx)
	fctx.Init2(&copyTestConn{state: tls.ConnectionState{Version: tls.VersionTLS13, ServerName: "example.com"}}, nil, true)
	fctx.Request.Header.SetMethod(MethodGet)
	fctx.Request.SetRequestURI("/")
	request := app.AcquireCtx(fctx)
	k := CopyCtx(request)
	defer k.Release()
	app.ReleaseCtx(request)

	c, done := k.Ctx()
	defer done()
	require.Equal(t, "https", c.Scheme())
	require.True(t, c.Secure())
	require.Equal(t, "192.0.2.7", c.IP())
	require.Equal(t, "192.0.2.7:4711", c.RequestCtx().RemoteAddr().String())
	require.Equal(t, "192.0.2.1:443", c.RequestCtx().LocalAddr().String())
	state := c.RequestCtx().TLSConnectionState()
	require.NotNil(t, state)
	require.Equal(t, uint16(tls.VersionTLS13), state.Version)
	require.Equal(t, "example.com", state.ServerName)

	conn := c.RequestCtx().Conn()
	n, err := conn.Write([]byte("lost"))
	require.NoError(t, err)
	require.Equal(t, 4, n)
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err)
	require.NoError(t, conn.SetDeadline(time.Time{}))
	require.NoError(t, conn.SetReadDeadline(time.Time{}))
	require.NoError(t, conn.SetWriteDeadline(time.Time{}))
	handshaker, ok := conn.(interface{ Handshake() error })
	require.True(t, ok)
	require.NoError(t, handshaker.Handshake())
	require.NoError(t, conn.Close())
}

// Test_CopyCtx_Hijack does not build a later context on what one a handler hijacked was built on: a hijack
// stays on a RequestCtx through its reset.
func Test_CopyCtx_Hijack(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	for i := range 20 {
		c, done := k.Ctx()
		require.False(t, c.RequestCtx().Hijacked(), "context %d was built on a hijacked one", i)
		c.RequestCtx().Hijack(func(net.Conn) {})
		done()
	}
}

// Test_CopyCtx_RunningHandler leaves what a context was built on to a handler that goes on once those in front of it have returned.
func Test_CopyCtx_RunningHandler(t *testing.T) {
	t.Parallel()
	// Each answers on fctx and lets read go on with the body of the request.
	for name, answer := range map[string]func(fctx *fasthttp.RequestCtx, read func(body io.Reader)) any{
		"flushed": func(_ *fasthttp.RequestCtx, read func(io.Reader)) any {
			return func(w http.ResponseWriter, r *http.Request) {
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // fails once done has closed the stream
				read(r.Body)
			}
		},
		"hijacked": func(fctx *fasthttp.RequestCtx, read func(io.Reader)) any {
			return func(w http.ResponseWriter, _ *http.Request) {
				body := bytes.NewReader(fctx.Request.Body())
				_, _, err := http.NewResponseController(w).Hijack()
				assert.NoError(t, err)
				read(body)
			}
		},
		"timed out": func(fctx *fasthttp.RequestCtx, read func(io.Reader)) any {
			return fasthttp.RequestHandler(func(*fasthttp.RequestCtx) {
				go read(bytes.NewReader(fctx.Request.Body()))
				fctx.TimeoutError("late")
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := copyOf(t, New(), nil)
			c, done := k.Ctx()
			fctx := c.RequestCtx()
			fctx.Request.SetBodyString("of the copy")
			remote := fctx.RemoteAddr().String()

			givenBack, seen := make(chan struct{}), make(chan []any, 1)
			inner := New()
			inner.All("/items/:id", answer(fctx, func(body io.Reader) {
				<-givenBack
				read, err := io.ReadAll(body)
				seen <- []any{string(fctx.Request.Header.Peek("X-Custom")), fctx.UserValue("user"), string(read), fctx.RemoteAddr().String(), err}
			}))
			inner.Handler()(fctx)
			done()
			for range 20 {
				later, giveBack := k.Ctx()
				require.NotSame(t, fctx, later.RequestCtx())
				later.Request().SetBodyString("of a later")
				giveBack()
			}
			close(givenBack)
			require.Equal(t, []any{"value", "alice", "of the copy", remote, nil}, apptest.Recv(t, seen, 5*time.Second))
		})
	}
}

// Test_CopyCtx_HTTPHijack closes no Local either when a net/http handler takes the connection over.
func Test_CopyCtx_HTTPHijack(t *testing.T) {
	t.Parallel()
	lent := new(copyCloser)
	k := copyOf(t, New(), func(c Ctx) { c.Locals("lent", lent) })
	app, returned := New(), make(chan struct{})
	app.Use(func(w http.ResponseWriter, _ *http.Request) {
		defer close(returned)
		_, _, err := http.NewResponseController(w).Hijack()
		assert.NoError(t, err)
	})
	c, done := k.Ctx()
	app.Handler()(c.RequestCtx())
	done()
	apptest.Recv(t, returned, 5*time.Second)
	require.Never(t, func() bool { return lent.closed.Load() != 1 }, 50*time.Millisecond, 5*time.Millisecond, "closed by the copy")
}

func Benchmark_CopyCtx(b *testing.B) {
	app := New()
	fctx := new(fasthttp.RequestCtx)
	fctx.Request.Header.SetMethod(MethodPost)
	fctx.Request.SetRequestURI("/items/7?page=2")
	for i := range 8 {
		fctx.Request.Header.Set("X-Header-"+strconv.Itoa(i), "value")
	}
	c := app.AcquireCtx(fctx)
	defer app.ReleaseCtx(c)
	c.Locals("user", "alice")

	b.ReportAllocs()
	for b.Loop() {
		k := CopyCtx(c)
		cc, done := k.Ctx()
		if cc.Locals("user") != "alice" {
			b.Fatal("the context does not hold the copy")
		}
		done()
		k.Release()
	}
}

// fieldCtx is a custom Ctx that keeps the context of Context in a field of its own rather than in the Locals.
type fieldCtx struct {
	ctx context.Context //nolint:containedctx // what the test is about
	DefaultCtx
}

func (c *fieldCtx) Context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *fieldCtx) SetContext(ctx context.Context) { c.ctx = ctx }

func (c *fieldCtx) Reset(fctx *fasthttp.RequestCtx) {
	c.ctx = nil
	c.DefaultCtx.Reset(fctx)
}

// Test_CopyCtx_CustomCtx gives a context built of a copy the context of Context of the request whatever the
// app's own Ctx keeps it in: one that holds it in a field of its own does not find it among the Locals.
func Test_CopyCtx_CustomCtx(t *testing.T) {
	t.Parallel()
	app := NewWithCustomCtx(func(app *App) CustomCtx { return &fieldCtx{DefaultCtx: *NewDefaultCtx(app)} })
	k := copyOf(t, app, nil)
	c, done := k.Ctx()
	defer done()
	require.Equal(t, "trace", c.Context().Value(copyKey{}))
	require.Equal(t, "alice", c.Locals("user"))
}

// Test_CopyCtx_Abandoned leaves what a context was built on alone once a handler abandoned the context, as the
// sse middleware does to go on with it: the handler still reads it, so it is neither reset nor built on again.
func Test_CopyCtx_NextFindsNoHandler(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error {
		kept := CopyCtx(c)
		defer kept.Release()
		cc, done := kept.Ctx()
		defer done()
		return cc.Next()
	})
	app.Use(func(c Ctx) error { return c.SendString("next") })
	apptest.Expect(t, app, apptest.Req(MethodGet, "/"), StatusNotFound)
}

func Test_CopyCtx_Abandoned(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	kept, done := k.Ctx()
	kept.Abandon()
	kept.Locals("kept", "by the handler")
	done()
	for range 20 {
		c, giveBack := k.Ctx()
		require.NotSame(t, kept.RequestCtx(), c.RequestCtx(), "a context was built on what an abandoned one still holds")
		giveBack()
	}
	require.Equal(t, "by the handler", kept.Locals("kept"))
	require.Equal(t, "alice", kept.Locals("user"))
	require.Equal(t, MethodPost, kept.Method())
}

// closeStream is a response body whose Close runs a function, as the body of an sse stream that never started
// runs its OnDiscard.
type closeStream struct {
	onClose func()
}

func (*closeStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *closeStream) Close() error {
	s.onClose()
	return nil
}

// Test_CopyCtx_ResponseStream keeps a later context clear of a Local that the body stream of an earlier one
// stored as it was closed, which happens as the context is given back, and lets that Close still read the Locals.
func Test_CopyCtx_ResponseStream(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	late := new(copyCloser)
	seen := make([]any, 0, 20)
	for i := range 20 {
		c, done := k.Ctx()
		require.Nil(t, c.Locals("late"), "context %d holds a Local an earlier one stored", i)
		fctx := c.RequestCtx()
		fctx.Response.SetBodyStream(&closeStream{onClose: func() {
			seen = append(seen, fctx.UserValue("user"))
			fctx.SetUserValue("late", late)
		}}, -1)
		done()
	}
	require.Len(t, seen, 20)
	require.NotContains(t, seen, nil, "the Locals were gone when the body stream was closed")
	require.Zero(t, late.closed.Load())
}

// Test_CopyCtx_Timeout does not build a later context on what one was built on whose handler set a timeout
// response: that stays on a RequestCtx through its reset, as a hijack does.
func Test_CopyCtx_Timeout(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	for i := range 20 {
		c, done := k.Ctx()
		require.Nil(t, c.RequestCtx().LastTimeoutErrorResponse(), "context %d was built on a timed-out one", i)
		c.RequestCtx().TimeoutErrorWithResponse(&fasthttp.Response{})
		done()
	}
}

// Test_CopyCtx_ResponseStream_ReadsCtx lets the body stream of a context built of a copy still read that
// context as it is closed, which happens as the context is given back: the sse middleware's OnDiscard is given it.
func Test_CopyCtx_ResponseStream_ReadsCtx(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	c, done := k.Ctx()
	var user any
	var method string
	c.RequestCtx().Response.SetBodyStream(&closeStream{onClose: func() { user, method = c.Locals("user"), c.Method() }}, -1)
	require.NotPanics(t, done)
	require.Equal(t, "alice", user)
	require.Equal(t, MethodPost, method)
}

// Test_CopyCtx_Reclaim closes no Local either when a handler abandoned a context built of a copy, set a timeout
// response and scheduled its reclaim, as the timeout middleware does for a request: the reclaim of a request closes
// its Locals, and those of a copy are not the copy's to close.
func Test_CopyCtx_Reclaim(t *testing.T) {
	t.Parallel()
	lent, stored := new(copyCloser), new(copyCloser)
	k := copyOf(t, New(), func(c Ctx) { c.Locals("lent", lent) })
	require.Equal(t, int32(1), lent.closed.Load(), "the request closes its Local as it ends")

	c, done := k.Ctx()
	c.Locals("stored", stored)
	c.RequestCtx().TimeoutErrorWithResponse(&fasthttp.Response{})
	handlerDone := make(chan struct{})
	c.ScheduleReclaim(handlerDone, nil)
	done()
	close(handlerDone)
	require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, time.Millisecond, "the context was not reclaimed")
	require.Never(t, func() bool { return lent.closed.Load() != 1 || stored.closed.Load() != 0 }, 100*time.Millisecond, 5*time.Millisecond,
		"the reclaim of a context built of a copy closed a Local")
}

// Test_CopyCtx_Upload checks that the temp file of an upload a handler read on a context built of a copy is
// removed when the context is given back, also when what it was built on is not reset: with a Local under a key that
// cannot be found again, and when the context is reclaimed after a timeout response.
func Test_CopyCtx_Upload(t *testing.T) {
	t.Parallel()
	for name, finish := range map[string]func(t *testing.T, c Ctx, done func()){
		"given back": func(_ *testing.T, _ Ctx, done func()) { done() },
		"a handler that goes on": func(t *testing.T, c Ctx, done func()) {
			t.Helper()
			read := make(chan struct{})
			app := New()
			app.Use(func(w http.ResponseWriter, _ *http.Request) {
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // fails once done has closed the stream
				<-read
			})
			app.Handler()(c.RequestCtx())
			done()
			close(read)
		},
		"a Local that cannot be taken off": func(_ *testing.T, c Ctx, done func()) {
			c.RequestCtx().SetUserValue([]int{1}, "odd")
			done()
		},
		"reclaimed": func(t *testing.T, c Ctx, done func()) {
			t.Helper()
			c.RequestCtx().TimeoutErrorWithResponse(&fasthttp.Response{})
			handlerDone := make(chan struct{})
			c.ScheduleReclaim(handlerDone, nil)
			done()
			close(handlerDone)
			require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, time.Millisecond, "the context was not reclaimed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, done := copyOf(t, New(), nil).Ctx()
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			part, err := w.CreateFormFile("file", "upload.bin")
			require.NoError(t, err)
			_, err = part.Write(make([]byte, 64<<10))
			require.NoError(t, err)
			require.NoError(t, w.Close())
			c.Request().Header.SetContentType(w.FormDataContentType())
			c.Request().SetBodyStream(&body, body.Len()) // a streamed upload is kept in a temp file
			form, err := c.MultipartForm()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, form.RemoveAll()) })
			upload, err := form.File["file"][0].Open()
			require.NoError(t, err)
			file, ok := upload.(*os.File)
			require.True(t, ok, "the upload is not in a temp file")
			require.NoError(t, file.Close())
			// Stat does not keep the file open: Windows refuses to remove an open file.
			onDisk := func() bool {
				_, err := os.Stat(file.Name())
				return err == nil
			}
			require.True(t, onDisk())

			finish(t, c, done)
			require.Eventually(t, func() bool { return !onDisk() }, time.Second, 5*time.Millisecond, "the upload's temp file was left on disk")
		})
	}
}

// Test_CopyCtx_StringLocals pins that a string Local is copied: one read of the request points into memory that the
// next request on the connection overwrites, as the request ID and the key auth token do.
func Test_CopyCtx_StringLocals(t *testing.T) {
	t.Parallel()
	buf := []byte("request-a")
	k := copyOf(t, New(), func(c Ctx) {
		c.Locals("id", utils.UnsafeString(buf))
		c.Locals(utils.UnsafeString(buf), "under a key of the request")
	})
	copy(buf, "request-b")
	c, done := k.Ctx()
	defer done()
	require.Equal(t, "request-a", c.Locals("id"))
	require.Equal(t, "under a key of the request", c.Locals("request-a"))
}

// Test_CopyCtx_StoreInContext pins that the context keeps a string as it was stored, too.
func Test_CopyCtx_StoreInContext(t *testing.T) {
	t.Parallel()
	buf := []byte("request-a")
	k := copyOf(t, New(Config{PassLocalsToContext: true}), func(c Ctx) {
		StoreInContext(c, "id", utils.UnsafeString(buf))
	})
	copy(buf, "request-b")
	c, done := k.Ctx()
	defer done()
	require.Equal(t, "request-a", c.Context().Value("id"))
}

// Test_CopyCtx_ReceivedBlock pins that the copy has field lines of its own: the net/http adaptor writes those of the
// next request over the request's.
func Test_CopyCtx_ReceivedBlock(t *testing.T) {
	t.Parallel()
	block := []byte("X-Forwarded-For: 10.0.0.1\r\n")
	app := New()
	of := app.AcquireCtx(new(fasthttp.RequestCtx))
	defer app.ReleaseCtx(of)
	fieldname.SetReceived(of.Request(), &block)
	k := CopyCtx(of)
	defer k.Release()
	copy(block, "X-Forwarded-For: 10.0.0.2\r\n")
	c, done := k.Ctx()
	defer done()
	require.Equal(t, "X-Forwarded-For: 10.0.0.1\r\n", string(fieldname.Received(c.Request())))
}

// Test_CopyCtx_DomainParam keeps the domain params of the request after the next one wrote over the memory of its Host
// header, and checks the host again where the app serves the copy.
func Test_CopyCtx_DomainParam(t *testing.T) {
	t.Parallel()
	app := New()
	copies := make(chan *CtxCopy, 1)
	app.Domain(":tenant.example.com").Get("/", func(c Ctx) error {
		tenant := DomainParam(c, "tenant")
		if tenant == "alice" {
			copies <- CopyCtx(c)
		}
		return c.SendString(tenant)
	})
	fctx := new(fasthttp.RequestCtx)
	for _, host := range []string{"alice.example.com", "mallo.example.com"} {
		fctx.ResetUserValues()
		fctx.Request.Reset()
		fctx.Request.Header.SetHost(host)
		app.Handler()(fctx)
	}
	k := apptest.Recv(t, copies, time.Second, "the handler made no copy")
	defer k.Release()
	c, done := k.Ctx()
	defer done()
	require.Equal(t, "alice", DomainParam(c, "tenant"))

	c.Request().URI().SetHost("carol.example.com")
	app.Handler()(c.RequestCtx())
	require.Equal(t, "carol", string(c.Response().Body()))
}

// Test_CopyCtx_DoneTwice pins that a second call of the function Ctx returns gives nothing back: by then the pool
// may have handed its Ctx to a later call.
func Test_CopyCtx_DoneTwice(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), nil)
	_, done := k.Ctx()
	done()
	done()
	first, doneFirst := k.Ctx()
	defer doneFirst()
	second, doneSecond := k.Ctx()
	defer doneSecond()
	require.NotSame(t, first.RequestCtx(), second.RequestCtx())
}

// The bodies written to a copied Ctx go back to their pools with it, and do not wait with what the Ctx was built on.
func Test_CopyCtx_GivesBodyBuffersBack(t *testing.T) {
	t.Parallel()
	c, done := copyOf(t, New(), nil).Ctx()
	fctx := c.RequestCtx()
	fctx.Hijack(func(net.Conn) {}) // so that it is not pooled, where another test could be given it
	fctx.Request.SetBodyString("request")
	fctx.Response.SetBodyString("response")
	done()
	require.Nil(t, fctx.Request.Body(), "it keeps the buffer")
	require.Nil(t, fctx.Response.Body(), "it keeps the buffer")
}

// Test_CopyCtx_AbandonedStream closes the body stream of a context a handler abandoned as the context is given back,
// as the server does for a request: an sse stream, which abandons its context, learns only so that nobody reads it.
func Test_CopyCtx_AbandonedStream(t *testing.T) {
	t.Parallel()
	c, done := copyOf(t, New(), nil).Ctx()
	var closed int
	var user any
	c.RequestCtx().Response.SetBodyStream(&closeStream{onClose: func() { closed, user = closed+1, c.Locals("user") }}, -1)
	c.Abandon()
	done()
	require.Equal(t, 1, closed)
	require.Equal(t, "alice", user)
}

// Test_CopyCtx_ContentEncoding reads no body on a context built of a copy of a request whose body was encoded, rather
// than the error of decoding the body that was not copied, and still decodes one a handler gives the context.
func Test_CopyCtx_ContentEncoding(t *testing.T) {
	t.Parallel()
	for _, encoding := range []string{"gzip", "br", "unknown"} {
		t.Run(encoding, func(t *testing.T) {
			t.Parallel()
			k := copyOf(t, New(), func(c Ctx) { c.Request().Header.Set(HeaderContentEncoding, encoding) })
			c, done := k.Ctx()
			defer done()
			require.Equal(t, encoding, c.Get(HeaderContentEncoding))
			require.Empty(t, c.Body())
			require.Equal(t, StatusOK, c.Response().StatusCode())
			if encoding == "gzip" {
				c.Request().SetBody(fasthttp.AppendGzipBytes(nil, []byte("written")))
				require.Equal(t, "written", string(c.Body()))
			}
		})
	}
}

// Test_CopyCtx_RewrittenTarget keeps the path and the query a handler gave the request before it was copied, also for
// a target that begins with "//", which the Reset of a request reads anew from the request line.
func Test_CopyCtx_RewrittenTarget(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"/a/b?x=1", "//a/b?x=1", "//a/b?x=http://c"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			fctx := new(fasthttp.RequestCtx)
			fctx.Request.Header.SetHost("example.com")
			fctx.Request.Header.SetRequestURI(target)
			request := apptest.CtxFor(t, New(), fctx)
			request.Path("/rewritten")
			request.Request().URI().QueryArgs().Set("x", "2")
			k := CopyCtx(request)
			defer k.Release()
			c, done := k.Ctx()
			defer done()
			require.Equal(t, "/rewritten", c.Path())
			require.Equal(t, "2", c.Query("x"))
			require.Equal(t, "example.com", c.Host())
			require.Equal(t, target, c.OriginalURL())
		})
	}
}

// requestLocal is a Local that is of use to its request alone.
type requestLocal struct{}

func (requestLocal) CtxCopyOmits() bool { return true }

// Test_CopyCtx_RequestLocal leaves a Local that is its request's alone out of a copy, and keeps the others.
func Test_CopyCtx_RequestLocal(t *testing.T) {
	t.Parallel()
	k := copyOf(t, New(), func(c Ctx) { c.Locals("pooled", requestLocal{}) })
	c, done := k.Ctx()
	defer done()
	require.Nil(t, c.Locals("pooled"))
	require.Equal(t, "alice", c.Locals("user"))
}

// Test_CopyCtx_RequestLocal_Context leaves it out of the context as well, which still ends with that of the request.
func Test_CopyCtx_RequestLocal_Context(t *testing.T) {
	t.Parallel()
	for name, app := range map[string]*App{
		"default": New(Config{PassLocalsToContext: true}),
		"custom":  NewWithCustomCtx(func(app *App) CustomCtx { return &fieldCtx{DefaultCtx: *NewDefaultCtx(app)} }, Config{PassLocalsToContext: true}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cause := errors.New("the request is over")
			var end context.CancelCauseFunc
			k := copyOf(t, app, func(c Ctx) {
				StoreInContext(c, "pooled", requestLocal{})
				StoreInContext(c, "kept", "value")
				var ctx context.Context
				ctx, end = context.WithCancelCause(c.Context())
				c.SetContext(ctx)
				require.NotNil(t, c.Context().Value("pooled"))
			})
			c, done := k.Ctx()
			defer done()
			require.Nil(t, c.Context().Value("pooled"))
			require.Equal(t, "value", c.Context().Value("kept"))
			require.Equal(t, "trace", c.Context().Value(copyKey{}))
			derived, cancel := context.WithCancel(c.Context())
			defer cancel()
			end(cause)
			require.ErrorIs(t, context.Cause(derived), cause)
		})
	}
}

// Test_CtxCopy_ReleaseTwice does nothing with a copy that was released, which holds no app: it is in the pool, where
// putting it again would hand it out twice. The copy here never was, so that no other test can hold it.
func Test_CtxCopy_ReleaseTwice(t *testing.T) {
	t.Parallel()
	k := new(CtxCopy)
	k.header.SetMethod(MethodPost)
	k.Release()
	require.Equal(t, MethodPost, string(k.header.Method()), "the copy was given back")
}

// Test_CopyCtx_Domain_NoParams copies a request a domain without params served, whose Local of them is a nil pointer.
func Test_CopyCtx_Domain_NoParams(t *testing.T) {
	t.Parallel()
	app := New()
	copies := make(chan *CtxCopy, 1)
	app.Domain("api.example.com").Get("/", func(c Ctx) error {
		copies <- CopyCtx(c)
		return c.SendStatus(StatusOK)
	})
	apptest.Expect(t, app, apptest.Req(MethodGet, "/", apptest.WithHost("api.example.com")), StatusOK)
	k := apptest.Recv(t, copies, time.Second, "the handler made no copy")
	defer k.Release()
	c, done := k.Ctx()
	defer done()
	require.Empty(t, DomainParam(c, "tenant"))
}

// Test_CopyCtx_Domain_Declines leaves the answers of the domains that declined a request out of a copy, as those of the
// ones that matched.
func Test_CopyCtx_Domain_Declines(t *testing.T) {
	t.Parallel()
	declines := func(c Ctx) int {
		n := 0
		c.RequestCtx().VisitUserValuesAll(func(_, value any) {
			if _, ok := value.(declinedDomains); ok {
				n++
			}
		})
		return n
	}
	app := New()
	app.Domain("www.example.com").Get("/", func(c Ctx) error { return c.SendStatus(StatusAccepted) })
	app.Domain("api.example.com").Get("/", func(c Ctx) error {
		k := CopyCtx(c)
		defer k.Release()
		copied, done := k.Ctx()
		defer done()
		return c.JSON([]int{declines(c), declines(copied)})
	})
	apptest.ExpectBody(t, app, apptest.Req(MethodGet, "/", apptest.WithHost("api.example.com")), StatusOK, "[1,0]")
}
