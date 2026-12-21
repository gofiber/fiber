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
