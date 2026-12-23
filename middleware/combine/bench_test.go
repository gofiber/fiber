package combine_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/combine"
)

// chains returns the routes to measure. "stacked" lists the handlers of "all" on the route, without this package.
func chains() []struct {
	name     string
	handlers []any
	status   int
} {
	refused := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderWWWAuthenticate, basic)
		return c.SendStatus(fiber.StatusUnauthorized)
	}
	return []struct {
		name     string
		handlers []any
		status   int
	}{
		{name: "stacked", handlers: []any{pass, pass}, status: fiber.StatusOK},
		{name: "all", handlers: []any{combine.All(twice(pass)...)}, status: fiber.StatusOK},
		{name: "any, first passes", handlers: []any{combine.Any(pass, refused)}, status: fiber.StatusOK},
		{name: "any, second passes", handlers: []any{combine.Any(refused, pass)}, status: fiber.StatusOK},
		{name: "any, none passes", handlers: []any{combine.Any(twice(refused)...)}, status: fiber.StatusUnauthorized},
		{name: "nested", handlers: []any{combine.Any(refused, combine.All(twice(pass)...))}, status: fiber.StatusOK},
	}
}

// newRequest returns the server's handler of an app whose only route runs handlers, and a request for that route.
func newRequest(handlers []any) (fasthttp.RequestHandler, *fasthttp.RequestCtx) {
	app := fiber.New()
	app.Get("/", handlers[0], append(handlers[1:], func(c fiber.Ctx) error { return c.SendString(granted) })...)
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/")
	return app.Handler(), fctx
}

func Benchmark_Combine(b *testing.B) {
	for _, bc := range chains() {
		b.Run(bc.name, func(b *testing.B) {
			handler, fctx := newRequest(bc.handlers)
			b.ReportAllocs()
			for b.Loop() {
				fctx.Response.Reset()
				handler(fctx)
			}
			require.Equal(b, bc.status, fctx.Response.StatusCode())
		})
	}
}

// Not parallel: testing.AllocsPerRun panics in a parallel test. The lowest count of many single runs is what matters,
// since a sync.Pool drops values at random under the race detector.
func Test_DoesNotAllocate(t *testing.T) {
	for _, tc := range chains() {
		handler, fctx := newRequest(tc.handlers)
		fewest := testing.AllocsPerRun(1, func() { handler(fctx) })
		for range 200 {
			fewest = min(fewest, testing.AllocsPerRun(1, func() {
				fctx.Response.Reset()
				handler(fctx)
			}))
		}
		require.Equal(t, tc.status, fctx.Response.StatusCode())
		require.Zero(t, fewest, tc.name)
	}
}
