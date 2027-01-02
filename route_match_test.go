package fiber

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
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

// Test_LastParam_ChangedPath reads the path the request has now and leaves Params alone.
func Test_LastParam_ChangedPath(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/files/:dir/*", func(c Ctx) error {
		value, matches := routematch.LastParam(c)
		assert.Equal(t, "a.txt", value)
		assert.True(t, matches)

		c.Path("/files/docs/b/c.txt")
		value, matches = routematch.LastParam(c)
		assert.Equal(t, "b/c.txt", value)
		assert.True(t, matches)
		assert.Equal(t, "a.txt", c.Params("*"))

		c.Path("/other")
		value, matches = routematch.LastParam(c)
		assert.Empty(t, value)
		assert.False(t, matches)
		return c.SendStatus(StatusNoContent)
	})
	res := apptest.Do(t, app, apptest.Req(MethodGet, "/files/docs/a.txt"))
	require.Equal(t, StatusNoContent, res.StatusCode)
}
