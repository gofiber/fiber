package nexthook

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeCtx struct{ Ctx }

// An accessor stays for the rest of the process, in which go test -count runs the tests several times. So what Of
// returns without one is read before the first run, and every run installs an accessor that returns first.
var (
	uninstalled = Of("a context")
	first       = &fakeCtx{}
)

func Test_SetAccessor(t *testing.T) {
	t.Parallel()
	require.Nil(t, uninstalled, "nothing is known before package fiber installs its accessor")

	SetAccessor(nil)
	SetAccessor(func(c any) Ctx {
		if c == nil {
			return nil
		}
		return first
	})
	require.Same(t, first, Of("a context"), "a nil accessor is ignored")
	require.Nil(t, Of(nil), "the accessor gets the context")

	SetAccessor(func(any) Ctx { return &fakeCtx{} })
	require.Same(t, first, Of("a context"), "the first accessor stays")
}
