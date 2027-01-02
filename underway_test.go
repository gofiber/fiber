package fiber

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/underway"
)

// The notes of a request are found from every context that stands for it, and are gone for the next one.
func Test_Underway(t *testing.T) {
	t.Parallel()
	underway.SetAccessor(func(any) *underway.Notes { return nil }) // the accessor that init installed stays
	c, middleware := apptest.CtxAs[*DefaultCtx](t, New()), new(int)
	underway.Of(c).Set(middleware, 1)
	require.Equal(t, uint8(1), underway.Of(struct{ Ctx }{c}).Get(middleware))
	require.Zero(t, underway.Of("not a context").Get(middleware))

	c.Reset(&fasthttp.RequestCtx{})
	require.Zero(t, underway.Of(c).Get(middleware))
}
