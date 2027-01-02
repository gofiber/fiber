package routematch

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_SetLastParam pins that the function is installed once: nothing can replace what fiber has set.
func Test_SetLastParam(t *testing.T) {
	t.Parallel()
	SetLastParam(nil)
	for _, value := range []string{"first", "second"} {
		SetLastParam(func(any) (string, bool) { return value, true })
	}
	value, ok := LastParam(nil)
	require.True(t, ok)
	require.Equal(t, "first", value)
}
