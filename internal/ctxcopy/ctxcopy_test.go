package ctxcopy

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type copyConn struct{ net.Conn }

func (copyConn) CtxCopyConn() {}

func Test_Is(t *testing.T) {
	t.Parallel()
	var plain fasthttp.RequestCtx
	require.False(t, Is(&plain))

	var copied fasthttp.RequestCtx
	copied.Init2(copyConn{}, nil, false)
	require.True(t, Is(&copied))
}

type requestLocal struct{ omits bool }

func (l requestLocal) CtxCopyOmits() bool { return l.omits }

func Test_Omits(t *testing.T) {
	t.Parallel()
	require.True(t, Omits(requestLocal{omits: true}))
	require.False(t, Omits(requestLocal{}))
	require.False(t, Omits("plain"))
	require.False(t, Omits(nil))
}
