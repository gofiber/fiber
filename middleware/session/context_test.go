package session

import (
	"context"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/require"
)

func Test_Session_ReadReceivesRequestContext(t *testing.T) {
	t.Parallel()
	mem := &storagetest.Memory{HonorContext: true}
	store := NewStore(Config{Storage: mem})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(storagetest.MarkedCanceled("req"))
		return c.Next()
	})

	var gotErr error
	app.Get("/", func(c fiber.Ctx) error {
		_, gotErr = store.Get(c)
		return gotErr
	})

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "session_id=test-id"))
	apptest.Expect(t, app, req, fiber.StatusInternalServerError)
	require.ErrorIs(t, gotErr, context.Canceled)

	calls := mem.Calls(storagetest.OpGet)
	require.NotEmpty(t, calls)
	require.Equal(t, storagetest.OpGet, calls[0].Op)
	require.Equal(t, "req", calls[0].Marker)
	require.True(t, calls[0].Canceled)
}
