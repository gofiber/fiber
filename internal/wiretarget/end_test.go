package wiretarget

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_TimeoutAnswer_Begin_StateChanged pins that a timeout.New which finds a stream finished, or cut off by another one, as its
// grace ends, still waits until the response is recorded, or the writer of the server is free.
func Test_TimeoutAnswer_Begin_StateChanged(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		over  func(e *End) chan struct{}
		state int32
	}{
		"finished": {state: endFinished, over: func(e *End) chan struct{} { return e.done }},
		"cut off":  {state: endCut, over: func(e *End) chan struct{} { return e.wrote }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				e := &End{isStream: true, wrote: make(chan struct{}), done: make(chan struct{})}
				e.state.Store(tc.state)
				answer, hasBegun := &TimeoutAnswer{end: e}, false
				go func() {
					answer.Begin(new(fasthttp.RequestCtx))
					hasBegun = true
					answer.Mu.Unlock()
				}()
				time.Sleep(2 * endGrace)
				synctest.Wait()
				require.False(t, hasBegun)
				close(tc.over(e))
				synctest.Wait()
				require.True(t, hasBegun)
			})
		})
	}
}

// A timeout.New and the app in front of a fasthttp.TimeoutHandler can both replace its response. The one that comes second
// gets the response that the request holds, or it takes that for one of a handler nothing tells the end of.
func Test_CloseAfterTimeout_ReplacedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := new(fasthttp.RequestCtx)
	ctx.TimeoutError("late")
	late := ctx.LastTimeoutErrorResponse()

	closing := CloseAfterTimeout(ctx, late)
	require.NotSame(t, late, closing)
	require.True(t, closing.ConnectionClose())
	require.Same(t, closing, CloseAfterTimeout(ctx, late))
	require.Same(t, closing, ctx.LastTimeoutErrorResponse())
}
