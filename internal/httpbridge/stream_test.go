package httpbridge

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// recorder is an httptest.ResponseRecorder that takes a write deadline.
type recorder struct{ *httptest.ResponseRecorder }

func (recorder) SetWriteDeadline(time.Time) error { return nil }

// end calls End, for which no timeout has answered.
func end(c *StreamConn, resp *fasthttp.Response) error {
	_, err := c.End(resp, func() bool { return true })
	return err
}

// beginStream begins a request over HTTP/2 on x, and returns what the response is written to.
func beginStream(t *testing.T, x *Exchange) *httptest.ResponseRecorder {
	t.Helper()
	conn, other := net.Pipe()
	t.Cleanup(func() { require.NoError(t, conn.Close()); require.NoError(t, other.Close()) })
	w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
	x.BeginStream(recorder{w}, r, conn, new(fasthttp.Server), nil)
	return w
}

// Test_Answer_ConnectionFields pins that the app adds no field about the connection to a response over HTTP/2, however it is
// spelled. Go's client drops them, but others take the response for malformed, and for "close" net/http ends the connection.
// net/http code in front can ask for that.
func Test_Answer_ConnectionFields(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]http.Header{
		"Fiber's server": {"Content-Length": {"0"}, "Content-Type": nil, "X-Other": {"close"}},
		"FiberApp":       {"Connection": {"close"}, "Content-Type": nil, "X-Other": {"close"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := new(Exchange)
			w := beginStream(t, x)
			if name == "FiberApp" {
				r := x.stream.request
				x = new(Exchange)
				x.Begin(w, r, new(fasthttp.Server))
				w.Header().Set("Connection", "close")
			}
			x.Ctx.Response.Header.DisableNormalizing()
			for _, name := range []string{"connection", "Keep-Alive", "keep-alive", "proxy-connection", "UPGRADE", "x-other"} {
				x.Ctx.Response.Header.Set(name, "close")
			}
			x.Answer()
			require.Equal(t, want, w.Header())
		})
	}
}

// Test_Answer_DeclaredLength pins that a body stream which ends before the length it declares ends the exchange, as one that
// fails does: a client may take the part for the whole (RFC 9113 Section 8.1.1). Of a longer one no more is sent.
func Test_Answer_DeclaredLength(t *testing.T) {
	t.Parallel()
	for name, declared := range map[string]int{"shorter": 6, "empty": 1, "longer": 3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x, body := new(Exchange), "hello"
			w := beginStream(t, x)
			if name == "empty" {
				body = ""
			}
			x.Ctx.Response.SetBodyStream(strings.NewReader(body), declared)
			if declared > len(body) {
				require.PanicsWithValue(t, http.ErrAbortHandler, x.Answer)
				return
			}
			x.Answer()
			require.Equal(t, "hel", w.Body.String())
		})
	}
}

// Test_Answer_CompressedStreamPanic pins that the panic of a body stream which fasthttp compresses, and therefore recovers,
// reaches the server as that of any other does, and with it the log.
func Test_Answer_CompressedStreamPanic(t *testing.T) {
	t.Parallel()
	x := new(Exchange)
	beginStream(t, x)
	x.Ctx.Request.Header.Set("Accept-Encoding", "gzip")
	fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) { ctx.SetBodyStream(io.LimitReader(nil, 1), -1) })(&x.Ctx)
	require.PanicsWithError(t, "panic while writing body stream: runtime error: invalid memory address or nil pointer dereference",
		x.Answer)
}

// panicOnClose is a body stream whose Close panics.
type panicOnClose struct{ io.Reader }

func (panicOnClose) Close() error { panic("close") }

// Test_Answer_ClosePanic pins that the panic of a stream's Close ends the exchange alone: a lock left behind would end the process.
func Test_Answer_ClosePanic(t *testing.T) {
	t.Parallel()
	x := new(Exchange)
	beginStream(t, x)
	x.Ctx.Response.SetBodyStream(panicOnClose{strings.NewReader("body")}, -1)
	require.PanicsWithValue(t, "close", x.Answer)
	x.conn.detach()
}

// Test_Answer_NoTrailers pins that a response that has no content by its status has no trailer fields (RFC 9110 Section 15.4.5).
func Test_Answer_NoTrailers(t *testing.T) {
	t.Parallel()
	x := new(Exchange)
	w := beginStream(t, x)
	x.Ctx.Response.SetStatusCode(fasthttp.StatusNotModified)
	require.NoError(t, x.Ctx.Response.Header.SetTrailer("X-Sum"))
	x.Ctx.Response.Header.Set("X-Sum", "1")
	x.Answer()
	require.Equal(t, http.Header{"Content-Type": nil, "Trailer": {"X-Sum"}}, w.Header())
}

// Test_Answer_TimeoutResponse pins that the timeout response is not written to as it is sent: a middleware behind the
// timeout, such as the logger, may be reading it.
func Test_Answer_TimeoutResponse(t *testing.T) {
	t.Parallel()
	x, resp := new(Exchange), new(fasthttp.Response)
	w := beginStream(t, x)
	resp.SetBodyString("timeout")
	x.Ctx.TimeoutErrorWithResponse(resp)
	kept := x.Ctx.LastTimeoutErrorResponse()
	before := kept.Header.String()
	var late sync.WaitGroup
	late.Go(func() { x.Ctx.Hijack(func(net.Conn) {}) }) // the handler still runs, which takes the race detector to tell
	x.Answer()
	late.Wait()
	require.Equal(t, "timeout", w.Body.String())
	require.Equal(t, before, kept.Header.String())
}

// Test_Answer_DateInFront pins that the Date which net/http code in front has set stays if the app has none of its own.
func Test_Answer_DateInFront(t *testing.T) {
	t.Parallel()
	x, w, r := new(Exchange), httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	w.Header().Set(fasthttp.HeaderDate, "in front")
	x.Begin(w, r, &fasthttp.Server{NoDefaultDate: true})
	x.Answer()
	require.Equal(t, "in front", w.Header().Get(fasthttp.HeaderDate))
}

// waitingReader tells that it is read, and ends once ends is closed.
type waitingReader struct{ isRead, ends chan struct{} }

func (r waitingReader) Read([]byte) (int, error) {
	r.isRead <- struct{}{}
	<-r.ends
	return 0, io.EOF
}

// Test_Answer_LateEnd pins that a handler that timed out can call End while its request ends: the client gets the timeout response,
// also if End was first, as its stream has sent nothing yet.
func Test_Answer_LateEnd(t *testing.T) {
	t.Parallel()
	for i := range 50 {
		x, ended := new(Exchange), make(chan error, 1)
		w := beginStream(t, x)
		late := x.stream
		body, resp := waitingReader{make(chan struct{}, 1), make(chan struct{})}, new(fasthttp.Response)
		resp.SetBodyStream(body, -1)
		x.Ctx.TimeoutErrorWithCode("timeout", fasthttp.StatusServiceUnavailable)
		go func() { ended <- end(late, resp) }()
		if i%2 == 0 { // otherwise either comes first
			apptest.Recv(t, body.isRead, 5*time.Second)
		}
		x.Answer()
		require.Equal(t, "timeout", w.Body.String())
		late.detach()
		close(body.ends)
		require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "End did not return"), net.ErrClosed)
	}
}

// stalled is a client that takes something only once goesOn is closed: until then a flush lasts, or until the write deadline has passed.
type stalled struct {
	recorder
	flushing, passed, goesOn chan struct{}
}

func (s stalled) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && time.Now().After(deadline) {
		close(s.passed)
	}
	return nil
}

func (s stalled) FlushError() error {
	select {
	case s.flushing <- struct{}{}:
	default:
	}
	select {
	case <-s.goesOn:
		return nil
	case <-s.passed:
		return os.ErrDeadlineExceeded
	}
}

// Test_Answer_EndToStalledClient pins what a timeout does if the client does not take what End has written: it breaks a body stream off,
// also an empty one, and waits for a response without one, which the handler has finished in time.
func Test_Answer_EndToStalledClient(t *testing.T) {
	t.Parallel()
	for name, stream := range map[string]io.Reader{"stream": strings.NewReader("small"), "empty stream": strings.NewReader(""), "no stream": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x, ended := new(Exchange), make(chan error, 1)
			w := stalled{recorder{beginStream(t, x)}, make(chan struct{}, 1), make(chan struct{}), make(chan struct{})}
			x.conn.writer = w
			resp := new(fasthttp.Response)
			resp.SetBodyString("small")
			if stream != nil {
				resp.SetBodyStream(stream, -1)
			}
			go func() { ended <- end(x.stream, resp) }()
			apptest.Recv(t, w.flushing, 5*time.Second)
			x.Ctx.TimeoutErrorWithCode("timeout", fasthttp.StatusServiceUnavailable)
			if stream != nil {
				require.PanicsWithValue(t, http.ErrAbortHandler, x.Answer)
				require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "End did not return"), net.ErrClosed)
			} else {
				time.AfterFunc(50*time.Millisecond, func() { close(w.goesOn) })
				x.Answer()
				require.NoError(t, apptest.Recv(t, ended, 5*time.Second, "End did not return"))
			}
			x.conn.detach()
		})
	}
}

// Test_StreamConn_Kept pins that a connection which is kept past its request, as by a handler that timed out, reaches
// neither the stream nor a later request.
func Test_StreamConn_Kept(t *testing.T) {
	t.Parallel()
	x := new(Exchange)
	beginStream(t, x)
	kept := x.stream
	require.Equal(t, kept.conn, kept.NetConn())
	require.NoError(t, kept.EarlyHints([][]byte{[]byte(" ")}), "there is no hint to send")

	x.Answer()
	require.ErrorIs(t, kept.EarlyHints([][]byte{[]byte("</a.css>")}), fasthttp.ErrTimeout)
	require.ErrorIs(t, end(kept, &x.Ctx.Response), net.ErrClosed)
	kept.detach()
	require.ErrorIs(t, kept.SetDeadline(time.Now()), net.ErrClosed)
	x.reset()

	beginStream(t, x)
	require.NoError(t, kept.Close())
	require.False(t, x.conn.isClosed, "the later request was dropped")
}

// Test_Answer_Interim pins that a response with an interim status ends the exchange over HTTP/2: the client would wait for
// a final one, and 101 is not allowed there (RFC 9113 Section 8.6). Over HTTP/1.0 there is none (RFC 9110 Section 15.2).
func Test_Answer_Interim(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		proto string
		ends  bool
	}{
		"Answer":           {proto: "HTTP/2.0"},
		"End":              {proto: "HTTP/2.0", ends: true},
		"Answer, HTTP/1.0": {proto: "HTTP/1.0"},
		"End, HTTP/1.0":    {proto: "HTTP/1.0", ends: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := new(Exchange)
			w, r := beginStream(t, x), x.stream.request
			x.Ctx.Response.SetStatusCode(fasthttp.StatusEarlyHints)
			r.Proto = tc.proto
			r.ProtoMajor, r.ProtoMinor, _ = http.ParseHTTPVersion(tc.proto)
			if tc.ends {
				require.ErrorIs(t, end(x.stream, &x.Ctx.Response), net.ErrClosed)
			}
			require.PanicsWithValue(t, http.ErrAbortHandler, x.Answer)
			require.Equal(t, http.StatusOK, w.Code, "it was sent")
		})
	}
}

// cutConn notes when its deadline is set, which ends every read and write on it, and whether the write of stream could end
// meanwhile.
type cutConn struct {
	net.Conn
	stream *StreamConn
	cut    chan bool
	busy   [2]time.Time // when another write begins and ends, for which this one waits
}

func (c *cutConn) Write(p []byte) (int, error) {
	if !time.Now().Before(c.busy[0]) {
		time.Sleep(time.Until(c.busy[1]))
	}
	return len(p), nil
}

func (c *cutConn) SetDeadline(time.Time) error {
	canEnd := c.stream.mutex.TryLock()
	if canEnd {
		c.stream.mutex.Unlock()
	}
	c.cut <- canEnd
	return nil
}

// notifier is the ResponseWriter of a stream that has ended once ended has a value.
type notifier struct {
	http.ResponseWriter
	ended chan bool
}

func (n notifier) CloseNotify() <-chan bool { return n.ended }

// Test_StreamConn_Cut pins that the connection, which the other requests of the client share, is cut off only if net/http
// could not end the stream within a second of the deadline of a write, or of the Close, and that the write cannot end as it
// is. That holds also for what net/http writes once the handler has returned, the last of it after it has ended the stream.
func Test_StreamConn_Cut(t *testing.T) {
	t.Parallel()
	expired := func(c *StreamConn) { require.NoError(t, c.SetWriteDeadline(time.Now())) }
	// The timer fires while another goroutine holds the mutex, which changes what the timer is for.
	late := func(next func() time.Time) func(*StreamConn) {
		return func(c *StreamConn) {
			expired(c)
			time.Sleep(stallTime / 2) // the first look
			c.mutex.Lock()
			time.Sleep(stallTime / 2)
			c.cutLater(next())
			c.mutex.Unlock()
		}
	}
	reset, cancel := context.WithCancel(t.Context())
	cancel()
	returned := func(endsAfter time.Duration) func(*StreamConn) {
		return func(c *StreamConn) {
			expired(c)
			c.writing.Unlock() // as at the end of Answer
			detached, _ := c.detach()
			w := notifier{ResponseWriter: detached, ended: make(chan bool, 1)}
			time.AfterFunc(endsAfter, func() { w.ended <- true })
			c.limitEnd(w)
		}
	}
	for name, tc := range map[string]struct {
		during func(c *StreamConn)
		busy   time.Duration
		isCut  bool
	}{
		"deadline":            {isCut: true, during: expired},
		"close":               {isCut: true, during: func(c *StreamConn) { _ = c.Close() }}, //nolint:errcheck // it returns none
		"deadline, done":      {during: func(c *StreamConn) { expired(c); c.pause() }},
		"close, done":         {during: func(c *StreamConn) { _ = c.Close(); c.pause() }}, //nolint:errcheck // it returns none
		"done at the time":    {during: late(func() time.Time { return time.Time{} })},
		"another at the time": {during: late(func() time.Time { return time.Now().Add(time.Hour) })},
		"deadline, reset":     {during: func(c *StreamConn) { c.request = c.request.WithContext(reset); expired(c) }},
		"begun after it": {during: func(c *StreamConn) {
			c.pause()
			require.NoError(t, c.SetWriteDeadline(time.Now().Add(-2*stallTime)))
			c.resume()
			time.Sleep(stallTime / 2)
			c.pause()
		}},
		"returned":            {during: returned(stallTime / 2)},
		"returned, not ended": {isCut: true, during: returned(5 * stallTime)},
		"returned, not sent":  {isCut: true, during: returned(0), busy: 5 * stallTime},
		"endless deadline":    {during: func(c *StreamConn) { require.NoError(t, c.SetWriteDeadline(time.Now().Add(math.MaxInt64))) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				x, cut := new(Exchange), make(chan bool, 1)
				beginStream(t, x)
				begins := time.Now().Add(time.Millisecond)
				x.stream.conn = &cutConn{Conn: x.stream.conn, stream: x.stream, cut: cut, busy: [2]time.Time{begins, begins.Add(tc.busy)}}
				x.stream.resume()
				tc.during(x.stream)
				time.Sleep(2 * stallTime)
				select {
				case canEnd := <-cut:
					require.True(t, tc.isCut, "the connection was cut off")
					require.False(t, canEnd, "the write can end before the connection is cut off")
				default:
					require.False(t, tc.isCut, "the connection was not cut off")
				}
				time.Sleep(5 * stallTime) // until every stream has ended
			})
		})
	}
}
