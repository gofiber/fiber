package precondition

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const modified = "Thu, 02 Jan 2020 03:04:05 GMT"

// addLines adds lines, name and value in turn, to the request header of ctx and returns ctx.
func addLines(ctx *fasthttp.RequestCtx, lines ...string) *fasthttp.RequestCtx {
	for i := 0; i < len(lines); i += 2 {
		ctx.Request.Header.Add(lines[i], lines[i+1])
	}
	return ctx
}

func Test_Wrap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		seen      string // the If-Modified-Since the file server is run with
		lines     []string
		lowerCase bool // names are stored as the peer sent them
	}{
		{name: "neither field"},
		{name: "date alone", lines: []string{fasthttp.HeaderIfModifiedSince, modified}, seen: modified},
		{name: "tag alone", lines: []string{fasthttp.HeaderIfNoneMatch, `"a"`}},
		{name: "tag and date", lines: []string{fasthttp.HeaderIfNoneMatch, `"a"`, fasthttp.HeaderIfModifiedSince, modified}},
		{name: "date and tag", lines: []string{fasthttp.HeaderIfModifiedSince, modified, fasthttp.HeaderIfNoneMatch, `W/"a", "b"`}},
		{name: "wildcard and date", lines: []string{fasthttp.HeaderIfNoneMatch, "*", fasthttp.HeaderIfModifiedSince, modified}},
		{
			name: "tag on a later line", lines: []string{
				fasthttp.HeaderIfNoneMatch, "", fasthttp.HeaderIfNoneMatch, `"a"`, fasthttp.HeaderIfModifiedSince, modified,
			},
		},
		// A field line without a value names no tag to judge by.
		{name: "empty tag field and date", lines: []string{fasthttp.HeaderIfNoneMatch, "", fasthttp.HeaderIfModifiedSince, modified}, seen: modified},
		{
			name: "tag field as the peer spelled it", lowerCase: true,
			lines: []string{"if-none-match", `"a"`, fasthttp.HeaderIfModifiedSince, modified},
		},
		{
			name: "date alone, names as the peer spelled them", lowerCase: true,
			lines: []string{fasthttp.HeaderIfModifiedSince, modified, "accept", "*/*"}, seen: modified,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			if tc.lowerCase {
				ctx.Request.Header.DisableNormalizing()
			}
			addLines(ctx, tc.lines...)
			var before fasthttp.RequestHeader
			ctx.Request.Header.CopyTo(&before)

			ran := false
			Wrap(func(ctx *fasthttp.RequestCtx) {
				ran = true
				require.Equal(t, tc.seen, string(ctx.Request.Header.Peek(fasthttp.HeaderIfModifiedSince)))
			}, !tc.lowerCase)(ctx)

			require.True(t, ran)
			// The rest of the chain reads the request as it arrived.
			for name, value := range before.All() {
				require.Contains(t, ctx.Request.Header.PeekAll(string(name)), value, "%s", name)
			}
			require.Equal(t, before.Len(), ctx.Request.Header.Len())
		})
	}
}

func Test_Wrap_RestoresDateAfterPanic(t *testing.T) {
	t.Parallel()
	ctx := addLines(&fasthttp.RequestCtx{}, fasthttp.HeaderIfNoneMatch, `"a"`, fasthttp.HeaderIfModifiedSince, modified)

	require.PanicsWithValue(t, "file server", func() {
		Wrap(func(*fasthttp.RequestCtx) { panic("file server") }, true)(ctx)
	})
	require.Equal(t, modified, string(ctx.Request.Header.Peek(fasthttp.HeaderIfModifiedSince)))
}
