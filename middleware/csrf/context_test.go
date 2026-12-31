package csrf

import (
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/require"
)

func Test_CSRF_StorageReceivesRequestContext(t *testing.T) {
	t.Parallel()
	store := &storagetest.Memory{HonorContext: true}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(storagetest.MarkedCanceled("req"))
		return c.Next()
	})
	app.Use(New(Config{Storage: store}))

	called := false
	app.Get("/", func(c fiber.Ctx) error {
		called = true
		return c.SendString("ok")
	})

	apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
	require.False(t, called)

	calls := store.Calls(storagetest.OpSet)
	require.NotEmpty(t, calls)
	require.Equal(t, "req", calls[0].Marker)
	require.True(t, calls[0].Canceled)
}
