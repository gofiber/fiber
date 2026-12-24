package combine_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/combine"
)

// eachChain calls measure with the server's handler of an app and a request to it, for each chain that is measured.
// "stacked" has the handlers of "all" on the route itself, without this package.
func eachChain(tb testing.TB, measure func(name string, handler fasthttp.RequestHandler, fctx *fasthttp.RequestCtx)) {
	tb.Helper()
	refused := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderWWWAuthenticate, `Basic realm="Restricted"`)
		return c.SendStatus(fiber.StatusUnauthorized)
	}
	bothRefuse, bothPass := []fiber.Handler{refused, refused}, []fiber.Handler{pass, pass}
	for _, chain := range []struct {
		name     string
		handlers []any
		status   int
	}{
		{name: "stacked", handlers: []any{pass, pass}, status: fiber.StatusOK},
		{name: "all", handlers: []any{combine.All(bothPass...)}, status: fiber.StatusOK},
		{name: "any, first passes", handlers: []any{combine.Any(pass, refused)}, status: fiber.StatusOK},
		{name: "any, second passes", handlers: []any{combine.Any(refused, pass)}, status: fiber.StatusOK},
		{name: "any, none passes", handlers: []any{combine.Any(bothRefuse...)}, status: fiber.StatusUnauthorized},
		{name: "nested", handlers: []any{combine.Any(refused, combine.All(bothPass...))}, status: fiber.StatusOK},
	} {
		app := fiber.New()
		app.Get("/", chain.handlers[0], append(chain.handlers[1:], grant)...)
		handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
		fctx.Request.SetRequestURI("/")
		handler(fctx)
		require.Equal(tb, chain.status, fctx.Response.StatusCode())
		measure(chain.name, handler, fctx)
	}
}

func Benchmark_Combine(b *testing.B) {
	eachChain(b, func(name string, handler fasthttp.RequestHandler, fctx *fasthttp.RequestCtx) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				fctx.Response.Reset()
				handler(fctx)
			}
		})
	})
}

// Not parallel: apptest.FewestAllocs runs testing.AllocsPerRun, which panics in a parallel test.
func Test_DoesNotAllocate(t *testing.T) {
	eachChain(t, func(name string, handler fasthttp.RequestHandler, fctx *fasthttp.RequestCtx) {
		require.Zero(t, apptest.FewestAllocs(200, 1, func() {
			fctx.Response.Reset()
			handler(fctx)
		}), name)
	})
}
