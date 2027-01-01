package requesthold

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_Lend_OnCopy pins that a request with the user values of another, as OnTimeout of timeout.New has them, keeps a list of its own:
// the handler that was given up on may add to the first one meanwhile.
func Test_Lend_OnCopy(t *testing.T) {
	t.Parallel()
	ctx, other := new(fasthttp.RequestCtx), new(fasthttp.RequestCtx)
	pool := io.NopCloser(nil)
	Lend(ctx, "pool", pool)
	ctx.VisitUserValuesAll(func(key, value any) { other.SetUserValue(key, value) })
	Lend(other, "another", io.NopCloser(nil))
	require.Len(t, lentOf(ctx).loans, 1)
	require.True(t, IsLent(ctx, "pool", pool))
	require.False(t, IsLent(other, "pool", pool))
}
