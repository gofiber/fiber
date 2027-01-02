package errorreplay

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_Mark(t *testing.T) {
	t.Parallel()
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("other", true)
	require.False(t, Active(ctx))
	require.NoError(t, Err(ctx))

	Mark(ctx, fasthttp.ErrBodyTooLarge)
	require.True(t, Active(ctx))
	require.Same(t, fasthttp.ErrBodyTooLarge, Err(ctx))

	require.Equal(t, true, ctx.UserValue("other"), "other user values are kept")

	ctx.ResetUserValues()
	require.False(t, Active(ctx))
}
