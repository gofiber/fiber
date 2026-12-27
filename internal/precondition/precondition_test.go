package precondition

import (
	"bytes"
	"net/http"
	"testing"
	"time"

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

// The If-None-Match of a request is judged against the tag set ahead, whether it also carries a date or not (RFC 9110
// §13.1.2).
func Test_Wrap_IfNoneMatchJudgesTagSetAhead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		ahead     string   // the ETag set ahead of the file server
		method    string   // GET when empty
		span      string   // the Range, none when empty
		lines     []string // the If-None-Match lines, sent alone and with an If-Modified-Since that holds
		status    int      // the status set ahead, 200 when zero
		want      int
		missing   bool
		lowerCase bool
	}{
		{name: "tag set ahead", ahead: `"a"`, lines: []string{`"a"`}, want: fasthttp.StatusNotModified},
		{name: "weak, in a list", ahead: `"a"`, lines: []string{`"b", W/"a"`}, want: fasthttp.StatusNotModified},
		{name: "on a later line", ahead: `"a"`, lines: []string{`"b"`, `"a"`}, want: fasthttp.StatusNotModified},
		{name: "wildcard", ahead: `"a"`, lines: []string{"*"}, want: fasthttp.StatusNotModified},
		{name: "range", ahead: `"a"`, lines: []string{`"a"`}, span: "bytes=0-3", want: fasthttp.StatusNotModified},
		// The tag comes before the Range (§13.2.2).
		{name: "range past the end", ahead: `"a"`, lines: []string{`"a"`}, span: "bytes=5-", want: fasthttp.StatusNotModified},
		{name: "another tag, range past the end", ahead: `"a"`, lines: []string{`"b"`}, span: "bytes=5-", want: fasthttp.StatusRequestedRangeNotSatisfiable},
		{name: "peer spelling", ahead: `"a"`, lines: []string{`"a"`}, lowerCase: true, want: fasthttp.StatusNotModified},
		{name: "another tag", ahead: `"a"`, lines: []string{`"b"`}, want: fasthttp.StatusOK},
		{name: "no tag set ahead", lines: []string{`"a"`}, want: fasthttp.StatusOK},
		{name: "missing file", ahead: `"a"`, lines: []string{`"a"`}, missing: true, want: fasthttp.StatusNotFound},
		{name: "HEAD", ahead: `"a"`, lines: []string{`"a"`}, method: fasthttp.MethodHead, want: fasthttp.StatusNotModified},
		// A 304 answers a GET or a HEAD only (§13.1.2): another method has acted by the time its file is sent.
		{name: "POST", ahead: `"a"`, lines: []string{`"a"`}, method: fasthttp.MethodPost, want: fasthttp.StatusOK},
		{name: "DELETE, wildcard", ahead: `"a"`, lines: []string{"*"}, method: fasthttp.MethodDelete, want: fasthttp.StatusOK},
		// The conditions are about a response that would be successful (§13.2.1).
		{name: "error status set ahead", ahead: `"a"`, lines: []string{`"a"`}, status: fasthttp.StatusNotFound, want: fasthttp.StatusOK},
	} {
		for name, date := range map[string]string{" alone": "", " and date": modified} {
			t.Run(tc.name+name, func(t *testing.T) {
				t.Parallel()
				ctx := &fasthttp.RequestCtx{}
				if tc.status != 0 {
					ctx.Response.SetStatusCode(tc.status)
				}
				if tc.method != "" {
					ctx.Request.Header.SetMethod(tc.method)
				}
				name := fasthttp.HeaderIfNoneMatch
				if tc.lowerCase {
					ctx.Request.Header.DisableNormalizing()
					name = "if-none-match"
				}
				for _, line := range tc.lines {
					addLines(ctx, name, line)
				}
				if date != "" {
					addLines(ctx, fasthttp.HeaderIfModifiedSince, date)
				}
				if tc.span != "" {
					addLines(ctx, fasthttp.HeaderRange, tc.span)
				}
				if tc.ahead != "" {
					ctx.Response.Header.Set(fasthttp.HeaderETag, tc.ahead)
				}

				Wrap((&fileServer{missing: tc.missing}).serve, !tc.lowerCase)(ctx)

				require.Equal(t, tc.want, ctx.Response.StatusCode())
				if tc.want == fasthttp.StatusNotModified {
					require.Empty(t, ctx.Response.Body())
					require.Equal(t, tc.ahead, string(ctx.Response.Header.Peek(fasthttp.HeaderETag)))
				}
			})
		}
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

const (
	earlier = "Wed, 01 Jan 2020 03:04:05 GMT"
	later   = "Fri, 03 Jan 2020 03:04:05 GMT"
)

// fileServer stands for fasthttp's, as far as the conditions go: it misses a file that is not there, answers 304
// to an If-Modified-Since that is not before modified, 206 to a Range and 416 to one past the end of the file, and sends the whole file otherwise.
type fileServer struct {
	seen     [][]string // the fields of partial each call was run with
	missing  bool
	replaced bool // the file is replaced by a newer one once the first call has read it
	empty    bool // the file has no content
}

func (f *fileServer) serve(ctx *fasthttp.RequestCtx) {
	header := &ctx.Request.Header
	var seen []string
	for _, name := range partial {
		if len(header.Peek(name)) > 0 {
			seen = append(seen, name)
		}
	}
	f.seen = append(f.seen, seen)

	date, err := fasthttp.ParseHTTPDate(header.Peek(fasthttp.HeaderIfModifiedSince))
	switch {
	case f.missing:
		ctx.Response.SetStatusCode(fasthttp.StatusNotFound)
	case err == nil && !date.Before(modifiedAt):
		ctx.Response.Reset()
		ctx.Response.SetStatusCode(fasthttp.StatusNotModified)
	case f.replaced && len(f.seen) > 1:
		ctx.Response.Header.Set(fasthttp.HeaderLastModified, later)
		ctx.Response.SetStatusCode(fasthttp.StatusPartialContent)
		ctx.Response.SetBodyString("part of the newer file")
	default:
		ctx.Response.Header.Set(fasthttp.HeaderLastModified, modified)
		ctx.Response.SetStatusCode(fasthttp.StatusOK)
		ctx.Response.SetBodyString("whole")
		if f.empty {
			// As fasthttp's file server does, it streams the file, of the length it declares.
			ctx.Response.SetBodyStream(bytes.NewReader(nil), 0)
		}
		switch string(header.Peek(fasthttp.HeaderRange)) {
		case "":
		case "bytes=5-":
			ctx.Response.SetStatusCode(fasthttp.StatusRequestedRangeNotSatisfiable)
			ctx.Response.ResetBody()
		default:
			ctx.Response.SetStatusCode(fasthttp.StatusPartialContent)
			ctx.Response.SetBodyString("part")
		}
		// As fasthttp's file server does, it reads no file for a HEAD, and sends only the length.
		if ctx.IsHead() {
			n := len(ctx.Response.Body())
			ctx.Response.ResetBody()
			ctx.Response.SkipBody = true
			ctx.Response.Header.SetContentLength(n)
		}
	}
}

var modifiedAt = time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)

func Test_Wrap_IfMatchAndIfUnmodifiedSince(t *testing.T) {
	t.Parallel()
	const (
		match = fasthttp.HeaderIfMatch
		since = fasthttp.HeaderIfUnmodifiedSince
		byRng = fasthttp.HeaderRange
	)
	for _, tc := range []struct {
		name      string
		method    string
		tag       string // the ETag set ahead of the file server
		body      string
		lines     []string
		calls     int
		status    int
		ahead     int // the status set ahead of the file server
		missing   bool
		replaced  bool
		deferred  bool
		left      bool // the file is sent and the condition left to the caller, see Left
		empty     bool // the file has no content
		lowerCase bool // names are stored as the peer sent them
	}{
		// If-Unmodified-Since, against the date of the file.
		{name: "date of the file", lines: []string{since, modified}, status: 200, body: "whole", calls: 1},
		{name: "later date", lines: []string{since, later}, status: 200, body: "whole", calls: 1},
		{name: "earlier date", lines: []string{since, earlier}, status: 412, calls: 1},
		{name: "earlier date and a range", lines: []string{since, earlier, byRng, "bytes=0-3"}, status: 412, calls: 1},
		{name: "date of the file and a range", lines: []string{since, modified, byRng, "bytes=0-3"}, status: 206, body: "part", calls: 2},
		{
			name: "date of the file and a range, the file replaced in between", replaced: true,
			lines: []string{since, modified, byRng, "bytes=0-3"}, status: 412, calls: 2,
		},
		{
			name:  "date of the file, then not modified since",
			lines: []string{since, modified, fasthttp.HeaderIfModifiedSince, modified}, status: 304, calls: 2,
		},
		{
			name: "date of the file, then the tag", tag: `"a"`,
			lines: []string{since, modified, fasthttp.HeaderIfNoneMatch, `"a"`}, status: 304, calls: 1,
		},
		{
			name: "date of the file, then another tag", tag: `"a"`,
			lines: []string{since, modified, fasthttp.HeaderIfNoneMatch, `"b"`}, status: 200, body: "whole", calls: 1,
		},
		{
			name: "date of the file and a range, then the tag", tag: `"a"`,
			lines: []string{since, modified, byRng, "bytes=0-3", fasthttp.HeaderIfNoneMatch, `"a"`}, status: 304, calls: 1,
		},
		{
			name: "date of the file and a range past the end, then the tag", tag: `"a"`,
			lines: []string{since, modified, byRng, "bytes=5-", fasthttp.HeaderIfNoneMatch, `"a"`}, status: 304, calls: 1,
		},
		{
			name: "date of the file and a range, then the tag, the file replaced after", tag: `"a"`, replaced: true,
			lines: []string{since, modified, byRng, "bytes=0-3", fasthttp.HeaderIfNoneMatch, `"a"`}, status: 304, calls: 1,
		},
		{name: "earlier date comes before the tag", tag: `"a"`, lines: []string{since, earlier, fasthttp.HeaderIfNoneMatch, `"a"`}, status: 412, calls: 1},
		{name: "earlier date comes before not modified since", lines: []string{since, earlier, fasthttp.HeaderIfModifiedSince, modified}, status: 412, calls: 1},
		{name: "earlier date in the RFC 850 form", lines: []string{since, "Wednesday, 01-Jan-20 03:04:05 GMT"}, status: 412, calls: 1},
		{name: "no date", lines: []string{since, "yesterday"}, status: 200, body: "whole", calls: 1},
		{name: "a list of dates", lines: []string{since, earlier + ", " + earlier}, status: 200, body: "whole", calls: 1},
		{name: "earlier date for a file that is not there", lines: []string{since, earlier}, missing: true, status: 404, calls: 1},
		{name: "earlier date on a HEAD", method: fasthttp.MethodHead, lines: []string{since, earlier}, status: 412, calls: 1},
		{name: "earlier date as the peer spelled the name", lowerCase: true, lines: []string{"if-unmodified-since", earlier}, status: 412, calls: 1},

		// If-Match, against the entity tag set ahead.
		{name: "wildcard", lines: []string{match, "*"}, status: 200, body: "whole", calls: 1},
		{name: "wildcard for a file that is not there", lines: []string{match, "*"}, missing: true, status: 404, calls: 1},
		{name: "tag where the response has none", lines: []string{match, `"a"`}, status: 412, calls: 1},
		{name: "tag where the response has none, and a range", lines: []string{match, `"a"`, byRng, "bytes=0-3"}, status: 412, calls: 1},
		{name: "tag for a file that is not there", lines: []string{match, `"a"`}, missing: true, status: 404, calls: 1},
		{name: "the tag", tag: `"a"`, lines: []string{match, `"a"`}, status: 200, body: "whole", calls: 1},
		{name: "the tag and a range", tag: `"a"`, lines: []string{match, `"a"`, byRng, "bytes=0-3"}, status: 206, body: "part", calls: 1},
		{name: "one of the tags", tag: `"a"`, lines: []string{match, `"b", "a"`}, status: 200, body: "whole", calls: 1},
		{name: "the tag on a later line", tag: `"a"`, lines: []string{match, `"b"`, match, `"a"`}, status: 200, body: "whole", calls: 1},
		{name: "another tag", tag: `"a"`, lines: []string{match, `"b"`}, status: 412, calls: 1},
		{name: "weak tag in the field", tag: `"a"`, lines: []string{match, `W/"a"`}, status: 412, calls: 1},
		{name: "weak tag on the response", tag: `W/"a"`, lines: []string{match, `"a"`}, status: 412, calls: 1},
		{name: "another tag as the peer spelled the name", lowerCase: true, tag: `"a"`, lines: []string{"if-match", `"b"`}, status: 412, calls: 1},

		// The lines of If-Match are one list: an empty element is skipped, and a wildcard sent twice counts once.
		{name: "wildcard, then an empty line", lines: []string{match, "*", match, ""}, status: 200, body: "whole", calls: 1},
		{name: "wildcard on two lines", lines: []string{match, "*", match, "*"}, status: 200, body: "whole", calls: 1},
		{name: "an empty line, then the wildcard", lines: []string{match, "", match, "*"}, status: 200, body: "whole", calls: 1},
		{
			name: "an empty line, then the wildcard, as the peer spelled the name", lowerCase: true,
			lines: []string{"if-match", "", "if-match", "*"}, status: 200, body: "whole", calls: 1,
		},
		{name: "wildcard beside another tag", tag: `"a"`, lines: []string{match, "*", match, `"b"`}, status: 412, calls: 1},

		// If-Unmodified-Since is ignored beside an If-Match, and a line without a value is none.
		{name: "the tag beside an earlier date", tag: `"a"`, lines: []string{match, `"a"`, since, earlier}, status: 200, body: "whole", calls: 1},
		{name: "wildcard beside an earlier date", lines: []string{match, "*", since, earlier}, status: 200, body: "whole", calls: 1},
		{name: "empty tag field beside an earlier date", lines: []string{match, "", since, earlier}, status: 412, calls: 1},

		// A tag made of the response once the handlers returned is left to the one that makes it.
		{name: "deferred tag", deferred: true, lines: []string{match, `"a"`}, status: 200, body: "whole", calls: 1, left: true},
		{
			name: "deferred tag and a range", deferred: true, lines: []string{match, `"a"`, byRng, "bytes=0-3"},
			status: 200, body: "whole", calls: 1, left: true,
		},
		{name: "deferred, but the response has a tag", deferred: true, tag: `"b"`, lines: []string{match, `"a"`}, status: 412, calls: 1},
		// The file server reads no file for a HEAD, so a deferred one is served the file a GET is, to be tagged.
		{
			name: "deferred tag on a HEAD", method: fasthttp.MethodHead, deferred: true,
			lines: []string{match, `"a"`}, status: 200, body: "whole", calls: 1, left: true,
		},
		{
			name: "deferred tag and a date on a HEAD", method: fasthttp.MethodHead, deferred: true,
			lines:  []string{match, `"a"`, fasthttp.HeaderIfModifiedSince, modified},
			status: 200, body: "whole", calls: 1, left: true,
		},
		{
			name: "the tag on a HEAD", method: fasthttp.MethodHead, tag: `"a"`,
			lines: []string{match, `"a"`}, status: 200, calls: 1,
		},
		{
			name: "deferred wildcard on a HEAD", method: fasthttp.MethodHead, deferred: true,
			lines: []string{match, "*"}, status: 200, calls: 1,
		},
		// A miss is no file the condition could be about, and leaves nothing to the caller.
		{name: "deferred tag for a file that is not there", deferred: true, missing: true, lines: []string{match, `"a"`}, status: 404, calls: 1},
		// A file without content is left to the caller too: a handler between them may give the response content, and
		// the caller refuses one it makes no tag of.
		{name: "deferred tag for an empty file", deferred: true, empty: true, lines: []string{match, `"a"`}, status: 200, calls: 1, left: true},
		{
			name: "deferred tag and a date for an empty file", deferred: true, empty: true,
			lines: []string{match, `"a"`, fasthttp.HeaderIfModifiedSince, modified}, status: 200, calls: 1, left: true,
		},
		{
			name: "deferred tag on a HEAD for an empty file", method: fasthttp.MethodHead, deferred: true, empty: true,
			lines: []string{match, `"a"`}, status: 200, calls: 1, left: true,
		},
		{name: "deferred wildcard for an empty file", deferred: true, empty: true, lines: []string{match, "*"}, status: 200, calls: 1},

		// The conditions are about a GET or HEAD that would succeed.
		{name: "another method", method: fasthttp.MethodPost, lines: []string{match, `"a"`, since, earlier}, status: 200, body: "whole", calls: 1},
		{name: "an error status set ahead", ahead: 404, lines: []string{match, `"a"`, since, earlier}, status: 200, body: "whole", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			if tc.lowerCase {
				ctx.Request.Header.DisableNormalizing()
			}
			if tc.method != "" {
				ctx.Request.Header.SetMethod(tc.method)
			}
			addLines(ctx, tc.lines...)
			method := string(ctx.Method())
			var before fasthttp.RequestHeader
			ctx.Request.Header.CopyTo(&before)
			ctx.Response.Header.Set(fasthttp.HeaderCacheControl, "private")
			if tc.tag != "" {
				ctx.Response.Header.Set(fasthttp.HeaderETag, tc.tag)
			}
			if tc.ahead != 0 {
				ctx.Response.SetStatusCode(tc.ahead)
			}
			if tc.deferred {
				Defer(ctx)
			}

			files := &fileServer{missing: tc.missing, replaced: tc.replaced, empty: tc.empty}
			Wrap(files.serve, !tc.lowerCase)(ctx)

			require.Equal(t, tc.status, ctx.Response.StatusCode())
			require.Equal(t, tc.body, string(ctx.Response.Body()))
			require.Len(t, files.seen, tc.calls)
			require.Equal(t, tc.left, Left(ctx))
			if tc.status == fasthttp.StatusPreconditionFailed {
				// The refusal says what was set ahead, and nothing of the file.
				require.Equal(t, "private", string(ctx.Response.Header.Peek(fasthttp.HeaderCacheControl)))
				require.Equal(t, tc.tag, string(ctx.Response.Header.Peek(fasthttp.HeaderETag)))
				require.Empty(t, ctx.Response.Header.Peek(fasthttp.HeaderLastModified))
				require.Empty(t, files.seen[0], "the condition is judged by the whole file")
			}
			if tc.deferred && tc.tag == "" {
				require.Empty(t, files.seen[0], "the tag is made of the whole file")
			}
			// The rest of the chain reads the request as it arrived.
			for name, value := range before.All() {
				require.Contains(t, ctx.Request.Header.PeekAll(string(name)), value, "%s", name)
			}
			require.Equal(t, before.Len(), ctx.Request.Header.Len())
			require.Equal(t, method, string(ctx.Method()))
		})
	}
}

// A HEAD the caller asked the file of, see SendForHead, reaches the file server as a GET, with whatever else the
// request selects, and is a HEAD again once it returned. Any other request reaches it as it came.
func Test_Wrap_SendForHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, want string
		asked              bool
	}{
		{name: "HEAD asked for", method: fasthttp.MethodHead, asked: true, want: fasthttp.MethodGet},
		{name: "HEAD", method: fasthttp.MethodHead, want: fasthttp.MethodHead},
		{name: "POST asked for", method: fasthttp.MethodPost, asked: true, want: fasthttp.MethodPost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.Header.Set(fasthttp.HeaderRange, "bytes=0-1")
			if tc.asked {
				SendForHead(ctx)
			}
			var seen, seenRange string
			Wrap(func(ctx *fasthttp.RequestCtx) {
				seen = string(ctx.Method())
				seenRange = string(ctx.Request.Header.Peek(fasthttp.HeaderRange))
			}, true)(ctx)
			require.Equal(t, tc.want, seen)
			require.Equal(t, "bytes=0-1", seenRange)
			require.Equal(t, tc.method, string(ctx.Method()))
		})
	}
}

func Test_Wrap_RestoresMethodAfterPanic(t *testing.T) {
	t.Parallel()
	ctx := addLines(&fasthttp.RequestCtx{}, fasthttp.HeaderIfMatch, `"a"`)
	ctx.Request.Header.SetMethod(fasthttp.MethodHead)
	Defer(ctx)

	require.PanicsWithValue(t, "file server", func() {
		Wrap(func(*fasthttp.RequestCtx) { panic("file server") }, true)(ctx)
	})
	require.True(t, ctx.IsHead())
}

func Test_Wrap_RestoresRangeAfterPanic(t *testing.T) {
	t.Parallel()
	ctx := addLines(&fasthttp.RequestCtx{}, fasthttp.HeaderIfUnmodifiedSince, modified, fasthttp.HeaderRange, "bytes=0-3")

	require.PanicsWithValue(t, "file server", func() {
		Wrap(func(*fasthttp.RequestCtx) { panic("file server") }, true)(ctx)
	})
	require.Equal(t, "bytes=0-3", string(ctx.Request.Header.Peek(fasthttp.HeaderRange)))
}

func Test_Wrap_RefusalDropsWhatDescribedAnEarlierBody(t *testing.T) {
	t.Parallel()
	ctx := addLines(&fasthttp.RequestCtx{}, fasthttp.HeaderIfUnmodifiedSince, earlier)
	ctx.Response.Header.Set(fasthttp.HeaderContentEncoding, "gzip")
	ctx.Response.Header.Set(fasthttp.HeaderLastModified, earlier)
	ctx.Response.Header.Set(fasthttp.HeaderVary, fasthttp.HeaderOrigin)

	Wrap((&fileServer{}).serve, true)(ctx)

	require.Equal(t, fasthttp.StatusPreconditionFailed, ctx.Response.StatusCode())
	require.Empty(t, ctx.Response.Header.Peek(fasthttp.HeaderContentEncoding))
	require.Empty(t, ctx.Response.Header.Peek(fasthttp.HeaderLastModified))
	require.Equal(t, fasthttp.HeaderOrigin, string(ctx.Response.Header.Peek(fasthttp.HeaderVary)))
}

func Test_Wrap_LastModifiedNotLaterThanNow(t *testing.T) {
	t.Parallel()
	start := time.Now().Truncate(time.Second)
	future := start.Add(48 * time.Hour).UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		name string
		date string // the Last-Modified the file server sends
		kept bool
	}{
		{name: "a past date", date: modified, kept: true},
		{name: "a future date", date: future},
		{name: "a past date after a future one", date: earlier, kept: true},
		{name: "a future date after a past one", date: future},
		{name: "no date", kept: true},
		{name: "no HTTP-date", date: "tomorrow", kept: true},
	} {
		// In turn: each row is served after the one before it.
		ctx := &fasthttp.RequestCtx{}
		Wrap(func(ctx *fasthttp.RequestCtx) {
			if tc.date != "" {
				ctx.Response.Header.Set(fasthttp.HeaderLastModified, tc.date)
			}
			ctx.Response.SetBodyString("whole")
		}, true)(ctx)

		sent := string(ctx.Response.Header.Peek(fasthttp.HeaderLastModified))
		require.Equal(t, "whole", string(ctx.Response.Body()), tc.name)
		if tc.kept {
			require.Equal(t, tc.date, sent, tc.name)
			continue
		}
		at, err := http.ParseTime(sent)
		require.NoError(t, err, tc.name)
		require.False(t, at.Before(start), "%s: %s is before the response", tc.name, sent)
		require.False(t, at.After(time.Now()), "%s: %s is later than now", tc.name, sent)
	}
}

func Test_Wrap_IfModifiedSinceLaterThanNow(t *testing.T) {
	t.Parallel()
	future := time.Now().Add(48 * time.Hour).UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		name string
		date string
		seen string // the If-Modified-Since the file server is run with
	}{
		{name: "a past date", date: modified, seen: modified},
		{name: "a future date", date: future},
		{name: "no HTTP-date", date: "tomorrow", seen: "tomorrow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := addLines(&fasthttp.RequestCtx{}, fasthttp.HeaderIfModifiedSince, tc.date)

			Wrap(func(ctx *fasthttp.RequestCtx) {
				require.Equal(t, tc.seen, string(ctx.Request.Header.Peek(fasthttp.HeaderIfModifiedSince)))
			}, true)(ctx)

			// The rest of the chain reads the request as it arrived.
			require.Equal(t, tc.date, string(ctx.Request.Header.Peek(fasthttp.HeaderIfModifiedSince)))
		})
	}
}

// sendsCondition runs for every file that is served, whether the header keeps its names in canonical form or as
// they were sent. Sequential: testing.AllocsPerRun panics during a parallel test.
func Test_sendsCondition_DoesNotAllocate(t *testing.T) {
	for _, tc := range []struct {
		field     string // the condition the request sends, if any
		canonical bool
		want      bool
	}{
		{canonical: true},
		{field: fasthttp.HeaderIfMatch, canonical: true, want: true},
		{field: fasthttp.HeaderIfUnmodifiedSince, canonical: true, want: true},
		{},
		{field: "if-match", want: true},
		{field: "if-unmodified-since", want: true},
	} {
		var h fasthttp.RequestHeader
		if !tc.canonical {
			h.DisableNormalizing()
		}
		h.Set(fasthttp.HeaderAccept, "text/html")
		h.Set(fasthttp.HeaderIfNoneMatch, `"v1"`)
		if tc.field != "" {
			h.Set(tc.field, `"v1"`)
		}
		require.Equal(t, tc.want, sendsCondition(&h, tc.canonical), "%+v", tc)
		require.Zero(t, testing.AllocsPerRun(100, func() { sendsCondition(&h, tc.canonical) }), "%+v", tc)
	}
}
