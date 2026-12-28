package session

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/require"
)

// The session lookup before the handler receives the request context, so a
// deadline set upstream reaches the storage driver.
func Test_Session_Lookup_Uses_Request_Context(t *testing.T) {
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
	req := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
	req.AddCookie(&http.Cookie{Name: "session_id", Value: "deadline-session"})
	apptest.Expect(t, app, req, fiber.StatusInternalServerError)
	require.Equal(t, 0, calls)
	gets := storage.Calls(storagetest.OpGet)
	require.NotEmpty(t, gets)
	require.Equal(t, "deadline", gets[0].Marker)
	require.True(t, gets[0].Canceled)
}
