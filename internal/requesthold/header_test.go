package requesthold

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// steppedWriter stands in for fasthttpadaptor's writer, to stop a flush or a hijack where another goroutine meets it.
type steppedWriter struct {
	http.ResponseWriter
	header    http.Header
	onRead    func() // called by Header
	flush     func()
	hijack    func()
	hijackErr error
}

func (w *steppedWriter) Header() http.Header {
	if w.onRead != nil {
		w.onRead()
	}
	return w.header
}

func (w *steppedWriter) FlushError() error {
	w.flush()
	return nil
}

func (w *steppedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijack()
	return nil, nil, w.hijackErr
}

// steppedContext returns the context of a handler that writes to w and replaced the X-Front set in front of it.
func steppedContext(w *steppedWriter) (*Context, *fasthttp.ResponseHeader) {
	resp := &fasthttp.ResponseHeader{}
	resp.Set("X-Front", "a")
	w.header = http.Header{}
	hc := &Context{}
	hc.writer.ResponseWriter, hc.writer.ctx = w, new(fasthttp.RequestCtx)
	hc.writer.carried.carry(resp)
	hc.writer.Header().Set("X-Front", "b")
	return hc, resp
}

// Test_WatchedWriter_FlushMeetsHijack pins that a flush and a hijack at the same time do not overlap: once the
// connection is hijacked the server may reuse the RequestCtx, so a flush no longer changes the header of its response.
func Test_WatchedWriter_FlushMeetsHijack(t *testing.T) {
	t.Parallel()
	const wait = 10 * time.Second
	t.Run("the flush is first", func(t *testing.T) {
		t.Parallel()
		flushing, release := make(chan struct{}, 2), make(chan struct{})
		hijacking, done := make(chan struct{}), make(chan struct{})
		var isFlushed atomic.Bool
		hc, _ := steppedContext(&steppedWriter{
			flush: func() { flushing <- struct{}{}; <-release; isFlushed.Store(true) },
			hijack: func() {
				assert.True(t, isFlushed.Load(), "the connection was hijacked during the flush")
				close(hijacking)
			},
		})
		go hc.writer.Flush()
		apptest.Recv(t, flushing, wait, "the flush did not start")
		go func() {
			defer close(done)
			_, _, _ = hc.writer.Hijack() //nolint:errcheck // cannot fail here
		}()
		select {
		case <-hijacking:
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		apptest.Recv(t, done, wait, "the hijack did not return once the flush had")
	})
	t.Run("the hijack is first", func(t *testing.T) {
		t.Parallel()
		hijacking, release := make(chan struct{}), make(chan struct{})
		flushed, done := make(chan struct{}), make(chan struct{})
		hc, resp := steppedContext(&steppedWriter{
			flush:  func() {},
			hijack: func() { close(hijacking); <-release },
		})
		go func() {
			defer close(done)
			_, _, _ = hc.writer.Hijack() //nolint:errcheck // cannot fail here
		}()
		apptest.Recv(t, hijacking, wait, "the hijack did not start")
		go func() {
			defer close(flushed)
			hc.writer.Flush()
		}()
		select {
		case <-flushed:
			t.Error("the flush did not wait for the hijack")
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		apptest.Recv(t, done, wait, "the hijack did not return")
		apptest.Recv(t, flushed, wait, "the flush did not return once the hijack had")
		require.Equal(t, "a", string(resp.Peek("X-Front")))
	})
}

// Test_WatchedWriter_HijackIsNotedAhead pins that a hijack is noted before fasthttpadaptor lets the adaptor return, which it does from
// within, as that ends the context of a handler that did not take the connection over. One that fails is not noted.
func Test_WatchedWriter_HijackIsNotedAhead(t *testing.T) {
	t.Parallel()
	for _, want := range []error{nil, http.ErrHandlerTimeout} {
		w := &steppedWriter{hijackErr: want}
		hc, _ := steppedContext(w)
		w.hijack = func() { require.True(t, hc.writer.tookOver()) }
		_, _, err := hc.writer.Hijack()
		require.Equal(t, want, err)
		require.Equal(t, want == nil, hc.writer.tookOver())
	}
}

// Test_WatchedWriter_FlushMeetsPanic pins that a flush under way as the handler panics is not handed to
// fasthttpadaptor after the panic was, where it would wait forever, with and without a header set in front.
func Test_WatchedWriter_FlushMeetsPanic(t *testing.T) {
	t.Parallel()
	for _, front := range []bool{false, true} {
		w := &steppedWriter{flush: func() { t.Error("flushed after the panic") }}
		hc, resp := steppedContext(w)
		if !front {
			hc.writer.carried = carriedHeader{}
		}
		w.onRead = func() { // Flush reads the header on its way
			w.onRead = nil
			require.Panics(t, func() { hc.recordPanic(errors.New("boom")) })
		}
		hc.writer.Flush()
		require.Nil(t, w.onRead)
		require.Equal(t, "a", string(resp.Peek("X-Front")))
	}
}

// Test_WatchedWriter_FlushWaitsForTheAnswer pins that the first flush does not return before it is known that the
// response has no body: what the handler writes next would be dropped without an error.
func Test_WatchedWriter_FlushWaitsForTheAnswer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		hc, _ := steppedContext(&steppedWriter{ResponseWriter: httptest.NewRecorder(), flush: func() {}})
		hc.writer.answered.Add(1)
		var err error
		go func() {
			assert.NoError(t, hc.writer.FlushError())
			_, err = hc.writer.Write([]byte("k"))
		}()
		synctest.Wait() // the flush is waiting, or the write is done if it does not
		hc.writer.bodiless.Store(true)
		hc.writer.answered.Done()
		synctest.Wait()
		require.ErrorIs(t, err, http.ErrBodyNotAllowed)
	})
}

// Test_CarriedHeader_Owned pins that what the handler was given is its own: Add does not write into the next field, and
// the header it kept stays as it was once the response serves another request.
func Test_CarriedHeader_Owned(t *testing.T) {
	t.Parallel()
	resp := &fasthttp.ResponseHeader{}
	resp.Set("X-First", "a")
	resp.Set("X-Empty", "")
	resp.Set("X-Next", "b")
	var h carriedHeader
	h.carry(resp)
	h.own.Add("X-First", "c")
	resp.Reset()
	for _, name := range []string{"Y-First", "Y-Empty", "Y-Next"} {
		resp.Set(name, "z")
	}
	require.Equal(t, http.Header{"X-First": {"a", "c"}, "X-Empty": {""}, "X-Next": {"b"}}, h.own)
}

// Test_CarriedHeader_ReturnMeetsFlush pins that a field set after the response started, such as a trailer, is handed on
// before the return lets a goroutine's flush go on: fasthttpadaptor reads the header for that flush, and a write to it
// then ends the process.
func Test_CarriedHeader_ReturnMeetsFlush(t *testing.T) {
	t.Parallel()
	w := &steppedWriter{flush: func() {}}
	hc, _ := steppedContext(w)
	hc.writer.carried.started(w.header)
	hc.writer.Header().Set(http.TrailerPrefix+"X-Sum", "1")
	require.True(t, hc.writer.carried.settle(w.header, nil))
	require.Equal(t, http.Header{"X-Front": {"b"}, http.TrailerPrefix + "X-Sum": {"1"}}, w.header)
}

// Test_CarriedHeader_FlushMeetsTrailers pins that a flush by a goroutine does not read the fields the handler sets after
// the response started, such as its trailers, which it may be setting at that moment: the return hands them on.
func Test_CarriedHeader_FlushMeetsTrailers(t *testing.T) {
	t.Parallel()
	w := &steppedWriter{flush: func() {}}
	hc, _ := steppedContext(w)
	hc.writer.carried.started(w.header)
	hc.writer.Header().Set(http.TrailerPrefix+"X-Sum", "1")
	hc.writer.carried.settle(w.header, w)
	require.Equal(t, http.Header{"X-Front": {"b"}}, w.header)
	hc.writer.carried.returned(w.header)
	require.Equal(t, http.Header{"X-Front": {"b"}, http.TrailerPrefix + "X-Sum": {"1"}}, w.header)
}

// Test_DeclaredLength_NoAllocations pins that a response which declares no length, as most do, costs nothing here. It runs
// alone, as testing.AllocsPerRun requires.
func Test_DeclaredLength_NoAllocations(t *testing.T) {
	header := http.Header{"Content-Type": {"text/plain"}}
	require.Zero(t, testing.AllocsPerRun(100, func() { declaredLength(header) }))
}
