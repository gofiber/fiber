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

// Test_InChain_Clone pins that a copy of the mark keeps what it said when it was copied.
func Test_InChain_Clone(t *testing.T) {
	t.Parallel()
	ctx := &fasthttp.RequestCtx{}
	require.False(t, InChain(ctx))

	refusal := Mark(ctx, fasthttp.ErrBodyTooLarge)
	require.False(t, InChain(ctx))
	refusal.SetInChain(true)
	clone := refusal.CtxCopyClone()
	refusal.SetInChain(false)
	require.False(t, InChain(ctx))

	ctx.SetUserValue(key{}, clone)
	require.True(t, InChain(ctx))
	require.Same(t, fasthttp.ErrBodyTooLarge, Err(ctx))
}
