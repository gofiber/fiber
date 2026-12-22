package ctxcopy

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type requestLocal struct{}

func (requestLocal) CtxCopyOmits() {}

func Test_Omits(t *testing.T) {
	t.Parallel()
	require.True(t, Omits(requestLocal{}))
	require.False(t, Omits("plain"))
	require.False(t, Omits(nil))
}
