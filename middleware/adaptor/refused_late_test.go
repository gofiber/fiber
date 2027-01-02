package adaptor

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
)

// A net/http handler that flushed can hand the request on when the middleware in front has returned: no route runs then either.
func Test_FiberApp_RefusedRequest_HandedOnLate(t *testing.T) {
	t.Parallel()
	ran := make(chan string, 4)
	inner := fiber.New()
	inner.Use(func(c fiber.Ctx) error { ran <- "use"; return c.Next() })
	inner.Post("/", func(fiber.Ctx) error { ran <- "route"; return nil })

	returned, done := make(chan struct{}), make(chan struct{})
	app := fiber.New(fiber.Config{BodyLimit: 16, ErrorHandler: func(c fiber.Ctx, err error) error {
		close(returned)
		return fiber.DefaultErrorHandler(c, err)
	}})
	app.Use(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		http.NewResponseController(w).Flush() //nolint:errcheck // what the client gets is not the point
		<-returned
		FiberApp(inner)(w, r)
	})
	req := apptest.Req(fiber.MethodPost, "/")
	req.Body, req.ContentLength = io.NopCloser(strings.NewReader(strings.Repeat("x", 64))), 64
	_, err := app.Test(req)
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	apptest.Recv(t, done, 10*time.Second)
	require.Equal(t, "use", apptest.Recv(t, ran, 10*time.Second))
	require.Empty(t, ran)
}
