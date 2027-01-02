package fiber

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/routematch"
)

// Test_LastParam_NoRoute pins that nothing matches for a context without a route, or one that leads to no DefaultCtx.
func Test_LastParam_NoRoute(t *testing.T) {
	t.Parallel()
	for _, c := range []any{nil, &DefaultCtx{}} {
		value, matches := routematch.LastParam(c)
		require.Empty(t, value)
		require.False(t, matches)
	}
}
