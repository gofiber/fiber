// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// acquireReclaimTestCtx wires up a *DefaultCtx for reclaim tests without going
// through a full request lifecycle, so each test can drive ScheduleReclaim,
// signalReleased, and ReleaseCtx in isolation. The tests release the context
// themselves: when and whether it is released is what they exercise.
func acquireReclaimTestCtx(t *testing.T) (*App, *DefaultCtx) {
	t.Helper()
	app := New()
	raw := app.AcquireCtx(&fasthttp.RequestCtx{})
	dc, ok := raw.(*DefaultCtx)
	require.True(t, ok, "AcquireCtx must return *DefaultCtx in tests")
	return app, dc
}

// ctxExpectReclaimed requires that c is returned to the pool, observable as
// IsAbandoned flipping back to false, and that msg holds when it is.
func ctxExpectReclaimed(t *testing.T, c *DefaultCtx, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, 5*time.Millisecond, msg)
}

// TestDefaultCtx_ScheduleReclaim_HappyPath covers the dominant timed-out flow:
// after ScheduleReclaim is armed and both signals fire (handlerDone closes and
// the request handler releases the context), the context is returned to the
// pool, observable as IsAbandoned flipping back to false.
func TestDefaultCtx_ScheduleReclaim_HappyPath(t *testing.T) {
	t.Parallel()
	app, c := acquireReclaimTestCtx(t)

	c.timeouts = nil // as in a process that had no timeout.New when the request came in
	handlerDone := make(chan struct{})
	c.ScheduleReclaim(handlerDone, nil)
	require.True(t, c.IsAbandoned(), "ScheduleReclaim must Abandon the ctx internally")

	close(handlerDone)
	require.True(t, c.IsAbandoned(), "ctx must stay abandoned until ReleaseCtx fires")

	app.ReleaseCtx(c)
	ctxExpectReclaimed(t, c, "ctx must be reclaimed once both signals fire")
}

// In a process without timeout.New, ScheduleReclaim has the requests after it watched. Other tests here call timeout.New,
// so this one runs in a process of its own.
func TestDefaultCtx_ScheduleReclaim_WatchesTheNext(t *testing.T) {
	t.Parallel()
	const child = "FIBER_TEST_WITHOUT_TIMEOUTS"
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	require.Nil(t, wiretarget.WatchTimeouts(&fasthttp.RequestCtx{}, nil))
	_, c := acquireReclaimTestCtx(t)
	c.ScheduleReclaim(make(chan struct{}), nil)
	require.NotNil(t, wiretarget.WatchTimeouts(&fasthttp.RequestCtx{}, nil))
}

// An application that releases its timed-out contexts itself must not pool one a second time.
func TestDefaultCtx_ForceRelease_LeavesReclaimedCtx(t *testing.T) {
	t.Parallel()
	t.Run("reclaim armed", func(t *testing.T) {
		t.Parallel()
		app, c := acquireReclaimTestCtx(t)
		handlerDone := make(chan struct{})
		c.ScheduleReclaim(handlerDone, nil)
		c.ForceRelease()
		require.True(t, c.IsAbandoned())
		require.NotNil(t, c.fasthttp)

		close(handlerDone)
		app.ReleaseCtx(c)
		ctxExpectReclaimed(t, c, "the reclaim must still pool the ctx")
	})
	t.Run("not abandoned", func(t *testing.T) {
		t.Parallel()
		_, c := acquireReclaimTestCtx(t)
		c.route = &Route{}
		c.ForceRelease()
		require.NotNil(t, c.route)
		require.NotNil(t, c.fasthttp)
	})
}

// The request of an abandoned context may be over when it is released, and its RequestCtx serve the next one by then.
func TestDefaultCtx_ForceRelease_LeavesTheNextRequest(t *testing.T) {
	t.Parallel()
	app, c := acquireReclaimTestCtx(t)
	fctx := c.RequestCtx()
	c.SetContext(t.Context())
	c.Abandon()
	app.ReleaseCtx(c)

	next, cancel := context.WithCancel(t.Context())
	defer cancel()
	fctx.SetUserValue(userContextKey, next)
	c.ForceRelease()
	require.False(t, c.IsAbandoned())
	require.Same(t, next, fctx.UserValue(userContextKey))
}

// A ForceRelease that runs the moment ScheduleReclaim abandons the ctx must see the reclaim it arms.
func TestDefaultCtx_ForceRelease_DuringScheduleReclaim(t *testing.T) {
	t.Parallel()
	app := New()
	for range 2000 {
		c, ok := app.AcquireCtx(&fasthttp.RequestCtx{}).(*DefaultCtx)
		require.True(t, ok)
		handlerDone, armed := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(armed)
			c.ScheduleReclaim(handlerDone, nil)
		}()
		for !c.IsAbandoned() {
			runtime.Gosched()
		}
		c.ForceRelease()
		<-armed
		require.NotNil(t, c.fasthttp, "ForceRelease pooled a ctx the reclaim pools as well")
		close(handlerDone)
		app.ReleaseCtx(c)
	}
}

// TestDefaultCtx_ScheduleReclaim_ReleaseBeforeHandlerDone covers the reverse
// ordering: the context is released first, then handlerDone closes. The reclaim
// goroutine must still wait on handlerDone before pooling. Both release entry
// points fire the latch: ReleaseCtx, the public CustomCtx path, and the internal
// releaseDefaultCtx, which defaultRequestHandler's defer calls.
func TestDefaultCtx_ScheduleReclaim_ReleaseBeforeHandlerDone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		release func(app *App, c *DefaultCtx)
		name    string
	}{
		{name: "ReleaseCtx", release: func(app *App, c *DefaultCtx) { app.ReleaseCtx(c) }},
		{name: "releaseDefaultCtx", release: (*App).releaseDefaultCtx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, c := acquireReclaimTestCtx(t)

			handlerDone := make(chan struct{})
			c.ScheduleReclaim(handlerDone, nil)

			tc.release(app, c)
			require.True(t, c.IsAbandoned(), "an abandoned ctx must not be pooled until handlerDone closes")

			close(handlerDone)
			ctxExpectReclaimed(t, c, "the release must wire signalReleased into the latch")
		})
	}
}

// TestDefaultCtx_ScheduleReclaim_Nested arms one ctx twice, as nested timeout
// middlewares do, in every order relative to the release.
func TestDefaultCtx_ScheduleReclaim_Nested(t *testing.T) {
	t.Parallel()
	for _, order := range [][]string{
		{"outer", "inner", "release"},
		{"inner", "outer", "release"},
		{"outer", "release", "inner"},
	} {
		t.Run(strings.Join(order, "_"), func(t *testing.T) {
			t.Parallel()
			app, c := acquireReclaimTestCtx(t)

			var calls atomic.Int32
			cancel := func() { calls.Add(1) }
			outerDone, innerDone := make(chan struct{}), make(chan struct{})

			steps := map[string]func(){
				"outer":   func() { c.ScheduleReclaim(outerDone, cancel) },
				"inner":   func() { c.ScheduleReclaim(innerDone, cancel) },
				"release": func() { app.ReleaseCtx(c) },
			}
			for _, step := range order {
				steps[step]()
			}

			close(outerDone)
			require.Never(t, func() bool {
				return !c.IsAbandoned()
			}, 50*time.Millisecond, 5*time.Millisecond, "ctx must not be reclaimed while the inner handler is still running")

			close(innerDone)
			require.Eventually(t, func() bool {
				return !c.IsAbandoned() && calls.Load() == 2
			}, time.Second, 5*time.Millisecond, "ctx must be reclaimed once both goroutines have finished")
		})
	}
}

// TestDefaultCtx_ScheduleReclaim_Concurrent arms the ctx from the request
// goroutine and from the goroutine it abandons at the same time.
func TestDefaultCtx_ScheduleReclaim_Concurrent(t *testing.T) {
	t.Parallel()
	app, c := acquireReclaimTestCtx(t)

	outerDone, innerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outerDone)
		c.ScheduleReclaim(innerDone, nil)
	}()
	c.ScheduleReclaim(outerDone, nil)
	app.ReleaseCtx(c)

	<-outerDone
	require.Never(t, func() bool {
		return !c.IsAbandoned()
	}, 50*time.Millisecond, 5*time.Millisecond, "ctx must not be reclaimed while the inner handler is still running")

	close(innerDone)
	ctxExpectReclaimed(t, c, "ctx must be reclaimed once both goroutines have finished")
}

// A second call can come as soon as the first has made the latch. Its reclaimer must not finish without the first.
func TestDefaultCtx_ScheduleReclaim_DuringTheFirst(t *testing.T) {
	t.Parallel()
	app := New()
	handlerDone := make(chan struct{})
	close(handlerDone)
	for range 1000 {
		c, ok := app.AcquireCtx(&fasthttp.RequestCtx{}).(*DefaultCtx)
		require.True(t, ok)
		first := make(chan struct{})
		go func() {
			defer close(first)
			c.ScheduleReclaim(handlerDone, nil)
		}()
		for c.reclaim.Load() == nil {
			runtime.Gosched()
		}
		c.ScheduleReclaim(handlerDone, nil)
		app.ReleaseCtx(c)
		<-first
	}
}

// TestDefaultCtx_ScheduleReclaim_Cancel verifies the cancel hook fires exactly
// once when the handler goroutine finishes, and that a nil cancel does not block
// reclamation.
func TestDefaultCtx_ScheduleReclaim_Cancel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		nilCancel bool
	}{
		{name: "cancel invoked"},
		{name: "nil cancel", nilCancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, c := acquireReclaimTestCtx(t)

			var calls atomic.Int32
			cancel := func() { calls.Add(1) }
			if tc.nilCancel {
				cancel = nil
			}

			handlerDone := make(chan struct{})
			c.ScheduleReclaim(handlerDone, cancel)

			close(handlerDone)
			app.ReleaseCtx(c)

			require.Eventually(t, func() bool {
				return (tc.nilCancel || calls.Load() == 1) && !c.IsAbandoned()
			}, time.Second, 5*time.Millisecond, "cancel must fire once, if there is one, and ctx must be reclaimed")
		})
	}
}

// TestDefaultCtx_signalReleased_NoReclaim guards that calling signalReleased on
// a context that was never armed for reclamation is a safe no-op. This is the
// SSE-style path (Abandon without ScheduleReclaim) hit through ReleaseCtx.
func TestDefaultCtx_signalReleased_NoReclaim(t *testing.T) {
	t.Parallel()
	_, c := acquireReclaimTestCtx(t)
	require.NotPanics(t, func() { c.signalReleased() })
	require.NotPanics(t, func() { c.signalReleased() })
}

// TestDefaultCtx_signalReleased_Idempotent guards the sync.Once semantics: even
// if the request release path fires multiple times, the latch must close once.
func TestDefaultCtx_signalReleased_Idempotent(t *testing.T) {
	t.Parallel()
	_, c := acquireReclaimTestCtx(t)

	handlerDone := make(chan struct{})
	c.ScheduleReclaim(handlerDone, nil)

	require.NotPanics(t, func() {
		c.signalReleased()
		c.signalReleased()
		c.signalReleased()
	})

	close(handlerDone)
	ctxExpectReclaimed(t, c, "ctx must still be reclaimed exactly once")
}

// TestApp_releaseDefaultCtx_NotAbandonedPools verifies the non-abandoned branch
// in releaseDefaultCtx still pools the ctx through the normal path.
func TestApp_releaseDefaultCtx_NotAbandonedPools(t *testing.T) {
	t.Parallel()
	app, c := acquireReclaimTestCtx(t)

	require.False(t, c.IsAbandoned())
	require.NotPanics(t, func() { app.releaseDefaultCtx(c) })
}

type reclaimCloser struct {
	io.Reader
	closed  *atomic.Int32
	onClose func()
}

func (r reclaimCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	r.closed.Add(1)
	return nil
}

// fasthttp never resets a RequestCtx it answered with a timeout response, so the reclaim closes what the request
// left open, and only once the handler is done. Any other RequestCtx is fasthttp's to reset, and one a fasthttp
// handler gave up on as well is that handler's, which still runs on it.
func TestDefaultCtx_ScheduleReclaim_ClosesTimedOutRequest(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ timedOut, handlerGaveUp bool }{
		"timed out":           {timedOut: true},
		"not timed out":       {},
		"handler gave up too": {timedOut: true, handlerGaveUp: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, c := acquireReclaimTestCtx(t)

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
			// Stat does not keep the file open: Windows refuses to remove an open file, and require.Never can return
			// while its last check still runs.
			onDisk := func() bool {
				_, err := os.Stat(file.Name())
				return err == nil
			}
			require.True(t, onDisk())

			var closed atomic.Int32
			var cleared atomic.Bool
			fctx := c.RequestCtx()
			c.Locals("closer", reclaimCloser{closed: &closed})
			// Closed after "closer", which by then must be gone from the request: its Close may have pooled it.
			c.Locals("check", reclaimCloser{closed: &closed, onClose: func() { cleared.Store(fctx.UserValue("closer") == nil) }})
			// The body stream is closed before the ctx is pooled: its Close may still use the ctx, as sse's OnDiscard does.
			var bodyFirst atomic.Bool
			onBodyClose := func() { bodyFirst.Store(c.IsAbandoned()) }
			require.NoError(t, c.SendStream(reclaimCloser{Reader: strings.NewReader("body"), closed: &closed, onClose: onBodyClose}))
			if tc.timedOut {
				c.RequestCtx().TimeoutErrorWithResponse(&fasthttp.Response{})
			}
			untouched := func() bool { return closed.Load() == 0 && onDisk() }

			handlerDone := make(chan struct{})
			c.ScheduleReclaim(handlerDone, nil)
			if tc.handlerGaveUp {
				c.RequestCtx().TimeoutError("busy")
			}
			app.ReleaseCtx(c)
			require.Never(t, func() bool { return !untouched() }, 50*time.Millisecond, 5*time.Millisecond)

			close(handlerDone)
			if tc.handlerGaveUp {
				require.Never(t, func() bool { return !untouched() || !c.IsAbandoned() }, 50*time.Millisecond, 5*time.Millisecond)
				return
			}
			ctxExpectReclaimed(t, c, "ctx must be reclaimed")
			if !tc.timedOut {
				require.Never(t, func() bool { return !untouched() }, 50*time.Millisecond, 5*time.Millisecond)
				return
			}
			require.Eventually(t, func() bool { return closed.Load() == 3 && !onDisk() }, time.Second, 5*time.Millisecond)
			require.True(t, cleared.Load(), "a closed value was left in the request")
			require.True(t, bodyFirst.Load(), "the body stream was closed after the ctx went back to the pool")
		})
	}
}

// An application can still call ForceRelease for a request that timed out after the reclaim. That must not release a later request,
// so the ctx serves none.
func TestDefaultCtx_ForceRelease_AfterReclaim(t *testing.T) {
	t.Parallel()
	for name, newApp := range map[string]func(...Config) *App{"default": New, "custom ctx": ctxTestACustomApp} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			handlerDone := make(chan struct{})
			close(handlerDone)
			reclaimed := make(map[CustomCtx]bool)
			for range 20 {
				c := app.AcquireCtx(&fasthttp.RequestCtx{})
				c.ScheduleReclaim(handlerDone, nil)
				app.ReleaseCtx(c)
				require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, time.Millisecond)
				reclaimed[c] = true
			}
			for range 20 {
				c := app.AcquireCtx(&fasthttp.RequestCtx{})
				require.False(t, reclaimed[c])
			}
		})
	}
}

// Nothing else recovers a panic on the goroutine that closes what a timed-out request left open.
func TestDefaultCtx_ScheduleReclaim_ClosePanics(t *testing.T) {
	t.Parallel()
	app, c := acquireReclaimTestCtx(t)
	var closed atomic.Int32
	boom := func() { closed.Add(1); panic("boom") }
	require.NoError(t, c.SendStream(reclaimCloser{Reader: strings.NewReader("body"), closed: &closed, onClose: boom}))
	c.Locals("closer", reclaimCloser{closed: &closed, onClose: boom})
	c.RequestCtx().TimeoutErrorWithResponse(&fasthttp.Response{})
	handlerDone := make(chan struct{})
	close(handlerDone)
	c.ScheduleReclaim(handlerDone, nil)
	app.ReleaseCtx(c)
	ctxExpectReclaimed(t, c, "ctx must be reclaimed")
	require.Eventually(t, func() bool { return closed.Load() == 2 }, time.Second, 5*time.Millisecond)
}
