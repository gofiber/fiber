package ctxcopy

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type requestLocal struct{ omits bool }

func (l requestLocal) CtxCopyOmits() bool { return l.omits }

func Test_Omits(t *testing.T) {
	t.Parallel()
	require.True(t, Omits(requestLocal{omits: true}))
	require.False(t, Omits(requestLocal{}))
	require.False(t, Omits("plain"))
	require.False(t, Omits(nil))
}
