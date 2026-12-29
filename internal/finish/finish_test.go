package finish

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/freshness"
)

// Test_Response pins that Response leaves a 205 without its content and the length of it, a 412 or a 416 that
// freshness.Mark recorded without its freshness, and any other response as it is, and that Needed reports the statuses
// it acts on.
func Test_Response(t *testing.T) {
	t.Parallel()
	const fresh = "public, max-age=60"
	for _, tc := range []struct {
		name, body, length, cacheControl string // what goes out
		status                           int
		needed                           bool
		connect                          bool
	}{
		{name: "205", status: fasthttp.StatusResetContent, needed: true, cacheControl: fresh},
		{name: "412", status: fasthttp.StatusPreconditionFailed, needed: true, body: "content", length: "7"},
		{name: "416", status: fasthttp.StatusRequestedRangeNotSatisfiable, needed: true, body: "content", length: "7"},
		{name: "200", status: fasthttp.StatusOK, body: "content", length: "7", cacheControl: fresh},
		{name: "200 to CONNECT", status: fasthttp.StatusOK, connect: true, needed: true, cacheControl: fresh},
		{name: "404 to CONNECT", status: fasthttp.StatusNotFound, connect: true, body: "content", length: "7", cacheControl: fresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ctx fasthttp.RequestCtx
			ctx.SetStatusCode(tc.status)
			ctx.Response.Header.Set(fasthttp.HeaderCacheControl, fresh)
			ctx.Response.Header.SetContentLength(len("content"))
			ctx.Response.SetBodyString("content")
			freshness.Mark(&ctx) // what a refusal of SendFile, the static or the etag middleware carries
			require.Equal(t, tc.needed, Needed(tc.status, tc.connect))
			Response(&ctx, tc.connect)
			require.Equal(t, tc.body, string(ctx.Response.Body()))
			require.Equal(t, tc.length, string(ctx.Response.Header.Peek(fasthttp.HeaderContentLength)))
			require.Equal(t, tc.cacheControl, string(ctx.Response.Header.Peek(fasthttp.HeaderCacheControl)))
		})
	}
}
