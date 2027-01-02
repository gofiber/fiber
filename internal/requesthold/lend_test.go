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

// Test_IsLent pins that a value is known under each key that fasthttp takes for the one it was lent under: the request keeps the key
// of a value that was there before.
func Test_IsLent(t *testing.T) {
	t.Parallel()
	ctx, pool := new(fasthttp.RequestCtx), io.NopCloser(nil)
	ctx.SetUserValue("pool", "its own")
	Lend(ctx, string([]byte("pool")), pool)
	ctx.VisitUserValuesAll(func(key, value any) { require.Equal(t, key == "pool", IsLent(ctx, key, value)) })
	require.False(t, IsLent(ctx, "pool", io.NopCloser(nil)))
}
