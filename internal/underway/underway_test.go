package underway

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_Notes(t *testing.T) {
	t.Parallel()
	var n Notes
	first, second := new(int), new(int) // two that equal each other
	require.Zero(t, n.Get(first))

	n.Set(first, 1)
	n.Set(second, 2)
	n.Set(first, 3)
	require.Equal(t, []uint8{3, 2}, []uint8{n.Get(first), n.Get(second)})

	n.Clear()
	require.Zero(t, n.Get(first))
}

// Package fiber is not part of this test, so no accessor is installed yet. Its own tests cover what comes after that.
func Test_SetAccessor(t *testing.T) {
	t.Parallel()
	SetAccessor(nil)
	require.Zero(t, Of(nil).Get(new(int)))
}
