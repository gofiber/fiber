package csrf

import (
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/require"
)

// Token storage before the handler receives the request context, so a
// deadline set upstream reaches the storage driver.
func Test_CSRF_Storage_Uses_Request_Context(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	storage.HonorContext = true
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(storagetest.MarkedCanceled("deadline"))
		return c.Next()
	})
	app.Use(New(Config{Storage: storage}))
	var calls int
	app.Get("/", func(c fiber.Ctx) error {
		calls++
		return c.SendString("ok")
	})
	apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
	require.Equal(t, 0, calls)
	sets := storage.Calls(storagetest.OpSet)
	require.NotEmpty(t, sets)
	require.Equal(t, "deadline", sets[0].Marker)
	require.True(t, sets[0].Canceled)
}
