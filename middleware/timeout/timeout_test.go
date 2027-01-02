package timeout

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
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

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/encryptcookie"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
)

var (
	// Custom error that we treat like a timeout when returned by the handler.
	errCustomTimeout = errors.New("custom timeout error")

	// Some unrelated error that should NOT trigger a request timeout.
	errUnrelated = errors.New("unmatched error")
)

// sleepWithContext simulates a task that takes `d` time, but returns `te` if the context is canceled.
func sleepWithContext(ctx context.Context, d time.Duration, te error) error {
	timer := time.NewTimer(d)
	defer timer.Stop() // Clean up the timer

	select {
	case <-ctx.Done():
		return te
	case <-timer.C:
		return nil
	}
}

// sleepHandler returns a handler that works for d, gives up with context.DeadlineExceeded when the
// request's context ends first, and otherwise answers with body.
func sleepHandler(d time.Duration, body string) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := sleepWithContext(c.Context(), d, context.DeadlineExceeded); err != nil {
			return err
		}
		return c.SendString(body)
	}
}

// timedGet sends GET path through app, requires the 503 of a timed-out request
// and returns how long the app took to answer.
func timedGet(t *testing.T, app *fiber.App, path string) time.Duration {
	t.Helper()
	start := time.Now()
	resp := apptest.Do(t, app, path)
	elapsed := time.Since(start)
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode, "Expected 503 Service Unavailable")
	return elapsed
}

// releaseAndAwaitReclaim closes release, which the handler that holds the abandoned ctx c waits on, and requires
// the ctx to be reclaimed once the handler is done: IsAbandoned flips back, which only the reclaim does.
func releaseAndAwaitReclaim(t *testing.T, c fiber.Ctx, release chan struct{}, msg string) {
	t.Helper()
	close(release)
	require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, 5*time.Millisecond, msg)
}

// TestTimeout_Statuses tests the status a handler behind the middleware is
// answered with when it completes within the allotted timeout, fails with an
// error or a panic, or has no deadline to exceed.
func TestTimeout_Statuses(t *testing.T) {
	t.Parallel()
	sleepThenOK := func(c fiber.Ctx) error {
		time.Sleep(50 * time.Millisecond)
		return c.SendString("No timeout used")
	}
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		body    string   // checked when set
		cfg     []Config // the arguments of New after the handler
		want    int
	}{
		{
			// The handler sleeps for 10ms, well under the 50ms limit.
			name:    "completes within the timeout",
			handler: sleepHandler(10*time.Millisecond, "OK"),
			cfg:     []Config{{Timeout: 50 * time.Millisecond}},
			want:    fiber.StatusOK,
		},
		{
			// Returning a user-defined error is also treated as a timeout.
			name: "custom timeout error",
			handler: func(c fiber.Ctx) error {
				// Sleep might time out, or might return early. If the context is canceled,
				// we treat errCustomTimeout as a 'timeout-like' condition.
				if err := sleepWithContext(c.Context(), 200*time.Millisecond, errCustomTimeout); err != nil {
					return fmt.Errorf("wrapped: %w", err)
				}
				return c.SendString("Should never get here")
			},
			cfg:  []Config{{Timeout: 50 * time.Millisecond, Errors: []error{errCustomTimeout}}},
			want: fiber.StatusServiceUnavailable,
		},
		{
			// An error that is neither a deadline exceeded nor a custom 'timeout'
			// error is propagated as a regular 500 (internal server error).
			name:    "unmatched error",
			handler: func(_ fiber.Ctx) error { return errUnrelated },
			cfg:     []Config{{Timeout: 100 * time.Millisecond, Errors: []error{errCustomTimeout}}},
			want:    fiber.StatusInternalServerError,
		},
		{
			// The edge case where the timeout is zero, here by leaving the Config out.
			// Usually this means the request can never exceed a 'deadline' – effectively no timeout.
			name:    "zero duration",
			handler: sleepThenOK,
			want:    fiber.StatusOK,
		},
		{
			// Negative timeout values fall back to zero.
			name:    "negative duration",
			handler: sleepThenOK,
			cfg:     []Config{{Timeout: -100 * time.Millisecond}},
			want:    fiber.StatusOK,
		},
		{
			// A panic in the handler results in 500 Internal Server Error.
			name:    "panic in the handler",
			handler: func(_ fiber.Ctx) error { panic("test panic") },
			cfg:     []Config{{Timeout: 100 * time.Millisecond}},
			want:    fiber.StatusInternalServerError,
		},
		{
			// When the handler returns a timeout error and no OnTimeout is configured,
			// invokeOnTimeout falls back to fiber.ErrServiceUnavailable. The handler
			// returns immediately so the result is processed via the handler-returned
			// branch deterministically.
			name:    "deadline error without OnTimeout",
			handler: func(_ fiber.Ctx) error { return context.DeadlineExceeded },
			cfg:     []Config{{Timeout: time.Second}},
			want:    fiber.StatusServiceUnavailable,
		},
		{
			// An OnTimeout that neither writes a response nor returns an error
			// leaves the default 503, as it does once the deadline has passed.
			name:    "deadline error with an OnTimeout that writes nothing",
			handler: func(_ fiber.Ctx) error { return context.DeadlineExceeded },
			cfg:     []Config{{Timeout: time.Second, OnTimeout: func(_ fiber.Ctx) error { return nil }}},
			want:    fiber.StatusServiceUnavailable,
		},
		{
			// A response OnTimeout wrote is kept.
			name:    "deadline error with an OnTimeout that writes the response",
			handler: func(_ fiber.Ctx) error { return context.DeadlineExceeded },
			cfg: []Config{{Timeout: time.Second, OnTimeout: func(c fiber.Ctx) error {
				return c.Status(fiber.StatusGatewayTimeout).SendString("upstream timed out")
			}}},
			want: fiber.StatusGatewayTimeout,
			body: "upstream timed out",
		},
		{
			// What the handler wrote before it returned the error is not the timeout response.
			name: "deadline error after a partial response, with an OnTimeout that writes nothing",
			handler: func(c fiber.Ctx) error {
				if err := c.Status(fiber.StatusAccepted).SendString("partial"); err != nil {
					return err
				}
				return context.DeadlineExceeded
			},
			cfg:  []Config{{Timeout: time.Second, OnTimeout: func(_ fiber.Ctx) error { return nil }}},
			want: fiber.StatusServiceUnavailable,
			body: fiber.ErrServiceUnavailable.Message,
		},
		{
			// A body stream OnTimeout set is a written response too.
			name:    "deadline error with an OnTimeout that streams the response",
			handler: func(_ fiber.Ctx) error { return context.DeadlineExceeded },
			cfg: []Config{{Timeout: time.Second, OnTimeout: func(c fiber.Ctx) error {
				return c.SendStream(strings.NewReader("upstream timed out"))
			}}},
			want: fiber.StatusOK,
			body: "upstream timed out",
		},
		{
			// The Next function skips the middleware.
			name: "Next skips the middleware",
			handler: func(c fiber.Ctx) error {
				time.Sleep(100 * time.Millisecond)
				return c.SendString("OK")
			},
			cfg:  []Config{{Timeout: 10 * time.Millisecond, Next: func(_ fiber.Ctx) bool { return true }}},
			want: fiber.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", New(tc.handler, tc.cfg...))
			if tc.body != "" {
				apptest.ExpectBody(t, app, "/", tc.want, tc.body)
				return
			}
			apptest.Expect(t, app, "/", tc.want)
		})
	}
}

// TestTimeout_ReturnsEarlyOnCancel verifies that a handler listening for the
// context's cancelation returns when the timeout fires, well before its own work
// would have finished. The handler's work time and the bound are spread far
// apart on purpose: a tight bound measures runner load, not early return.
func TestTimeout_ReturnsEarlyOnCancel(t *testing.T) {
	t.Parallel()
	const handlerSleep = 2 * time.Second
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		timeout time.Duration
		bound   time.Duration
	}{
		{
			name:    "sleep with context",
			handler: sleepHandler(handlerSleep, "Should never get here"),
			timeout: 50 * time.Millisecond, bound: handlerSleep / 2,
		},
		{
			// Would take 500ms but checks the context every 10ms.
			name: "context polling loop",
			handler: func(c fiber.Ctx) error {
				for range 50 {
					select {
					case <-c.Context().Done():
						return c.Context().Err()
					case <-time.After(10 * time.Millisecond):
					}
				}
				return c.SendString("completed")
			},
			timeout: 30 * time.Millisecond, bound: 100 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", New(tc.handler, Config{Timeout: tc.timeout}))
			require.Less(t, timedGet(t, app, "/"), tc.bound, "handler should return early on context cancelation")
		})
	}
}

// TestTimeout_DefaultStatus pins the default 503 (RFC 9110 §15.6.4): 408 would
// invite a retry while the timed-out handler may still be running.
func TestTimeout_DefaultStatus(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	var sideEffects atomic.Int32
	app.Post("/charge", New(func(c fiber.Ctx) error {
		// Work that ignores the context, so it finishes after the response went out.
		time.Sleep(150 * time.Millisecond)
		sideEffects.Add(1)
		return c.SendString("charged")
	}, Config{Timeout: 20 * time.Millisecond}))

	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/charge"), fiber.StatusServiceUnavailable)
	require.NotEqual(t, fiber.StatusRequestTimeout, resp.StatusCode)

	require.Equal(t, fiber.ErrServiceUnavailable.Message, apptest.Body(t, resp))

	// The premise: the timed-out handler runs to completion after the response.
	require.Zero(t, sideEffects.Load())
	require.Eventually(t, func() bool { return sideEffects.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
}

// TestTimeout_OnTimeoutChoosesStatus shows how to keep or choose another
// status: return the error from OnTimeout. The error shapes the response, body
// included.
func TestTimeout_OnTimeoutChoosesStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		want *fiber.Error
		name string
	}{
		{name: "request timeout", want: fiber.ErrRequestTimeout},
		{name: "gateway timeout", want: fiber.ErrGatewayTimeout},
		{name: "custom message", want: fiber.NewError(fiber.StatusGatewayTimeout, "upstream too slow")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()

			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			app.Get("/slow", New(func(c fiber.Ctx) error {
				<-c.Context().Done()
				<-release
				return nil
			}, Config{Timeout: 20 * time.Millisecond, OnTimeout: func(_ fiber.Ctx) error { return tc.want }}))

			resp := apptest.Expect(t, app, "/slow", tc.want.Code)
			require.Equal(t, tc.want.Message, apptest.Body(t, resp))
		})
	}
}

// TestTimeout_ContextPropagation verifies that the timeout context is properly
// passed to the handler so it can detect cancelation (Issue #3671).
func TestTimeout_ContextPropagation(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	errCh := make(chan error, 1)

	app.Get("/context-aware", New(func(c fiber.Ctx) error {
		timer := time.NewTimer(500 * time.Millisecond)
		defer timer.Stop()

		select {
		case <-timer.C:
			errCh <- nil
			return c.SendString("completed")

		case <-c.Context().Done():
			errCh <- c.Context().Err()
			return c.Context().Err()
		}
	}, Config{Timeout: 50 * time.Millisecond}))

	apptest.Expect(t, app, "/context-aware", fiber.StatusServiceUnavailable)

	handlerErr := apptest.Recv(t, errCh, time.Second, "timed out waiting for handler to report context state")
	require.ErrorIs(t, handlerErr, context.DeadlineExceeded, "handler should report DeadlineExceeded")
}

// TestTimeout_DefaultResponseClearsBufferedBody verifies that the default timeout
// response does not disclose data buffered by a handler that timed out before
// completing successfully.
func TestTimeout_DefaultResponseClearsBufferedBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	app.Get("/partial", New(func(c fiber.Ctx) error {
		require.NoError(t, c.SendString("LEAKED-PARTIAL-SECRET"))
		<-c.Context().Done()
		return c.Context().Err()
	}, Config{Timeout: 20 * time.Millisecond}))

	apptest.ExpectBody(t, app, "/partial", fiber.StatusServiceUnavailable, fiber.ErrServiceUnavailable.Message)
}

func TestTimeout_CustomHandler(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var called atomic.Int32

	app.Get("/custom-handler", New(sleepHandler(100*time.Millisecond, "should not reach"), Config{
		Timeout: 20 * time.Millisecond,
		OnTimeout: func(c fiber.Ctx) error {
			called.Add(1)
			return c.Status(408).JSON(fiber.Map{"error": "timeout"})
		},
	}))

	resp := apptest.Expect(t, app, "/custom-handler", fiber.StatusRequestTimeout)
	require.Equal(t, int32(1), called.Load())

	body := apptest.Body(t, resp)
	require.JSONEq(t, `{"error":"timeout"}`, body)
}

// TestTimeout_OnTimeoutResponse exercises the timeout path (tCtx.Done()) with
// a custom OnTimeout handler. The handler blocks past the deadline so the
// middleware takes the timeout branch rather than the handler-returned branch.
func TestTimeout_OnTimeoutResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		written    string // what OnTimeout writes, "" for nothing
		want       string
	}{
		// OnTimeout shapes the response body.
		{"writes response", "/on-timeout-body", "custom timeout body", "custom timeout body"},
		// OnTimeout leaves the response untouched (still default 200/empty), so the
		// middleware falls back to writing the default 503 timeout response.
		{"empty response", "/on-timeout-empty", "", fiber.ErrServiceUnavailable.Message},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()

			var called atomic.Int32
			app.Get(tc.path, New(func(c fiber.Ctx) error {
				// Wait until the deadline fires, then linger so the middleware has
				// already selected the timeout case before we return.
				<-c.Context().Done()
				time.Sleep(40 * time.Millisecond)
				return nil
			}, Config{
				Timeout: 20 * time.Millisecond,
				OnTimeout: func(c fiber.Ctx) error {
					called.Add(1)
					if tc.written == "" {
						return nil // Intentionally do not write any response.
					}
					return c.Status(fiber.StatusServiceUnavailable).SendString(tc.written)
				},
			}))

			resp := apptest.Expect(t, app, tc.path, fiber.StatusServiceUnavailable)
			require.Equal(t, int32(1), called.Load())
			require.Equal(t, tc.want, apptest.Body(t, resp))
		})
	}
}

func TestIsTimeoutError(t *testing.T) {
	t.Parallel()
	customErr := errors.New("custom timeout")
	for _, tc := range []struct {
		err    error
		name   string
		custom []error
		want   bool
	}{
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "wrapped deadline exceeded", err: fmt.Errorf("wrap: %w", context.DeadlineExceeded), want: true},
		{name: "custom error", err: customErr, custom: []error{customErr}, want: true},
		{name: "wrapped custom error", err: fmt.Errorf("wrap: %w", customErr), custom: []error{customErr}, want: true},
		{name: "unrelated error", err: errUnrelated, custom: []error{customErr}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isTimeoutError(tc.err, tc.custom))
		})
	}
}

// TestIsTimeoutError_WithOnTimeout verifies that custom OnTimeout is called for custom errors.
func TestIsTimeoutError_WithOnTimeout(t *testing.T) {
	t.Parallel()
	ctx := apptest.Ctx(t, fiber.New())

	called := false
	cfg := Config{
		Timeout: 100 * time.Millisecond,
		Errors:  []error{errCustomTimeout},
		OnTimeout: func(_ fiber.Ctx) error {
			called = true
			return errors.New("handled")
		},
	}

	handler := New(func(_ fiber.Ctx) error { return fmt.Errorf("wrap: %w", errCustomTimeout) }, cfg)
	require.EqualError(t, handler(ctx), "handled")
	require.True(t, called)
}

// TestTimeout_ImmediateReturn verifies that the middleware returns immediately on timeout
// without waiting for the handler to finish (using Abandon mechanism).
func TestTimeout_ImmediateReturn(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	handlerStarted := make(chan struct{})
	handlerDone := make(chan struct{})

	app.Get("/immediate", New(func(_ fiber.Ctx) error {
		close(handlerStarted)
		// Handler takes 500ms but middleware should return after 20ms
		time.Sleep(500 * time.Millisecond)
		close(handlerDone)
		return nil
	}, Config{Timeout: 20 * time.Millisecond}))

	// Middleware should return immediately after timeout, not wait 500ms
	elapsed := timedGet(t, app, "/immediate")
	require.Less(t, elapsed, 100*time.Millisecond, "middleware should return immediately on timeout")

	// Wait for handler to verify it was abandoned properly
	<-handlerStarted
	select {
	case <-handlerDone:
		// Handler finished - cleanup goroutine should have released context
	case <-time.After(1 * time.Second):
		t.Log("Handler still running (expected for abandoned context)")
	}
}

func TestTimeout_PanicAfterTimeout(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	panicDone := make(chan struct{})
	app.Get("/panic-after-timeout", New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		defer close(panicDone)
		panic("panic after timeout")
	}, Config{Timeout: 20 * time.Millisecond}))

	// With immediate return, we get 503 (not 500) because panic happens after middleware returned
	apptest.Expect(t, app, "/panic-after-timeout", fiber.StatusServiceUnavailable)

	// Wait for panic to occur and be handled by cleanup goroutine
	apptest.Recv(t, panicDone, 200*time.Millisecond, "panic did not occur")
}

// TestTimeout_ContextCleanup verifies that the context is properly released
// after the handler finishes (even after timeout).
func TestTimeout_ContextCleanup(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	handlerDone := make(chan struct{})
	app.Get("/cleanup", New(func(c fiber.Ctx) error {
		defer close(handlerDone)
		<-c.Context().Done()
		// Small delay to simulate cleanup
		time.Sleep(50 * time.Millisecond)
		return nil
	}, Config{Timeout: 20 * time.Millisecond}))

	apptest.Expect(t, app, "/cleanup", fiber.StatusServiceUnavailable)

	// Wait for handler to finish - cleanup goroutine should release context
	apptest.Recv(t, handlerDone, 200*time.Millisecond, "handler did not finish")
	// Give cleanup goroutine time to run
	time.Sleep(20 * time.Millisecond)
}

func TestTimeout_AbandonMechanism(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	ctx := app.AcquireCtx(&fasthttp.RequestCtx{})
	t.Cleanup(ctx.ForceRelease)

	require.False(t, ctx.IsAbandoned())
	ctx.Abandon()
	require.True(t, ctx.IsAbandoned())

	// ReleaseCtx should be a no-op when abandoned: this guards the SSE-style use
	// of Abandon(), where a context never armed for reclamation stays out of the pool.
	app.ReleaseCtx(ctx)
	require.True(t, ctx.IsAbandoned(), "ReleaseCtx should not release abandoned context")

	// Note: We intentionally do NOT test ForceRelease here.
	// In the timeout middleware, abandoned contexts are NOT released back to the pool
	// to avoid race conditions with requestHandler. This is the same approach
	// fasthttp uses for timed-out RequestCtx objects.
}

// TestTimeout_AbandonedCtxReclaimed verifies the fix for #4359: a timed-out
// request's context is NOT reclaimed while its handler is still running, and IS
// returned to the pool once the handler finishes or panics (proven by
// IsAbandoned flipping back to false, which only ForceRelease does).
func TestTimeout_AbandonedCtxReclaimed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		panics bool
	}{
		{name: "handler returns"},
		{name: "panic after timeout", panics: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()

			ctxCh := make(chan fiber.Ctx, 1)
			release := make(chan struct{})
			app.Get("/reclaim", New(func(c fiber.Ctx) error {
				ctxCh <- c
				// Keep "running" past the timeout until the test releases us, simulating
				// a slow upstream.
				<-release
				if tc.panics {
					panic("panic after timeout")
				}
				return nil
			}, Config{Timeout: 20 * time.Millisecond}))

			apptest.Expect(t, app, "/reclaim", fiber.StatusServiceUnavailable)

			c := apptest.Recv(t, ctxCh, time.Second, "handler did not start")

			// Handler is still running -> the abandoned context must NOT be reclaimed yet.
			require.True(t, c.IsAbandoned(), "context reclaimed while handler still running")
			time.Sleep(30 * time.Millisecond)
			require.True(t, c.IsAbandoned(), "context reclaimed while handler still running")

			// Let the handler finish; the context must now be reclaimed (pooled).
			releaseAndAwaitReclaim(t, c, release, "abandoned context was not reclaimed after the handler finished")
		})
	}
}

// fasthttp never resets the request of a timed-out handler, so the reclaim closes what that request holds.
func Test_Timeout_ClosesWhatTheTimedOutRequestLeftOpen(t *testing.T) {
	t.Parallel()
	for name, app := range map[string]*fiber.App{"default": fiber.New(), "custom": newCustomCtxApp()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var localClosed atomic.Bool
			ctxCh := make(chan fiber.Ctx, 1)
			release, writerDone := make(chan struct{}), make(chan struct{})
			app.Get("/", New(func(c fiber.Ctx) error {
				ctxCh <- c
				c.Locals("resource", apptest.Closer(func() { localClosed.Store(true) }))
				<-release
				return c.SendStreamWriter(func(w *bufio.Writer) {
					defer close(writerDone)
					for {
						if _, err := w.WriteString("chunk"); err != nil || w.Flush() != nil {
							return
						}
					}
				})
			}, Config{Timeout: 20 * time.Millisecond}))

			apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
			c := apptest.Recv(t, ctxCh, time.Second)
			require.Never(t, localClosed.Load, 50*time.Millisecond, 5*time.Millisecond, "closed while the handler still runs")
			releaseAndAwaitReclaim(t, c, release, "the context was not reclaimed")
			apptest.Recv(t, writerDone, 5*time.Second, "the stream writer was left blocked")
			require.Eventually(t, localClosed.Load, time.Second, 5*time.Millisecond, "the Locals value was not closed")
		})
	}
}

// An app that a handler calls on its request shares that request with the app in front, each with a context of its own.
// What the request holds is closed once, when no handler of either app runs any more, and only then do the contexts of
// the handlers that were given up on go back to their pools.
func Test_Timeout_CalledApp_ClosesTheRequestOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		front       time.Duration // the timeout of the app in front, 0 for none
		calledFirst bool          // the handler of the called app is done before the one that called it
		early       bool          // and before the app in front times out
		late        bool          // yet another app runs both in a fasthttp.TimeoutHandler, which gave up before
	}{
		"both time out, the called app is done last":            {front: 250 * time.Millisecond},
		"both time out, the app in front is done last":          {front: 250 * time.Millisecond, calledFirst: true},
		"both time out, the called app is done in between":      {front: 250 * time.Millisecond, calledFirst: true, early: true},
		"both time out late, the called app is done last":       {front: 250 * time.Millisecond, late: true},
		"both time out late, the app in front is done last":     {front: 250 * time.Millisecond, calledFirst: true, late: true},
		"both time out late, the called app is done in between": {front: 250 * time.Millisecond, calledFirst: true, early: true, late: true},
		"the called app times out and is done first":            {calledFirst: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var closed atomic.Int32
			contexts := make(chan fiber.Ctx, 2)
			front, inner := make(chan struct{}), make(chan struct{})
			called := fiber.New()
			called.Get("/", New(func(c fiber.Ctx) error { contexts <- c; <-inner; return nil }, Config{Timeout: 50 * time.Millisecond}))
			returned, answered := make(chan struct{}), make(chan struct{})
			app := fiber.New()
			app.Get("/", New(func(c fiber.Ctx) error {
				if tc.front > 0 {
					contexts <- c
				}
				c.Locals("resource", apptest.Closer(func() { closed.Add(1) }))
				called.Handler()(c.RequestCtx())
				close(returned)
				<-front
				return nil
			}, Config{Timeout: tc.front}))

			served := app
			if tc.late {
				served = fiber.New()
				served.Get("/", fasthttp.TimeoutHandler(app.Handler(), 5*time.Millisecond, "late"))
			}
			fctx := new(fasthttp.RequestCtx)
			fctx.Init(new(fasthttp.Request), nil, nil)
			fctx.Request.SetRequestURI("/")
			go func() { defer close(answered); served.Handler()(fctx) }()
			first, last := front, inner
			if tc.calledFirst {
				first, last = inner, front
			}
			apptest.Recv(t, returned, 5*time.Second, "the called app did not time out")
			if tc.early {
				close(first)
			}
			var abandoned []fiber.Ctx
			if tc.front > 0 {
				apptest.Recv(t, answered, 5*time.Second, "the app in front did not time out")
			}
			for range len(contexts) {
				c := <-contexts
				require.Eventually(t, c.IsAbandoned, 5*time.Second, 5*time.Millisecond)
				abandoned = append(abandoned, c)
			}

			if !tc.early {
				close(first)
			}
			isClosed := func() bool { return closed.Load() > 0 }
			require.Never(t, isClosed, 300*time.Millisecond, 5*time.Millisecond, "closed while a handler still runs on the request")
			close(last)
			for _, c := range abandoned {
				require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, 5*time.Millisecond, "a context was not reclaimed")
			}
			require.Eventually(t, isClosed, time.Second, 5*time.Millisecond)
			require.Never(t, func() bool { return closed.Load() > 1 }, 30*time.Millisecond, 5*time.Millisecond, "closed twice")
		})
	}
}

// The same for an app that a route runs in a fasthttp.TimeoutHandler. Once that gives up, the app in front is done with the
// request, and a timeout.New of the called app may give up on its handler only after that. The middleware in front learns
// that a handler still runs.
func Test_Timeout_CalledApp_BehindTimeoutHandler(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	for name, tc := range map[string]struct {
		limit   time.Duration // of the fasthttp.TimeoutHandler
		timeout time.Duration // of timeout.New in the called app
		after   time.Duration // how long the called app goes on after that
		status  int
	}{
		"which gives up first": {limit: 10 * ms, timeout: 100 * ms, status: fiber.StatusRequestTimeout},
		"which gives up last":  {limit: 100 * ms, timeout: 10 * ms, after: 200 * ms, status: fiber.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var closed atomic.Int32
			var gaveUp bool
			contexts, release := make(chan fiber.Ctx, 1), make(chan struct{})
			called := fiber.New()
			called.Use(func(c fiber.Ctx) error {
				defer time.Sleep(tc.after)
				return c.Next()
			}, New(func(c fiber.Ctx) error { contexts <- c; <-release; return nil }, Config{Timeout: tc.timeout}))
			app := fiber.New()
			app.Use(outerTimeout(Config{Timeout: time.Hour}), func(c fiber.Ctx) error {
				c.Locals("resource", apptest.Closer(func() { closed.Add(1) }))
				before := answer.Before(c.RequestCtx())
				err := c.Next()
				gaveUp = before.After(c.IsAbandoned()).Unfinished()
				return err
			})
			app.Get("/", fasthttp.TimeoutHandler(called.Handler(), tc.limit, "late"))

			apptest.Expect(t, app, "/", tc.status)
			require.True(t, gaveUp, "the middleware in front takes the handler for done")
			c := apptest.Recv(t, contexts, 5*time.Second)
			require.Eventually(t, c.IsAbandoned, 5*time.Second, 5*ms)
			require.Never(t, func() bool { return closed.Load() > 0 || !c.IsAbandoned() }, 100*ms, 5*ms, "closed while the handler runs")
			close(release)
			require.Eventually(t, func() bool { return closed.Load() > 0 }, 5*time.Second, 5*ms, "not closed")
			require.False(t, c.IsAbandoned(), "the context was not reclaimed")
			require.Never(t, func() bool { return closed.Load() > 1 }, 50*ms, 5*ms, "closed twice")
		})
	}
}

// A context that no app serves, as the one adaptor.FiberHandler runs a handler on, is not abandoned when an app that the
// handler calls times out. Its release may then be what ends the request, which it no longer reads by then.
func Test_Timeout_CalledApp_ReleaseEndsTheRequest(t *testing.T) {
	t.Parallel()
	contexts, closed, inner := make(chan fiber.Ctx, 1), make(chan struct{}), make(chan struct{})
	called := fiber.New()
	called.Get("/", New(func(c fiber.Ctx) error { contexts <- c; <-inner; return nil }, Config{Timeout: 10 * time.Millisecond}))

	app, fctx := fiber.New(), new(fasthttp.RequestCtx)
	fctx.Request.SetRequestURI("/")
	c := app.AcquireCtx(fctx)
	c.Locals("resource", apptest.Closer(func() { close(closed) }))
	called.Handler()(fctx)
	require.False(t, c.IsAbandoned())
	close(inner)
	apptest.Recv(t, contexts, 5*time.Second)
	time.Sleep(50 * time.Millisecond) // the called app is done with the request
	app.ReleaseCtx(c)
	apptest.Recv(t, closed, 5*time.Second, "the request was not closed")
}

// A fasthttp route handler that gave up on the request with a timeout response of its own still runs on it, so a
// timeout.New that times out before it answered neither answers over that response nor closes or resets the request
// under it: whether the handler gave up first, while OnTimeout ran or right after it, and for an enclosing timeout.New too.
func Test_Timeout_LeavesRequestToFastHTTPHandlerThatGaveUp(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ whileOnTimeout, afterAnswer, nested bool }{
		"handler first":        {},
		"while OnTimeout runs": {whileOnTimeout: true},
		"after the answer":     {afterAnswer: true},
		"nested":               {nested: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var closed atomic.Bool
			onTimeout, gaveUp := make(chan struct{}), make(chan struct{})
			release, kept := make(chan struct{}), make(chan bool, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("resource", apptest.Closer(func() { closed.Store(true) }))
				return c.Next()
			})
			// Returns after its own deadline, so timeout.New answers rather than the handler.
			untilDeadline := func(c fiber.Ctx) error {
				deadline := c.Context()
				err := c.Next()
				<-deadline.Done()
				return err
			}
			if tc.nested {
				app.Use(New(untilDeadline, Config{Timeout: 60 * time.Millisecond}))
			}
			cfg := Config{Timeout: 20 * time.Millisecond}
			untilGivenUp := func() { close(onTimeout); <-gaveUp }
			switch {
			case tc.whileOnTimeout:
				cfg.OnTimeout = func(c fiber.Ctx) error {
					untilGivenUp()
					return c.SendStatus(fiber.StatusGatewayTimeout)
				}
			case tc.afterAnswer: // which this stream is not part of: it is closed next
				cfg.OnTimeout = func(c fiber.Ctx) error {
					return c.Status(fiber.StatusGatewayTimeout).SendStream(struct {
						io.Reader
						io.Closer
					}{strings.NewReader(""), apptest.Closer(untilGivenUp)})
				}
			default:
			}
			app.Use(New(untilDeadline, cfg))
			app.Get("/", fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) {
				if tc.whileOnTimeout || tc.afterAnswer {
					<-onTimeout
				}
				ctx.TimeoutError("busy")
				go func() {
					<-release
					kept <- ctx.UserValue("resource") != nil
				}()
				close(gaveUp)
			}))

			resp := apptest.Do(t, app, "/")
			require.Never(t, closed.Load, 150*time.Millisecond, 5*time.Millisecond, "closed while the handler still runs")
			close(release)
			require.True(t, apptest.Recv(t, kept, 5*time.Second), "the values of the request were reset under the handler")
			require.Equal(t, fiber.StatusRequestTimeout, resp.StatusCode)
			require.Equal(t, "busy", apptest.Body(t, resp))
		})
	}
}

// timeout.New in front of a fasthttp.TimeoutHandler, whichever gives up first. The middleware in between learns whether the
// handler still runs, although a TimeoutHandler that gives up last leaves no response of its own. The request is closed
// once, when the handler and that middleware are done, but not if the handler called ctx.TimeoutError: what it then left
// running can go on for any time.
func Test_Timeout_FrontOfTimeoutHandler(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	type outcome struct {
		gaveUp bool
		closed int32
	}
	for name, tc := range map[string]struct {
		timeout time.Duration // of timeout.New
		limit   time.Duration // of the fasthttp.TimeoutHandler
		late    time.Duration // how long the middleware in between holds the handler back
		after   time.Duration // how long the middleware in between goes on
		answer  time.Duration // how long one in front of timeout.New holds the answer back
		wrapped time.Duration // the limit of another fasthttp.TimeoutHandler that the app is behind, if any
		retains time.Duration // when the handler calls ctx.TimeoutError, if it does
		status  int
		gaveUp  bool // the middleware in between learns that the handler still runs
		runsOn  bool // the handler does not come back
		alone   bool // fasthttp's server does not serve the request
	}{
		"which gives up last":                          {timeout: 20 * ms, limit: 200 * ms, runsOn: true, status: 503, gaveUp: true},
		"which gives up last, without a server":        {timeout: 20 * ms, limit: 200 * ms, runsOn: true, status: 503, gaveUp: true, alone: true},
		"which gives up last, behind a slow answer":    {timeout: 20 * ms, limit: 50 * ms, answer: 500 * ms, status: 503},
		"which gives up first":                         {timeout: 200 * ms, limit: 10 * ms, after: 400 * ms, status: 408, gaveUp: true},
		"which gives up first, on one that runs on":    {timeout: 200 * ms, limit: 10 * ms, after: 400 * ms, runsOn: true, status: 408, gaveUp: true},
		"which gives up first, without a server":       {timeout: 200 * ms, limit: 10 * ms, after: 400 * ms, runsOn: true, status: 408, gaveUp: true, alone: true},
		"which does not give up":                       {timeout: 20 * ms, limit: time.Hour, status: 503},
		"which does not give up, behind a slow answer": {timeout: 20 * ms, limit: time.Hour, answer: 500 * ms, status: 503},
		"which starts late, behind a slow answer":      {timeout: 20 * ms, late: 40 * ms, limit: time.Hour, answer: 500 * ms, status: 503},
		"which does not give up, in an app behind one": {timeout: 20 * ms, limit: time.Hour, answer: 200 * ms, wrapped: time.Hour, status: 503},
		"in an app behind one that gives up first":     {timeout: 200 * ms, limit: time.Hour, after: 400 * ms, wrapped: 10 * ms, status: 408, gaveUp: true},
		"whose handler calls TimeoutError first":       {timeout: 200 * ms, limit: 100 * ms, after: 200 * ms, retains: 10 * ms, status: 408, gaveUp: true},
		"whose handler calls TimeoutError after one":   {timeout: 20 * ms, limit: time.Hour, retains: 100 * ms, status: 503, gaveUp: true},
		"whose handler calls TimeoutError after both":  {timeout: 50 * ms, limit: 10 * ms, after: 100 * ms, retains: 150 * ms, status: 408, gaveUp: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var closed atomic.Int32
			release, seen, done := make(chan struct{}), make(chan outcome, 1), make(chan int32, 1)
			app := fiber.New()
			if tc.wrapped > 0 {
				app.Server().Handler = fasthttp.TimeoutHandler(app.Handler(), tc.wrapped, "")
			}
			app.Use(func(c fiber.Ctx) error {
				defer time.Sleep(tc.answer)
				return c.Next()
			}, outerTimeout(Config{Timeout: tc.timeout}), func(c fiber.Ctx) error {
				c.Locals("resource", apptest.Closer(func() { closed.Add(1) }))
				before := answer.Before(c.RequestCtx())
				time.Sleep(tc.late)
				err := c.Next()
				time.Sleep(tc.after)
				seen <- outcome{gaveUp: before.After(c.IsAbandoned()).Unfinished(), closed: closed.Load()}
				return err
			})
			app.Get("/", fasthttp.TimeoutHandler(func(ctx *fasthttp.RequestCtx) {
				defer func() { done <- closed.Load() }()
				if tc.retains > 0 {
					time.Sleep(tc.retains)
					ctx.TimeoutError("busy")
				}
				if tc.runsOn {
					<-release
				}
				time.Sleep(150 * ms)
			}, tc.limit, "late"))

			if tc.alone {
				fctx := new(fasthttp.RequestCtx)
				fctx.Init(&fasthttp.Request{}, nil, nil)
				fctx.NextRequest() // as a custom server calls
				app.Handler()(fctx)
				require.Equal(t, tc.status, fctx.LastTimeoutErrorResponse().StatusCode())
			} else {
				apptest.Expect(t, app, "/", tc.status)
			}
			require.Equal(t, outcome{gaveUp: tc.gaveUp}, apptest.Recv(t, seen, 5*time.Second))
			if tc.runsOn {
				require.Never(t, func() bool { return closed.Load() > 0 }, 100*ms, 5*ms, "closed while the handler runs")
			}
			close(release)
			require.Zero(t, apptest.Recv(t, done, 5*time.Second), "closed before the handler was done")
			want := int32(1)
			if tc.retains > 0 {
				want = 0
			}
			require.Eventually(t, func() bool { return closed.Load() == want }, 5*time.Second, 5*ms, "not closed")
			require.Never(t, func() bool { return closed.Load() != want }, 100*ms, 5*ms, "closed again, or under the handler")
		})
	}
}

// A handler that a fasthttp.TimeoutHandler behind timeout.New gave up on may still use the context. It finds the one of
// timeout.New, which is canceled by then, not the one from before.
func Test_Timeout_FrontOfTimeoutHandler_KeepsContext(t *testing.T) {
	t.Parallel()
	answered, got := make(chan struct{}), make(chan error, 1)
	called := fiber.New()
	called.Get("/", func(c fiber.Ctx) error { <-answered; got <- c.Context().Err(); return nil })
	app := fiber.New()
	app.Use(outerTimeout(Config{Timeout: time.Hour}))
	app.Get("/", fasthttp.TimeoutHandler(called.Handler(), 10*time.Millisecond, "late"))

	apptest.Expect(t, app, "/", fiber.StatusRequestTimeout)
	close(answered)
	require.ErrorIs(t, apptest.Recv(t, got, 5*time.Second), context.Canceled)
}

// One in front of the app gives up on the whole app, whose handlers go on as if nothing had happened: the middleware in
// front of timeout.New get their context back.
func Test_Timeout_BehindTimeoutHandler_RestoresContext(t *testing.T) {
	t.Parallel()
	answered, got := make(chan struct{}), make(chan error, 1)
	app := fiber.New()
	app.Server().Handler = fasthttp.TimeoutHandler(app.Handler(), 10*time.Millisecond, "late")
	app.Use(func(c fiber.Ctx) error { err := c.Next(); got <- c.Context().Err(); return err })
	app.Get("/", New(func(fiber.Ctx) error { <-answered; return nil }, Config{Timeout: time.Hour}))

	apptest.Expect(t, app, "/", fiber.StatusRequestTimeout)
	close(answered)
	require.NoError(t, apptest.Recv(t, got, 5*time.Second))
}

// A timeout.New that still waits for a handler gets it back at once when one further in answers: fasthttp lets go of the
// request only after the outer one returned, so waiting for that would hold up the answer.
func Test_Timeout_AnsweredFurtherIn_NotHeldUp(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", New(func(c fiber.Ctx) error { return c.Next() }, Config{Timeout: time.Hour}), fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) {
		inner, ok := ctx.UserValue(wiretarget.TimeoutAnswerKey).(*wiretarget.TimeoutAnswer)
		if !ok {
			return
		}
		inner.Mu.Lock() // as a timeout.New further in that is about to return
		var resp fasthttp.Response
		resp.SetStatusCode(fiber.StatusServiceUnavailable)
		inner.Set(ctx, &resp)
	}))
	resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 700 * time.Millisecond, FailOnTimeout: true})
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
}

// A middleware in front can go on after the timeout. The client waits for the fasthttp handler it gets to, so that one must
// not wait for fasthttp to let go of the request.
func Test_Timeout_HandlerAfterTheAnswer_NotHeldUp(t *testing.T) {
	t.Parallel()
	answered := make(chan struct{})
	defer close(answered)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { _ = c.Next(); return c.Next() }) //nolint:errcheck // that of the timeout
	app.Get("/", New(func(fiber.Ctx) error { <-answered; return nil }, Config{Timeout: time.Millisecond}),
		fasthttp.RequestHandler(func(*fasthttp.RequestCtx) {}))
	resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 700 * time.Millisecond, FailOnTimeout: true})
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
}

// Random stacks of timeout.New (T), a fasthttp.TimeoutHandler that runs an app (H) and a handler that calls one (A), whose
// handlers take their time. Whoever gives up on whom and when, a request is closed once, after its last handler, and no
// other request gets one of its contexts before that.
func Test_Timeout_RandomStacks(t *testing.T) {
	t.Parallel()
	type request struct{ running, closed, early, shared atomic.Int32 }
	pause := func() { time.Sleep(rand.N(8 * time.Millisecond)) }
	for i := range 40 {
		stack := make([]byte, 3+rand.IntN(4))
		for i := range stack {
			stack[i] = "TTHA"[rand.IntN(4)]
		}
		t.Run(fmt.Sprintf("%d %s", i, stack), func(t *testing.T) {
			t.Parallel()
			var users sync.Map // the request that a context serves
			handle := func(c fiber.Ctx, next func() error) error {
				r, ok := c.Locals("request").(*request)
				if !ok {
					return fiber.ErrInternalServerError
				}
				r.running.Add(1)
				defer r.running.Add(-1)
				if other, loaded := users.LoadOrStore(c, r); !loaded {
					defer users.Delete(c)
				} else if other != r {
					r.shared.Add(1)
				}
				pause()
				defer pause()
				return next()
			}
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error { return handle(c, func() error { return c.SendString("done") }) })
			for _, kind := range slices.Backward(stack) {
				limit := time.Hour
				if rand.IntN(3) > 0 {
					limit = time.Millisecond + rand.N(15*time.Millisecond)
				}
				behind := app.Handler()
				app = fiber.New()
				switch kind {
				case 'T':
					app.Get("/", New(func(c fiber.Ctx) error {
						return handle(c, func() error { behind(c.RequestCtx()); return nil })
					}, Config{Timeout: limit}))
				case 'H':
					app.Get("/", func(c fiber.Ctx) error { return handle(c, c.Next) }, fasthttp.TimeoutHandler(behind, limit, "late"))
				default:
					app.Get("/", func(c fiber.Ctx) error {
						return handle(c, func() error { behind(c.RequestCtx()); return nil })
					})
				}
			}
			served := fiber.New()
			requests := make(chan *request, 8)
			served.Get("/", func(c fiber.Ctx) error {
				r := new(request)
				requests <- r
				c.Locals("request", r)
				c.Locals("resource", apptest.Closer(func() { r.early.Add(r.running.Load()); r.closed.Add(1) }))
				app.Handler()(c.RequestCtx())
				return nil
			})
			for range cap(requests) {
				apptest.Do(t, served, "/")
			}
			close(requests)
			for r := range requests {
				require.Eventually(t, func() bool { return r.closed.Load() > 0 }, 10*time.Second, time.Millisecond, "not closed")
				require.Zero(t, r.early.Load(), "closed while a handler runs")
				require.Zero(t, r.shared.Load(), "another request had the context")
				require.EqualValues(t, 1, r.closed.Load())
			}
		})
	}
}

type neverReturningReader struct{}

func (neverReturningReader) Read(_ []byte) (int, error) { select {} }

// Test_Timeout_ResponseUnwritten covers the OnTimeout fallback's decision on its own.
func Test_Timeout_ResponseUnwritten(t *testing.T) {
	t.Parallel()
	tests := []struct {
		stream io.Reader // the body stream the handler set, if any
		name   string
		body   string // the body the handler buffered, if any
		want   bool
	}{
		{name: "nothing written", want: true},
		{name: "stream with a payload", stream: strings.NewReader("streamed"), want: true},
		{name: "stream that yields nothing", stream: strings.NewReader(""), want: true},
		{name: "reader that never returns", stream: neverReturningReader{}, want: true},
		{name: "buffered body the handler already wrote", body: "handler-body", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := &fasthttp.Response{}
			if tc.stream != nil {
				resp.SetBodyStream(tc.stream, -1)
			}
			if tc.body != "" {
				resp.SetBodyString(tc.body)
			}
			require.Equal(t, tc.want, timeoutResponseUnwritten(resp))
		})
	}
}

func Test_Timeout_OnTimeout_ResetsBodyStream(t *testing.T) {
	t.Parallel()
	resp := &fasthttp.Response{}
	resp.SetBodyStream(neverReturningReader{}, -1)

	require.True(t, timeoutResponseUnwritten(resp))

	// What handleTimeout does once the check passes. ResetBody closes the stream
	// instead of draining it, so this returns rather than blocking on the reader.
	resp.ResetBody()
	resp.SetStatusCode(fiber.StatusServiceUnavailable)
	resp.SetBodyString(fiber.ErrServiceUnavailable.Message)

	require.False(t, resp.IsBodyStream())
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode())
	require.Equal(t, fiber.ErrServiceUnavailable.Message, string(resp.Body()))
}

type closeSignalStream struct {
	neverReturningReader
	closed chan struct{}
}

func (s closeSignalStream) Close() error {
	close(s.closed)
	return nil
}

// fasthttp sends a copy of the OnTimeout response without its body stream, so nothing else closes the stream.
func Test_Timeout_OnTimeoutClosesBodyStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body       string
		status     int
		wantStatus int
	}{
		{status: fiber.StatusOK, wantStatus: fiber.StatusServiceUnavailable, body: fiber.ErrServiceUnavailable.Message},
		{status: fiber.StatusServiceUnavailable, wantStatus: fiber.StatusServiceUnavailable},
		{status: fiber.StatusGatewayTimeout, wantStatus: fiber.StatusGatewayTimeout},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			t.Parallel()
			stream := closeSignalStream{closed: make(chan struct{})}
			release := make(chan struct{})
			defer close(release)
			app := fiber.New()
			app.Get("/", New(func(fiber.Ctx) error { <-release; return nil }, Config{
				Timeout:   20 * time.Millisecond,
				OnTimeout: func(c fiber.Ctx) error { return c.Status(tc.status).SendStream(stream) },
			}))

			apptest.ExpectBody(t, app, "/", tc.wantStatus, tc.body)
			apptest.Recv(t, stream.closed, 5*time.Second, "the OnTimeout body stream was not closed")
		})
	}
}

// OnTimeout answers from a response of its own, so the handler's late writes neither race nor leak into it.
func Test_Timeout_OnTimeoutLeavesHandlerResponseAlone(t *testing.T) {
	t.Parallel()
	for name, waitForHandler := range map[string]bool{"concurrent": false, "after the handler wrote": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wrote := make(chan struct{})
			app := fiber.New()
			app.Get("/", New(func(c fiber.Ctx) error {
				defer close(wrote)
				_ = c.Cookies("session")
				<-c.Context().Done()
				c.Set("X-Late", "1")
				return c.SendString("late")
			}, Config{Timeout: 20 * time.Millisecond, OnTimeout: func(fiber.Ctx) error {
				if waitForHandler {
					<-wrote
				}
				return fiber.ErrGatewayTimeout
			}}))

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "session=s1"))
			resp := apptest.Do(t, app, req)
			<-wrote
			require.Equal(t, fiber.StatusGatewayTimeout, resp.StatusCode)
			require.Empty(t, resp.Header.Get("X-Late"))
			require.Equal(t, fiber.ErrGatewayTimeout.Message, apptest.Body(t, resp))
		})
	}
}

// A timeout error the handler returns gets the OnTimeout response the deadline would: the headers the handler set are dropped.
func Test_Timeout_OnTimeoutDropsHandlerHeadersOnError(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		handlerErr error
		enclosed   bool
	}{
		"deadline exceeded": {handlerErr: context.DeadlineExceeded},
		"custom error":      {handlerErr: errCustomTimeout},
		"enclosed":          {handlerErr: context.DeadlineExceeded, enclosed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			if tc.enclosed {
				app.Use(New(func(c fiber.Ctx) error { return c.Next() }, Config{Timeout: 10 * time.Second}))
			}
			app.Use(func(c fiber.Ctx) error { c.Set("X-Early", "1"); return c.Next() })
			app.Get("/", New(func(c fiber.Ctx) error {
				c.Set("X-Late", "1")
				c.Cookie(&fiber.Cookie{Name: "cursor", Value: "7"})
				c.Attachment("report.json")
				return tc.handlerErr
			}, Config{
				Timeout:   20 * time.Second,
				Errors:    []error{errCustomTimeout},
				OnTimeout: func(c fiber.Ctx) error { return c.Status(fiber.StatusGatewayTimeout).SendString("timed out") },
			}))

			resp := apptest.ExpectBody(t, app, "/", fiber.StatusGatewayTimeout, "timed out")
			require.Equal(t, "1", resp.Header.Get("X-Early"))
			require.Empty(t, resp.Header.Get("X-Late"))
			require.Empty(t, resp.Header.Get(fiber.HeaderSetCookie))
			require.Empty(t, resp.Header.Get(fiber.HeaderContentDisposition))
			require.NotContains(t, resp.Header.Get(fiber.HeaderContentType), "json")
		})
	}
}

// SkipBody and ImmediateHeaderFlush set by the handler do not reach the OnTimeout response.
func Test_Timeout_OnTimeoutDropsHandlerResponseFlagsOnError(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var flushed atomic.Bool
	app.Get("/", New(func(c fiber.Ctx) error {
		c.Response().SkipBody = true
		c.Response().ImmediateHeaderFlush = true
		return context.DeadlineExceeded
	}, Config{
		Timeout: time.Second,
		OnTimeout: func(c fiber.Ctx) error {
			flushed.Store(c.Response().ImmediateHeaderFlush)
			return c.Status(fiber.StatusGatewayTimeout).SendString("timed out")
		},
	}))

	apptest.ExpectBody(t, app, "/", fiber.StatusGatewayTimeout, "timed out")
	require.False(t, flushed.Load())
}

// A close the handler, or the middleware in front, asked for is about the connection, so the OnTimeout response keeps it.
func Test_Timeout_OnTimeoutKeepsConnectionCloseOnError(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ before, handler bool }{
		"handler":  {handler: true},
		"in front": {before: true},
		"neither":  {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				if tc.before {
					c.Response().SetConnectionClose()
				}
				return c.Next()
			})
			app.Get("/", New(func(c fiber.Ctx) error {
				if tc.handler {
					c.Response().SetConnectionClose()
				}
				return context.DeadlineExceeded
			}, Config{
				Timeout:   10 * time.Second,
				OnTimeout: func(c fiber.Ctx) error { return c.Status(fiber.StatusGatewayTimeout).SendString("timed out") },
			}))

			resp := apptest.ExpectBody(t, app, "/", fiber.StatusGatewayTimeout, "timed out")
			require.Equal(t, tc.before || tc.handler, resp.Close)
		})
	}
}

// After the deadline OnTimeout sees the request, locals and response headers as the handler got them.
func Test_Timeout_OnTimeoutSeesCtxAsHandlerGotIt(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("id", "42")
		c.Locals("conn", c.RequestCtx().Conn())
		c.Set("X-Early", "1")
		return c.Next()
	})
	release := make(chan struct{})
	defer close(release)
	app.Post("/items", New(func(c fiber.Ctx) error {
		c.Locals("id", "handler")
		<-c.Context().Done()
		<-release
		return nil
	}, Config{Timeout: 20 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
		sameConn := c.RequestCtx().Conn() == fiber.Locals[net.Conn](c, "conn")
		return c.Status(fiber.StatusGatewayTimeout).SendString(strings.Join([]string{
			c.Method(), c.Path(), c.Query("q"), c.Get("X-Req"), fiber.Locals[string](c, "id"), strconv.FormatBool(sameConn),
		}, " "))
	}}))

	req := apptest.Req(fiber.MethodPost, "/items?q=1", apptest.WithHeader("X-Req", "r1"))
	resp := apptest.Expect(t, app, req, fiber.StatusGatewayTimeout)
	require.Equal(t, "1", resp.Header.Get("X-Early"))
	require.Equal(t, "POST /items 1 r1 42 true", apptest.Body(t, resp))
}

// Test_Timeout_OnTimeoutRoutesByDomain pins that OnTimeout can send the request to the page of another domain, which the
// timed-out handler asked already, while that handler asks more of them. If they share what the domains answered, the
// status is 404 and the race detector fails the test.
func Test_Timeout_OnTimeoutRoutesByDomain(t *testing.T) {
	t.Parallel()
	const slow, status = "api.example.com", "status.example.com"
	app := fiber.New()
	page := func(c fiber.Ctx) error { return c.SendString(c.Hostname()) }
	app.Domain("www.example.com").Get("/", page) // answers before the locals are copied for OnTimeout
	asked, timedOut := make(chan struct{}), make(chan struct{})
	guard := New(func(c fiber.Ctx) error { return c.Next() }, Config{Timeout: time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
		<-asked
		close(timedOut)
		c.Request().SetHost(status)
		return c.RestartRouting()
	}})
	app.Use(func(c fiber.Ctx) error {
		if c.Hostname() == slow {
			return guard(c)
		}
		return c.Next()
	})
	app.Domain(status).Get("/", page)
	app.Domain(slow).Use(func(c fiber.Ctx) error {
		close(asked)
		<-timedOut
		return c.Next()
	})
	for i := range 100 {
		app.Domain("shop"+strconv.Itoa(i)+".example.com").Get("/", page)
	}
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHost(slow)), fiber.StatusOK, status)
}

// Test_Timeout_NestedOuterDeadlineFirst covers a route timeout under a shorter one
// on app.Use: only the outer middleware times the request out and abandons the ctx.
func Test_Timeout_NestedOuterDeadlineFirst(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(outerTimeout(Config{Timeout: 20 * time.Millisecond}))

	var innerOnTimeout atomic.Int32
	ctxCh := make(chan fiber.Ctx, 1)
	release := make(chan struct{})
	app.Get("/", New(func(c fiber.Ctx) error {
		ctxCh <- c
		<-release
		return nil
	}, Config{Timeout: time.Second, OnTimeout: func(fiber.Ctx) error {
		innerOnTimeout.Add(1)
		return fiber.ErrServiceUnavailable
	}}))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)

	c := <-ctxCh
	require.Never(t, func() bool {
		return !c.IsAbandoned() || innerOnTimeout.Load() != 0
	}, 50*time.Millisecond, 5*time.Millisecond, "ctx reclaimed or timed out twice while the handler still runs")

	releaseAndAwaitReclaim(t, c, release, "ctx was not reclaimed after the handler finished")
	require.Zero(t, innerOnTimeout.Load())
}

// Test_Timeout_NestedInnerFirst covers an inner timeout that fires first while the
// outer goroutine is still unwinding when the outer deadline fires too.
func Test_Timeout_NestedInnerFirst(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(outerTimeout(Config{Timeout: 50 * time.Millisecond}))
	unwind := make(chan struct{})
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		<-unwind
		return err
	})
	ctxCh := make(chan fiber.Ctx, 1)
	release := make(chan struct{})
	app.Get("/", New(func(c fiber.Ctx) error {
		ctxCh <- c
		<-release
		return nil
	}, Config{Timeout: 10 * time.Millisecond}))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)

	c := <-ctxCh
	close(unwind)
	require.Never(t, func() bool {
		return !c.IsAbandoned()
	}, 50*time.Millisecond, 5*time.Millisecond, "ctx reclaimed while the inner handler still runs")

	releaseAndAwaitReclaim(t, c, release, "ctx was not reclaimed after both goroutines finished")
}

// Test_Timeout_OtherRequestsDoNotAllocate pins that a timeout.New costs the requests that do not run behind it no
// allocation. It is sequential, as testing.AllocsPerRun panics in a parallel test.
func Test_Timeout_OtherRequestsDoNotAllocate(t *testing.T) {
	New(func(fiber.Ctx) error { return nil })
	app := fiber.New()
	app.Get("/", func(fiber.Ctx) error { return nil })
	handler := app.Handler()
	fctx := new(fasthttp.RequestCtx)
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI("/")
	require.Zero(t, apptest.FewestAllocs(200, 1, func() { handler(fctx) }))
}

// An app that a handler given up on by an inner timeout has called goes on as if nothing happened: it is not in front of
// that timeout, and under -race, asking for the answer is a race with it.
func Test_Timeout_NestedInnerFirst_CalledApp(t *testing.T) {
	t.Parallel()
	served := make(chan error, 1)
	called := fiber.New()
	called.Use(func(c fiber.Ctx) error {
		err := c.Next()
		if c.IsAbandoned() {
			t.Error("the app was abandoned by a timeout in front of it")
		}
		served <- err
		return err
	})
	// Nothing the test does releases the handler: that would order the two for the race detector.
	called.Get("/", func(fiber.Ctx) error { time.Sleep(200 * time.Millisecond); return nil })
	handler := called.Handler()
	app := fiber.New()
	app.Use(outerTimeout(Config{Timeout: time.Hour}))
	app.Get("/", New(func(c fiber.Ctx) error { handler(c.RequestCtx()); return nil }, Config{Timeout: 10 * time.Millisecond}))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	require.NoError(t, apptest.Recv(t, served, 5*time.Second))
}

func Test_Timeout_EnclosingDeadlineRunsInline(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/wait", outerTimeout(Config{Timeout: 20 * time.Millisecond}), New(untilDeadline, Config{Timeout: time.Second}))
	// The enclosing deadline of the route that must answer before it is a second off, as a slow run has
	// blown a 20 ms one: inline all the same, as the deadline comes before the route's own.
	boom := func(fiber.Ctx) error { panic("boom") }
	app.Get("/panic", outerTimeout(Config{Timeout: time.Second}), New(boom, Config{Timeout: 2 * time.Second}))

	apptest.Expect(t, app, "/wait", fiber.StatusServiceUnavailable)

	apptest.Expect(t, app, "/panic", fiber.StatusInternalServerError)
}

// A shorter deadline no timeout.New installed answers nothing when it fires, so the
// route's own timeout still does.
func Test_Timeout_ForeignDeadlineStillTimesOut(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), 20*time.Millisecond)
		defer cancel()
		c.SetContext(ctx)
		return c.Next()
	})
	release := make(chan struct{})
	defer close(release)
	app.Get("/", New(func(fiber.Ctx) error {
		<-release
		return nil
	}, Config{Timeout: 100 * time.Millisecond}))

	resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 2 * time.Second})
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
}

// outerTimeout is a timeout.New around the rest of the chain, the middleware the timeout of a route nests in.
func outerTimeout(cfg Config) fiber.Handler {
	return New(func(c fiber.Ctx) error { return c.Next() }, cfg)
}

// untilDeadline blocks until the deadline of the request passes and returns the context error.
func untilDeadline(c fiber.Ctx) error {
	<-c.Context().Done()
	return c.Context().Err() //nolint:wrapcheck // the handler gives up with the context error as it is
}

func nestedOnTimeout(header string, status int, calls *atomic.Int32) fiber.Handler {
	return func(c fiber.Ctx) error {
		calls.Add(1)
		c.Set(header, "1")
		return c.Status(status).SendString(header)
	}
}

// Test_Timeout_NestedOnTimeoutAnswersOnce covers a route timeout under one on app.Use, each with an OnTimeout:
// the request is answered once. An enclosing timeout that fires first answers it and the inner one runs inline,
// but an inner one still answering when the enclosing deadline passes keeps the answer.
func Test_Timeout_NestedOnTimeoutAnswersOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		winner, loser string        // the header of the OnTimeout that answers, and of the one that never runs
		outer, inner  time.Duration // the timeouts of the middleware on app.Use and of the route
		answer        time.Duration // how long the OnTimeout of the route takes to answer
		status        int
		requests      int
	}{
		{
			name: "enclosing deadline first", winner: "X-Outer", loser: "X-Inner", status: fiber.StatusServiceUnavailable,
			outer: 20 * time.Millisecond, inner: time.Second, requests: 3,
		},
		{
			name: "inner answer in progress", winner: "X-Inner", loser: "X-Outer", status: fiber.StatusGatewayTimeout,
			outer: 30 * time.Millisecond, inner: 10 * time.Millisecond, answer: 50 * time.Millisecond, requests: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := map[string]*atomic.Int32{"X-Outer": new(atomic.Int32), "X-Inner": new(atomic.Int32)}
			inner := nestedOnTimeout("X-Inner", fiber.StatusGatewayTimeout, calls["X-Inner"])
			app := fiber.New()
			app.Use(outerTimeout(Config{
				Timeout:   tc.outer,
				OnTimeout: nestedOnTimeout("X-Outer", fiber.StatusServiceUnavailable, calls["X-Outer"]),
			}))
			app.Get("/", New(untilDeadline, Config{Timeout: tc.inner, OnTimeout: func(c fiber.Ctx) error {
				time.Sleep(tc.answer)
				return inner(c)
			}}))

			for range tc.requests {
				resp := apptest.Do(t, app, "/")
				body := apptest.Body(t, resp)
				require.Equal(t, tc.status, resp.StatusCode)
				require.Equal(t, tc.winner, body)
				require.Empty(t, resp.Header.Get(tc.loser))
			}
			require.Zero(t, calls[tc.loser].Load())
		})
	}
}

func Test_Timeout_NestedInnerFirstLeavesContextToHandler(t *testing.T) {
	t.Parallel()
	var outerCalls atomic.Int32
	app := fiber.New()
	app.Use(outerTimeout(Config{
		Timeout:   time.Second,
		OnTimeout: nestedOnTimeout("X-Outer", fiber.StatusServiceUnavailable, &outerCalls),
	}))
	handlerDone := make(chan struct{})
	app.Get("/", New(func(c fiber.Ctx) error {
		defer close(handlerDone)
		<-c.Context().Done()
		for range 20 {
			if c.Context().Err() == nil {
				return errors.New("context restored under the timed-out handler")
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	}, Config{Timeout: 10 * time.Millisecond}))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	<-handlerDone
	require.Zero(t, outerCalls.Load())
}

type customCtx struct {
	fiber.DefaultCtx
}

func newCustomCtxApp() *fiber.App {
	return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
		return &customCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
	})
}

// A custom ctx is reclaimed only once every handler is done, so neither timeout.New touches its context after timing out.
func Test_Timeout_NestedCustomCtxLeavesContextToHandler(t *testing.T) {
	t.Parallel()
	app := newCustomCtxApp()
	app.Use(outerTimeout(Config{Timeout: 20 * time.Millisecond}))
	app.Get("/", New(untilDeadline, Config{Timeout: 19 * time.Millisecond}))

	for range 20 {
		apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	}
}

// A handler wrapped by timeout.New inside OnTimeout runs while the request is being answered.
func Test_Timeout_OnTimeoutCallsTimeoutHandler(t *testing.T) {
	t.Parallel()
	fallback := New(func(c fiber.Ctx) error {
		time.Sleep(30 * time.Millisecond)
		return c.Status(fiber.StatusGatewayTimeout).SendString("fallback")
	}, Config{Timeout: 5 * time.Millisecond})
	started := make(chan struct{})
	app := fiber.New()
	app.Get("/", New(func(c fiber.Ctx) error {
		tc := c.Context()
		close(started)
		<-tc.Done()
		return tc.Err()
	}, Config{Timeout: 20 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
		<-started
		c.SetContext(context.Background())
		return fallback(c)
	}}))

	resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 2 * time.Second})
	body := apptest.Body(t, resp)
	require.Equal(t, fiber.StatusGatewayTimeout, resp.StatusCode)
	require.Equal(t, "fallback", body)
}

// OnTimeout panicking, or calling c.Next on its ctx without a route, must not hand ctx back while the handler runs.
func Test_Timeout_OnTimeoutPanicLeavesCtxToHandler(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		onTimeout fiber.Handler
		want      *fiber.Error
	}{
		"panic": {onTimeout: func(fiber.Ctx) error { panic("boom") }, want: fiber.ErrInternalServerError},
		"next":  {onTimeout: func(c fiber.Ctx) error { return c.Next() }, want: fiber.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			abandoned := make(chan bool, 1)
			app := fiber.New()
			app.Use(recoverer.New())
			app.Get("/", New(func(c fiber.Ctx) error {
				<-c.Context().Done()
				<-release
				abandoned <- c.IsAbandoned()
				c.Cookie(&fiber.Cookie{Name: "session", Value: "late"})
				return nil
			}, Config{Timeout: 20 * time.Millisecond, OnTimeout: tc.onTimeout}))

			resp := apptest.Do(t, app, "/")
			close(release)
			require.True(t, <-abandoned, "ctx was released while the handler still ran")
			require.Equal(t, tc.want.Code, resp.StatusCode)
			require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie))
			require.Equal(t, tc.want.Message, apptest.Body(t, resp))
		})
	}
}

// Test_Timeout_ReturnsErrServiceUnavailable covers what the outer middleware and the app's
// ErrorHandler see once a handler outlives its deadline: the response is already
// written, the outer middleware gets fiber.ErrServiceUnavailable, also when OnTimeout answers
// (it skips its work on the response the handler still writes), and the ErrorHandler is not called.
func Test_Timeout_ReturnsErrServiceUnavailable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		onTimeout fiber.Handler
		name      string
		body      string // what the client is answered with, the 503 message when empty
		status    int    // what the client is answered with, 503 when zero
		partial   bool   // the handler buffers some output before it blocks
	}{
		{name: "nothing written"},
		{name: "partial output", partial: true},
		{
			name:      "OnTimeout answers",
			onTimeout: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("fallback") },
			status:    fiber.StatusOK, body: "fallback",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var errorHandlerCalls atomic.Int32
			app := fiber.New(fiber.Config{
				ErrorHandler: func(c fiber.Ctx, err error) error {
					errorHandlerCalls.Add(1)
					return c.Status(fiber.StatusTeapot).SendString(err.Error())
				},
			})

			seen := make(chan error, 1)
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				seen <- err
				return err
			})
			// Hold the handler past the deadline, so the middleware always selects the
			// timeout rather than racing it against the handler returning.
			release := make(chan struct{})
			app.Get("/slow", New(func(c fiber.Ctx) error {
				if tc.partial {
					if err := c.SendString("partial output"); err != nil {
						return err
					}
				}
				<-c.Context().Done()
				<-release
				if tc.partial {
					return c.Context().Err()
				}
				return nil
			}, Config{Timeout: 20 * time.Millisecond, OnTimeout: tc.onTimeout}))

			resp, err := app.Test(apptest.Req(fiber.MethodGet, "/slow"))
			close(release)
			require.NoError(t, err)
			require.Equal(t, cmp.Or(tc.status, fiber.StatusServiceUnavailable), resp.StatusCode)
			require.Equal(t, cmp.Or(tc.body, fiber.ErrServiceUnavailable.Message), apptest.Body(t, resp))

			observed := apptest.Recv(t, seen, time.Second, "outer middleware never observed the result")
			require.Same(t, fiber.ErrServiceUnavailable, observed)
			require.Equal(t, int32(0), errorHandlerCalls.Load())
		})
	}
}

// A HEAD response carries no body (RFC 9110 §9.3.2); one sent by the timeout path would be read as the start of
// the next response on the connection.
func Test_Timeout_HEADResponseHasNoBody(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		body   string
		cfg    Config
		status int
	}{
		"default": {cfg: Config{Timeout: 20 * time.Millisecond}, status: fiber.StatusServiceUnavailable, body: fiber.ErrServiceUnavailable.Message},
		"OnTimeout": {
			cfg: Config{Timeout: 20 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
				return c.Status(fiber.StatusGatewayTimeout).SendString("custom timeout")
			}},
			status: fiber.StatusGatewayTimeout, body: "custom timeout",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			// Held until the timeout response has been read: released by the deadline, the handler could
			// answer first.
			release := make(chan struct{})
			defer close(release)
			app.Get("/slow", New(func(fiber.Ctx) error { <-release; return nil }, tc.cfg))

			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := conn.Write([]byte("HEAD /slow HTTP/1.1\r\nHost: example.com\r\n\r\n"))
			require.NoError(t, err)

			br := bufio.NewReader(conn)
			head, err := http.ReadResponse(br, &http.Request{Method: fiber.MethodHead})
			require.NoError(t, err)
			require.NoError(t, head.Body.Close())
			require.Equal(t, tc.status, head.StatusCode)
			require.Equal(t, strconv.Itoa(len(tc.body)), head.Header.Get(fiber.HeaderContentLength))
			rest, err := io.ReadAll(br)
			require.NoError(t, err)
			require.Empty(t, rest)
		})
	}
}

// A 205 OnTimeout answers with carries no content, as one a handler sends (RFC 9110 Section 15.3.6), and the
// answer to HEAD announces no length the GET would not send.
func Test_Timeout_OnTimeoutResetContent(t *testing.T) {
	t.Parallel()
	bodies := map[string]fiber.Handler{
		"string": func(c fiber.Ctx) error { return c.Status(fiber.StatusResetContent).SendString("timeout body") },
		"stream": func(c fiber.Ctx) error {
			return c.Status(fiber.StatusResetContent).SendStream(strings.NewReader("timeout body"))
		},
	}
	for body, onTimeout := range bodies {
		for method, length := range map[string][]string{fiber.MethodGet: {"0"}, fiber.MethodHead: nil} {
			t.Run(body+"/"+method, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				// Held until the timeout response has been read, as in Test_Timeout_HEADResponseHasNoBody.
				release := make(chan struct{})
				defer close(release)
				app.Get("/slow", New(func(fiber.Ctx) error { <-release; return nil }, Config{
					Timeout:   20 * time.Millisecond,
					OnTimeout: onTimeout,
				}))

				conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
				_, err := conn.Write([]byte(method + " /slow HTTP/1.1\r\nHost: example.com\r\n\r\n"))
				require.NoError(t, err)

				br := bufio.NewReader(conn)
				resp, err := http.ReadResponse(br, &http.Request{Method: method})
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, fiber.StatusResetContent, resp.StatusCode)
				require.Equal(t, length, resp.Header.Values(fiber.HeaderContentLength))
				require.Empty(t, resp.TransferEncoding)
				rest, err := io.ReadAll(br)
				require.NoError(t, err)
				require.Empty(t, rest)
			})
		}
	}
}

// After the deadline a body stream OnTimeout set is never sent, so no header field may describe it: the answer to HEAD
// names no length the GET would not send (RFC 9110 Section 8.6), a 206 does not go out without its range (Section
// 15.3.7), and the default body is not labeled with a coding (Section 8.4).
func Test_Timeout_OnTimeoutDroppedStreamHeaders(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		method     string
		header     string
		value      string
		body       string
		length     []string
		size       int
		status     int
		wantStatus int
	}{
		"HEAD sized":   {method: fiber.MethodHead, size: 5, status: fiber.StatusAccepted, wantStatus: fiber.StatusAccepted},
		"HEAD chunked": {method: fiber.MethodHead, size: -1, status: fiber.StatusAccepted, wantStatus: fiber.StatusAccepted},
		"range": {
			method: fiber.MethodGet, size: 5, status: fiber.StatusPartialContent, header: fiber.HeaderContentRange, value: "bytes 0-4/10",
			wantStatus: fiber.StatusServiceUnavailable, length: []string{"19"}, body: fiber.ErrServiceUnavailable.Message,
		},
		"coding": {
			method: fiber.MethodGet, size: 5, status: fiber.StatusOK, header: fiber.HeaderContentEncoding, value: "br",
			wantStatus: fiber.StatusServiceUnavailable, length: []string{"19"}, body: fiber.ErrServiceUnavailable.Message,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			defer close(release)
			app := fiber.New()
			app.Get("/", New(func(fiber.Ctx) error { <-release; return nil }, Config{
				Timeout: 20 * time.Millisecond,
				OnTimeout: func(c fiber.Ctx) error {
					if tc.header != "" {
						c.Set(tc.header, tc.value)
					}
					return c.Status(tc.status).SendStream(strings.NewReader("hello"), tc.size)
				},
			}))

			resp := apptest.Do(t, app, apptest.Req(tc.method, "/"))
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.Equal(t, tc.length, resp.Header.Values(fiber.HeaderContentLength))
			require.Empty(t, resp.TransferEncoding)
			require.Empty(t, resp.Header.Get(fiber.HeaderContentRange))
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Equal(t, tc.body, apptest.Body(t, resp))
		})
	}
}

// A file OnTimeout sends after the handler returned a timeout error answers HEAD as it answers GET (RFC 9110
// Section 9.3.2), although the file server leaves no body on the response to HEAD.
func Test_Timeout_OnTimeoutFileHEAD(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", New(func(fiber.Ctx) error { return context.DeadlineExceeded }, Config{
		Timeout:   20 * time.Second,
		OnTimeout: func(c fiber.Ctx) error { return c.SendFile("config.go") },
	}))

	get := apptest.Expect(t, app, "/", fiber.StatusOK)
	head := apptest.Expect(t, app, apptest.Req(fiber.MethodHead, "/"), fiber.StatusOK)
	require.Equal(t, get.Header.Get(fiber.HeaderContentLength), head.Header.Get(fiber.HeaderContentLength))
}

// The handler given up on keeps the connection and may still write to it (c.End, a hijack), so the timeout
// response is the last one on it: a late write must not answer the next request.
func Test_Timeout_ClosesConnection(t *testing.T) {
	t.Parallel()
	const secret = "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nsecret"
	hijack := func(late bool) func(<-chan struct{}, chan<- error) any {
		return func(answered <-chan struct{}, wrote chan<- error) any {
			return func(w http.ResponseWriter, _ *http.Request) {
				if late {
					<-answered
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					wrote <- err
					return
				}
				go func() {
					<-answered
					_, err := io.WriteString(conn, secret)
					wrote <- err
				}()
			}
		}
	}
	for name, handler := range map[string]func(answered <-chan struct{}, wrote chan<- error) any{
		"hijacked late":    hijack(true),
		"hijacked in time": hijack(false),
		"ended late": func(answered <-chan struct{}, wrote chan<- error) any {
			return func(c fiber.Ctx) error {
				<-answered
				c.Response().SetBodyString("secret")
				wrote <- c.End()
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			answered, wrote := make(chan struct{}), make(chan error, 1)
			app := fiber.New()
			app.Use(New(func(c fiber.Ctx) error { return c.Next() }, Config{Timeout: 50 * time.Millisecond}))
			// keeps the chain past the deadline when the handler returns before it
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				<-answered
				return err
			})
			app.Get("/slow", handler(answered, wrote))

			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := io.WriteString(conn, "GET /slow HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
			require.True(t, resp.Close)
			require.Equal(t, fiber.ErrServiceUnavailable.Message, apptest.Body(t, resp))
			rest, err := io.ReadAll(br)
			require.NoError(t, err)
			require.Empty(t, rest)
			close(answered)
			require.Error(t, apptest.Recv(t, wrote, 5*time.Second, "the handler did not use the connection"))
		})
	}
}

// Test_Timeout_EndsResponse pins that a timeout breaks off the stream that c.End is sending, also while that has nothing to send, and
// that the client gets the timeout response if nothing of the stream was sent yet.
func Test_Timeout_EndsResponse(t *testing.T) {
	t.Parallel()
	behind := func(http2 bool) func(*testing.T, *fiber.App) (string, *http.Client) {
		return func(t *testing.T, app *fiber.App) (string, *http.Client) {
			t.Helper()
			srv := httptest.NewUnstartedServer(adaptor.FiberApp(app))
			srv.EnableHTTP2 = http2
			srv.StartTLS()
			t.Cleanup(srv.Close)
			return srv.URL, srv.Client()
		}
	}
	for name, serve := range map[string]func(*testing.T, *fiber.App) (string, *http.Client){
		"HTTP/2": func(t *testing.T, app *fiber.App) (string, *http.Client) {
			t.Helper()
			return apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
		},
		"FiberApp, HTTP/1.1": behind(false),
		"FiberApp, HTTP/2":   behind(true),
	} {
		for _, sent := range []string{"sent", ""} {
			t.Run(name+", "+sent, func(t *testing.T) {
				t.Parallel()
				quiet, stream := io.Pipe()
				ended, app := make(chan error, 1), fiber.New()
				app.Get("/", New(func(c fiber.Ctx) error {
					ended <- errors.Join(c.SendStream(io.MultiReader(strings.NewReader(sent), quiet)), c.End())
					return nil
				}, Config{Timeout: 100 * time.Millisecond}))
				url, client := serve(t, app)
				client.Timeout = 5 * time.Second
				resp, err := client.Get(url) //nolint:noctx // the client has a timeout
				require.NoError(t, err)
				// conventions:ignore body-read: that the server cut it short is what the test is about
				body, err := io.ReadAll(resp.Body)
				if sent == "" {
					require.NoError(t, err)
					require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
				} else {
					require.Error(t, err)
					require.NotErrorIs(t, err, context.DeadlineExceeded, "the stream went on")
					require.Equal(t, sent, string(body))
				}
				require.NoError(t, errors.Join(resp.Body.Close(), stream.Close()))
				require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "End did not return"), net.ErrClosed)
			})
		}
	}
}

// Test_Timeout_ContextOfAStream pins that the context a handler had lasts for the stream that it returned in time, which is read
// once the handler is done, and ends with that. So does the one of a handler whose stream another route has replaced.
func Test_Timeout_ContextOfAStream(t *testing.T) {
	t.Parallel()
	contexts := make(chan context.Context, 2)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		if c.Path() == "/" {
			c.Path("/other")
			return errors.Join(err, c.RestartRouting())
		}
		if !ctxcopy.Omits(c.Locals(endKey{})) {
			t.Error("a copy of the request would keep it")
		}
		return err
	})
	app.Get("/*", New(func(c fiber.Ctx) error {
		ctx := c.Context()
		contexts <- ctx
		return c.SendStreamWriter(func(w *bufio.Writer) { fmt.Fprint(w, ctx.Err()) })
	}, Config{Timeout: time.Minute}))
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "<nil>")
	for range 2 {
		apptest.Recv(t, apptest.Recv(t, contexts, time.Second).Done(), 5*time.Second, "the context goes on")
	}
}

// Test_Timeout_Locals pins that the middleware in front can read the locals and the context of a request that timed out, while the
// handler that was given up on stores some, and the other way round. It takes the race detector to fail.
func Test_Timeout_Locals(t *testing.T) {
	t.Parallel()
	use := func(c fiber.Ctx, name string) {
		for i := range 100 {
			fiber.StoreInContext(c, name+strconv.Itoa(i), i)
			c.Locals("other")
			c.Value("other")
			c.Context()
		}
	}
	answered, done := make(chan struct{}), make(chan struct{})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		close(answered)
		use(c, "front")
		return err
	})
	app.Get("/", New(func(c fiber.Ctx) error {
		defer close(done)
		<-answered
		use(c, "late")
		return nil
	}, Config{Timeout: 10 * time.Millisecond}))
	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	apptest.Recv(t, done, 5*time.Second)
}

// Test_Timeout_EndToSlowClient pins that a response without a stream, which its handler has finished in time, arrives whole if the
// client takes it only after that.
func Test_Timeout_EndToSlowClient(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", New(func(c fiber.Ctx) error { return errors.Join(c.SendString("ended"), c.End()) }, Config{Timeout: 20 * time.Millisecond}))
	server, client := net.Pipe()
	fctx := new(fasthttp.RequestCtx)
	fctx.Init2(server, nil, false)
	served := make(chan struct{})
	go func() { defer close(served); app.Handler()(fctx) }()
	time.Sleep(100 * time.Millisecond)
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	require.NoError(t, err)
	require.Equal(t, "ended", apptest.Body(t, resp))
	apptest.Recv(t, served, 5*time.Second)
}

// Test_Timeout_EndToStalledClient pins that a response with a body stream is cut off if the client takes nothing of it, nor of the
// response in front of it, which the server has held back. It takes the race detector to tell whether the server goes on too early.
func Test_Timeout_EndToStalledClient(t *testing.T) {
	t.Parallel()
	const request = " HTTP/1.1\r\nHost: app.example\r\n\r\n"
	for name, requests := range map[string]string{"alone": "GET /" + request, "pipelined": "GET /first" + request + "GET /" + request} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, ended, served := fiber.New(), make(chan error, 1), make(chan error, 1)
			app.Get("/first", func(c fiber.Ctx) error { return c.SendString("first") })
			app.Get("/", New(func(c fiber.Ctx) error {
				ended <- errors.Join(c.SendStream(strings.NewReader("ended")), c.End())
				return nil
			}, Config{Timeout: 20 * time.Millisecond}))
			app.Handler() // has the server call the app
			server, client := net.Pipe()
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			go func() { served <- app.Server().ServeConn(server) }()
			_, err := io.WriteString(client, requests)
			require.NoError(t, err)
			require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "the timeout waits for the client"), net.ErrClosed)
			require.ErrorIs(t, apptest.Recv(t, served, 5*time.Second), io.ErrClosedPipe)
		})
	}
}

// Test_Timeout_FastHTTPRouteHandlerReturnsWhileTheAnswerIsWritten pins that a fasthttp route handler that returns
// while timeout.New is answering for its request (OnTimeout still runs, the answer is not written yet) does not read
// the timeout response unordered with that write, and leaves the request line alone, as for a handler timeout.New
// gave up on: under -race either is a data race. The line has no reader here, since the timeout docs call a read
// after Next racy.
func Test_Timeout_FastHTTPRouteHandlerReturnsWhileTheAnswerIsWritten(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(func(c fiber.Ctx) error { return c.Next() }, Config{
		Timeout:   20 * time.Millisecond,
		OnTimeout: func(fiber.Ctx) error { time.Sleep(150 * time.Millisecond); return nil },
	}))
	// a request line that differs from the routed path: it is put back once the handler returned, unless abandoned
	app.Get("/*", fasthttp.RequestHandler(func(*fasthttp.RequestCtx) { time.Sleep(60 * time.Millisecond) }))
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, "GET /%70ub/x?q=1 HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	response, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(response), "503 Service Unavailable")
}

// fasthttp panics releasing a refused request's RequestCtx that holds a timeout response, so a timeout.New registered
// with Use runs on a RequestCtx of its own there, and the refused request is answered with the timeout response.
func Test_Timeout_RefusedRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	timedOut := make(chan error, 1)
	app.Use("/slow", New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		timedOut <- c.Context().Err()
		return c.Context().Err()
	}, Config{Timeout: 20 * time.Millisecond}))
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, "GET /slow HTTP/1.1\r\nHost: example.com\r\nContent-Length: 99999999\r\n\r\n")
	require.NoError(t, err)
	response, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(response), "503 Service Unavailable")
	require.ErrorIs(t, apptest.Recv(t, timedOut, time.Second, "the handler did not time out"), context.DeadlineExceeded)
}

// A timeout of a copy of the request must not count as the request's own: fasthttp would reuse the RequestCtx that the
// handler still runs on.
func Test_Timeout_CopyCtx(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	release := make(chan struct{})
	defer close(release)
	copied := make(chan error, 1)
	onCopy := New(func(fiber.Ctx) error {
		<-release // if it returned at its deadline, it could still win over the timeout
		return nil
	}, Config{Timeout: time.Millisecond})
	app.Get("/", New(func(c fiber.Ctx) error {
		k := fiber.CopyCtx(c)
		cc, done := k.Ctx()
		copied <- onCopy(cc)
		done()
		k.Release()
		<-release
		return nil
	}, Config{Timeout: 100 * time.Millisecond}))

	fctx := new(fasthttp.RequestCtx)
	fctx.Request.SetRequestURI("/")
	app.Handler()(fctx)
	require.ErrorIs(t, apptest.Recv(t, copied, time.Second, "the copy did not time out"), fiber.ErrServiceUnavailable)
	require.NotNil(t, fctx.LastTimeoutErrorResponse())
}

// readCounter is a watcher that counts the reads by name. It looks for the endpoint of a request, as openapi.Learn does.
type readCounter struct{ atomic.Int64 }

func (*readCounter) Bind(fiber.Ctx, int, requestwatch.Bind)          {}
func (r *readCounter) Read(c fiber.Ctx, _ requestwatch.Read)         { c.Endpoint(); r.Add(1) }
func (*readCounter) Encode(c fiber.Ctx, _ any, _ *requestwatch.Note) { c.Endpoint() }
func (*readCounter) Respond(c fiber.Ctx, _ *requestwatch.Note)       { c.Endpoint() }

// Test_Timeout_WatchedWhileTheHandlerRunsOn pins that an abandoned handler and the middleware in front of it can read a
// request at the same time while the app has a watcher, which is not told about their reads. If this breaks, the race
// detector fails the test.
func Test_Timeout_WatchedWhileTheHandlerRunsOn(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var reads readCounter
	requestwatch.Attach[fiber.Ctx](app, &reads)
	running := make(chan struct{})
	readLate := func(c fiber.Ctx) {
		for range 20 {
			fiber.Params[int](c, "late") // reading a parameter is no data race itself
		}
	}
	app.Use("/:late", func(c fiber.Ctx) error {
		err := c.Next()
		<-running
		readLate(c)
		return err
	}, New(func(c fiber.Ctx) error { return c.Next() }, Config{Timeout: time.Millisecond}))
	app.Get("/:late", func(c fiber.Ctx) error {
		<-c.Context().Done()
		for !c.IsAbandoned() {
			time.Sleep(time.Microsecond)
		}
		running <- struct{}{}
		readLate(c)
		return nil
	})
	for range 50 {
		apptest.Expect(t, app, "/7", fiber.StatusServiceUnavailable)
	}
	require.Zero(t, reads.Load())
}

// Test_Timeout_WatchedWhileRoutingGoesOn pins that a middleware can send the request to another route after a timeout
// while the app has a watcher, whatever the abandoned handler did before and still does. If this breaks, the race
// detector fails the test.
func Test_Timeout_WatchedWhileRoutingGoesOn(t *testing.T) {
	t.Parallel()
	for name, routeOn := range map[string]func(c fiber.Ctx) error{
		"with Next":         fiber.Ctx.Next,
		"with another path": func(c fiber.Ctx) error { c.Path("/other"); return c.RestartRouting() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, done := fiber.New(), make(chan struct{})
			requestwatch.Attach[fiber.Ctx](app, &readCounter{})
			app.Use("/slow", func(c fiber.Ctx) error {
				if c.Next() != nil {
					return routeOn(c)
				}
				return nil
			}, New(func(c fiber.Ctx) error {
				defer close(done)
				c.Query("page")
				err := c.JSON("early")
				for !c.IsAbandoned() {
					time.Sleep(time.Millisecond)
				}
				return errors.Join(err, c.JSON("late"))
			}, Config{Timeout: 20 * time.Millisecond}))
			app.Get("/:any", func(fiber.Ctx) error { <-done; return nil })
			apptest.Expect(t, app, "/slow", fiber.StatusServiceUnavailable)
		})
	}
}

// The race detector fails this test if a Next of the handler that was given up on puts the parameters back.
func Test_Timeout_ParamsAfterLateNext(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	timedOut := make(chan struct{})
	var finished atomic.Bool
	app.Use("/:tenant", func(c fiber.Ctx) error {
		err := c.Next()
		close(timedOut)
		for !finished.Load() {
			if c.Params("tenant") != "acme" {
				return errUnrelated
			}
		}
		return err
	})
	app.Get("/:tenant/slow", New(func(c fiber.Ctx) error {
		<-timedOut
		time.Sleep(5 * time.Millisecond) // lets the middleware read the parameters
		defer finished.Store(true)
		return c.Next()
	}, Config{Timeout: time.Millisecond}))

	fctx := new(fasthttp.RequestCtx)
	fctx.Request.SetRequestURI("/acme/slow")
	app.Handler()(fctx)
	require.True(t, finished.Load())
}

// Test_Timeout_ErrorHandlerRestart_LateNestedRestart pins that a late nested
// RestartRouting from a timed-out handler inside an ErrorHandler restart does
// not race with the outer RestartRouting's deferred cleanup of the run count.
func Test_Timeout_ErrorHandlerRestart_LateNestedRestart(t *testing.T) {
	t.Parallel()
	lateRestartErr := make(chan error, 1)
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			if c.Path() == "/submit" {
				c.Path("/render-error")
				if c.RestartRouting() == nil {
					return nil
				}
			}
			return fiber.DefaultErrorHandler(c, err)
		},
	})
	app.Use("/render-error", New(func(c fiber.Ctx) error {
		c.Path("/slow")
		return c.RestartRouting()
	}, Config{Timeout: 10 * time.Millisecond}))
	app.Post("/slow", func(c fiber.Ctx) error {
		for !c.IsAbandoned() {
			time.Sleep(time.Millisecond)
		}
		c.Path("/error")
		err := c.RestartRouting()
		lateRestartErr <- err
		return err
	})
	app.Post("/submit", func(fiber.Ctx) error { return fiber.ErrInternalServerError })
	app.Get("/error", func(c fiber.Ctx) error { return c.SendString("error page") })

	fctx := new(fasthttp.RequestCtx)
	fctx.Request.Header.SetMethod(fiber.MethodPost)
	fctx.Request.SetRequestURI("/submit")
	app.Handler()(fctx)

	require.ErrorIs(t, apptest.Recv(t, lateRestartErr, time.Second, "late nested restart did not execute"), fiber.ErrNotFound)
	timeoutResp := fctx.LastTimeoutErrorResponse()
	require.NotNil(t, timeoutResp)
	require.Equal(t, fiber.StatusServiceUnavailable, timeoutResp.StatusCode())
}

// Test_Timeout_KeepsTheHeaderInFront pins that the 503 has the header fields that were set in front, such as the ID of the request or
// those of cors, but none of the handler's and none that describe another body, by default as with an OnTimeout that only returns it.
// If a cookie cannot be encrypted, it goes without, and the error is told.
func Test_Timeout_KeepsTheHeaderInFront(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	onTimeout := func(fiber.Ctx) error { return fiber.ErrServiceUnavailable }
	for name, tc := range map[string]struct {
		onTimeout fiber.Handler
		err       error // of the encryption
		cookies   int
	}{
		"default": {cookies: 1}, "default, fails": {err: errUnrelated},
		"OnTimeout": {onTimeout: onTimeout, cookies: 1}, "OnTimeout, fails": {onTimeout: onTimeout, err: errUnrelated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				if !errors.Is(err, fiber.ErrServiceUnavailable) || errors.Is(err, errUnrelated) != (tc.err != nil) {
					t.Errorf("c.Next returned %v", err)
				}
				return err
			}, encryptcookie.New(encryptcookie.Config{
				Key: encryptcookie.GenerateKey(32), Encryptor: func(string, string, string) (string, error) { return "encrypted", tc.err },
			}), func(c fiber.Ctx) error {
				c.Set(fiber.HeaderXRequestID, "id")
				c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
				c.Set(fiber.HeaderContentEncoding, "gzip")
				c.Cookie(&fiber.Cookie{Name: "front", Value: "plain"})
				return c.Next()
			})
			app.Get("/", New(func(c fiber.Ctx) error {
				c.Set("X-Handler", "secret")
				<-release
				return nil
			}, Config{Timeout: 10 * time.Millisecond, OnTimeout: tc.onTimeout}))
			resp := apptest.ExpectBody(t, app, "/", fiber.StatusServiceUnavailable, fiber.ErrServiceUnavailable.Message)
			require.Equal(t, "id", resp.Header.Get(fiber.HeaderXRequestID))
			require.Equal(t, fiber.MIMETextPlainCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Empty(t, resp.Header.Get("X-Handler"))
			require.Len(t, resp.Cookies(), tc.cookies)
			for _, cookie := range resp.Cookies() {
				require.Equal(t, "encrypted", cookie.Value)
			}
		})
	}
}

// Test_Timeout_EncryptsCookies pins that the cookies of the answer of OnTimeout are encrypted by an encryptcookie in front,
// which the answer does not come back to, and those set in front of the timeout.New by one behind it, which was done with the
// header of the handler. If that fails, OnTimeout answers without them.
func Test_Timeout_EncryptsCookies(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	set := func(c fiber.Ctx, name string) { c.Cookie(&fiber.Cookie{Name: name, Value: "plain"}) }
	for name, tc := range map[string]struct {
		err      error
		want     map[string]string
		isBehind bool
	}{
		"in front":      {want: map[string]string{"early": "encrypted", "late": "encrypted"}},
		"behind":        {isBehind: true, want: map[string]string{"early": "encrypted", "late": "plain"}},
		"behind, fails": {isBehind: true, err: errUnrelated, want: map[string]string{"late": "plain"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			encrypt := encryptcookie.New(encryptcookie.Config{
				Key: encryptcookie.GenerateKey(32), Encryptor: func(string, string, string) (string, error) { return "encrypted", tc.err },
			})
			app := fiber.New()
			if !tc.isBehind {
				app.Use(encrypt)
			}
			app.Use(func(c fiber.Ctx) error { set(c, "early"); return c.Next() })
			onTimeout := func(c fiber.Ctx) error { set(c, "late"); return c.SendString("late") }
			if tc.isBehind {
				app.Use(New(func(c fiber.Ctx) error { return c.Next() }, Config{Timeout: time.Minute, OnTimeout: onTimeout}), encrypt)
				app.Get("/", func(fiber.Ctx) error { return context.DeadlineExceeded })
			} else {
				app.Get("/", New(func(fiber.Ctx) error { <-release; return nil }, Config{Timeout: 10 * time.Millisecond, OnTimeout: onTimeout}))
			}
			got := map[string]string{}
			for _, cookie := range apptest.ExpectBody(t, app, "/", fiber.StatusOK, "late").Cookies() {
				got[cookie.Name] = cookie.Value
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_Timeout_EncryptorPanics pins that OnTimeout answers a 500 without cookies if an Encryptor panics on one of them. The one
// that this encryptcookie excepts goes as well: the one in front has yet to encrypt it, and the answer does not come by there.
func Test_Timeout_EncryptorPanics(t *testing.T) {
	t.Parallel()
	release, key := make(chan struct{}), encryptcookie.GenerateKey(32)
	t.Cleanup(func() { close(release) })
	app := fiber.New()
	app.Use(encryptcookie.New(encryptcookie.Config{Key: key}), encryptcookie.New(encryptcookie.Config{
		Key: key, Except: []string{"open"}, Encryptor: func(string, string, string) (string, error) { panic("boom") },
	}))
	app.Get("/", New(func(fiber.Ctx) error { <-release; return nil }, Config{Timeout: 10 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "open", Value: "plain"})
		c.Cookie(&fiber.Cookie{Name: "secret", Value: "plain"})
		return nil
	}}))
	require.Empty(t, apptest.Expect(t, app, "/", fiber.StatusInternalServerError).Cookies())
}

// Test_Timeout_OnTimeoutIsOfTheSameRequest pins that the context of OnTimeout has the ID and the start time of the request
// that timed out, for its log lines and metrics.
func Test_Timeout_OnTimeoutIsOfTheSameRequest(t *testing.T) {
	t.Parallel()
	type request struct {
		start time.Time
		text  string
		id    uint64
	}
	of := func(c fiber.Ctx) request { return request{id: c.ID(), start: c.StartTime(), text: c.String()} }
	seen, elapsed := make(chan request, 2), make(chan time.Duration, 1)
	// Held until the test ends: a handler that returned at the deadline could win the race with it.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		if elapsed := c.Elapsed(); elapsed < 20*time.Millisecond { // while the handler may still store locals
			return fmt.Errorf("elapsed: %v", elapsed)
		}
		return err
	})
	app.Get("/", New(func(c fiber.Ctx) error {
		seen <- of(c)
		c.Locals("key", "value")
		<-release
		return nil
	}, Config{Timeout: 20 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
		elapsed <- c.Elapsed()
		seen <- of(c)
		return c.SendStatus(fiber.StatusGatewayTimeout)
	}}))
	apptest.Expect(t, app, "/", fiber.StatusGatewayTimeout)
	handled, timedOut := apptest.Recv(t, seen, time.Second), apptest.Recv(t, seen, time.Second)
	require.Equal(t, handled, timedOut)
	require.GreaterOrEqual(t, apptest.Recv(t, elapsed, time.Second), 20*time.Millisecond)
}

// The error of OnTimeout is read after it has returned, also by the middleware in front, and may be a view of its ctx.
func Test_Timeout_OnTimeoutErrorKeepsItsText(t *testing.T) {
	t.Parallel()
	for name, app := range map[string]*fiber.App{"default": fiber.New(), "custom": newCustomCtxApp()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			errs := make(chan error, 1)
			app.Use("/reports", func(c fiber.Ctx) error {
				err := c.Next()
				errs <- err
				return err
			})
			app.Get("/reports/:id", New(untilDeadline, Config{
				Timeout:   5 * time.Millisecond,
				OnTimeout: func(c fiber.Ctx) error { return fiber.NewError(fiber.StatusGatewayTimeout, c.Path()) },
			}))
			for range 5 {
				apptest.ExpectBody(t, app, "/reports/mallory", fiber.StatusGatewayTimeout, "/reports/mallory")
				err := apptest.Recv(t, errs, 5*time.Second)
				for range 20 {
					apptest.Expect(t, app, "/invites/a1b2c3d", fiber.StatusNotFound)
				}
				require.EqualError(t, err, "/reports/mallory")
			}
		})
	}
}

// What OnTimeout stores is closed as after any other request, and what was stored in front of it only once, with that request.
func Test_Timeout_OnTimeoutLocalsAreClosed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		onTimeout fiber.Handler
		status    int
	}{
		"returns": {status: fiber.StatusGatewayTimeout, onTimeout: func(fiber.Ctx) error { return fiber.ErrGatewayTimeout }},
		"panics":  {status: fiber.StatusInternalServerError, onTimeout: func(fiber.Ctx) error { panic("boom") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			closed, release := make(chan string, 10), make(chan struct{})
			store := func(c fiber.Ctx, key, value string) {
				c.Locals(key, apptest.Closer(func() { closed <- value }))
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				store(c, "front", "front")
				store(c, "replaced", "front") // closed by nobody once it is replaced, in any request
				return c.Next()
			})
			app.Get("/", New(func(fiber.Ctx) error { <-release; return nil }, Config{
				Timeout: 5 * time.Millisecond,
				OnTimeout: func(c fiber.Ctx) error {
					store(c, "own", "own")
					c.Locals("panics", apptest.Closer(func() { panic("boom") }))
					return tc.onTimeout(c)
				},
			}))
			apptest.Expect(t, app, "/", tc.status)
			require.Equal(t, "own", apptest.Recv(t, closed, 5*time.Second))
			require.Never(t, func() bool { return len(closed) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
			close(release)
			require.Equal(t, "front", apptest.Recv(t, closed, 5*time.Second))
			require.Equal(t, "front", apptest.Recv(t, closed, 5*time.Second))
			require.Empty(t, closed)
		})
	}
}

// A net/http handler that takes the connection over in OnTimeout closes none of the request's locals.
func Test_Timeout_OnTimeoutHijackLeavesTheLocals(t *testing.T) {
	t.Parallel()
	closed, release := make(chan struct{}, 10), make(chan struct{})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("front", apptest.Closer(func() { closed <- struct{}{} }))
		return c.Next()
	})
	app.Get("/", New(func(fiber.Ctx) error { <-release; return nil }, Config{
		Timeout: 5 * time.Millisecond,
		OnTimeout: adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			assert.NoError(t, err)
			assert.NoError(t, conn.Close())
		}),
	}))
	conn := apptest.Dial(t, apptest.Serve(t, app))
	_, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	require.NoError(t, err)
	_, err = io.ReadAll(conn)
	require.NoError(t, err)
	require.Never(t, func() bool { return len(closed) > 0 }, 50*time.Millisecond, 5*time.Millisecond, "closed while the handler runs")
	close(release)
	apptest.Recv(t, closed, 5*time.Second)
	require.Never(t, func() bool { return len(closed) > 0 }, 50*time.Millisecond, 5*time.Millisecond, "closed twice")
}

// pooledLocal is a local that the request returns to a pool.
type pooledLocal struct{ io.Closer }

func (pooledLocal) CtxCopyOmits() bool { return true }

// OnTimeout finds the locals as they were when the handler started, whatever the handler does to them.
func Test_Timeout_OnTimeoutLocalsAreItsOwn(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Domain(":tenant.example.com").Get("/", func(c fiber.Ctx) error {
		c.Locals("host", c.Get(fiber.HeaderHost))
		c.Locals("pooled", pooledLocal{apptest.Closer(func() {})})
		return c.Next()
	}, New(func(c fiber.Ctx) error {
		copy(c.Request().Header.Peek(fiber.HeaderHost), "rewritten")
		c.Request().URI().SetHost("rewritten.example.com")
		<-c.Context().Done()
		return nil
	}, Config{Timeout: 5 * time.Millisecond, OnTimeout: func(c fiber.Ctx) error {
		return c.SendString(fmt.Sprint(c.Locals("host"), " ", fiber.DomainParam(c, "tenant"), " ", c.Locals("pooled")))
	}}))
	apptest.ExpectBody(t, app, "http://alice.example.com/", fiber.StatusOK, "alice.example.com alice <nil>")
}

// OnTimeout finds the locals of a handler that returned a timeout error, so a cache in front must not give its response to others.
func Test_Timeout_OnTimeoutIsAsPersonalAsTheHandler(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		handler, onTimeout func(c fiber.Ctx)
		control, vary      string
		cached             bool
	}{
		"private": {handler: func(c fiber.Ctx) { c.Set(fiber.HeaderCacheControl, "private") }, control: "private", vary: "Origin"},
		"cookie":  {handler: func(c fiber.Ctx) { c.Cookie(&fiber.Cookie{Name: "session", Value: "1"}) }, vary: "Origin"},
		"vary":    {handler: func(c fiber.Ctx) { c.Vary(fiber.HeaderCookie) }, vary: "Origin, Cookie"},
		"locals":  {handler: func(fiber.Ctx) {}, vary: "Origin"},
		"made public": {
			handler:   func(c fiber.Ctx) { c.Set(fiber.HeaderCacheControl, "private") },
			onTimeout: func(c fiber.Ctx) { c.Set(fiber.HeaderCacheControl, "public, max-age=60") },
			control:   "public, max-age=60", vary: "Origin", cached: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(cache.New())
			app.Use(func(c fiber.Ctx) error { c.Vary(fiber.HeaderOrigin); return c.Next() })
			app.Get("/", New(func(c fiber.Ctx) error {
				tc.handler(c)
				c.Locals("user", utils.CopyString(c.Get("X-User")))
				return context.DeadlineExceeded
			}, Config{Timeout: time.Minute, OnTimeout: func(c fiber.Ctx) error {
				if tc.onTimeout != nil {
					tc.onTimeout(c)
				}
				return c.SendString("page of " + fiber.Locals[string](c, "user"))
			}}))

			resp := apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-User", "alice")), fiber.StatusOK, "page of alice")
			require.Equal(t, tc.control, resp.Header.Get(fiber.HeaderCacheControl))
			require.Equal(t, tc.vary, resp.Header.Get(fiber.HeaderVary))
			want := "page of bob"
			if tc.cached {
				want = "page of alice"
			}
			apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-User", "bob")), fiber.StatusOK, want)
		})
	}
}

// The handler that was given up on may still write to the connection, also when a fasthttp handler answers while OnTimeout runs.
func Test_Timeout_FastHTTPAnswerClosesConnection(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	answered := make(chan struct{})
	app.Get("/", New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		time.Sleep(20 * time.Millisecond) // OnTimeout runs
		c.RequestCtx().TimeoutError("fasthttp")
		close(answered)
		return nil
	}, Config{Timeout: 5 * time.Millisecond, OnTimeout: func(fiber.Ctx) error { <-answered; return nil }}))

	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	reply, err := io.ReadAll(conn) // ends as the server closes the connection
	require.NoError(t, err)
	require.Contains(t, string(reply), "fasthttp")
	require.Contains(t, string(reply), "Connection: close")
}
