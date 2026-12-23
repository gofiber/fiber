package nexthook

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeCtx struct{ Ctx }

// Test_SetAccessor is sequential: it installs the accessor that every call of Of in this package uses.
//
// conventions:ignore parallel: installs package-level state
func Test_SetAccessor(t *testing.T) {
	require.Nil(t, Of("a context"), "nothing is known before package fiber installs its accessor")

	SetAccessor(nil)
	require.Nil(t, Of("a context"), "a nil accessor is ignored")

	first := &fakeCtx{}
	SetAccessor(func(c any) Ctx {
		require.Equal(t, "a context", c)
		return first
	})
	require.Same(t, first, Of("a context"))

	SetAccessor(func(any) Ctx { return &fakeCtx{} })
	require.Same(t, first, Of("a context"), "the first accessor stays")
}
