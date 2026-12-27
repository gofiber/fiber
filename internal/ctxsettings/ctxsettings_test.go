package ctxsettings

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Package fiber is not part of this test, so no accessor is installed yet. Its own tests cover what comes after that.
func Test_SetAccessor(t *testing.T) {
	t.Parallel()
	SetAccessor(nil)
	require.Nil(t, accessor, "a nil accessor is ignored")
}
