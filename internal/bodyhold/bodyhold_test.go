package bodyhold

import (
	"runtime"
	"testing"
	"weak"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type buffer [64]byte

func (*buffer) GiveBack() {}

// A response is only over once the client has read it, however slow that is. The memory of the body it replaced is not
// needed for that.
func Test_Keep_LetsTheBufferBeCollected(t *testing.T) {
	t.Parallel()
	var ctx fasthttp.RequestCtx
	b := new(buffer)
	collected := weak.Make(b)
	Keep(&ctx, "key", b)
	runtime.GC() //nolint:revive // what is tested
	require.Nil(t, collected.Value())
	require.NotNil(t, ctx.UserValue("key"))
}
