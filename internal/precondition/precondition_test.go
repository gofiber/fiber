package precondition

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
)

const modified = "Thu, 02 Jan 2020 03:04:05 GMT"

// spellings are the ways a request can spell its field names: as fasthttp files them, or as HTTP/2 and 3 send them,
// which an app that sets DisableHeaderNormalizing keeps.
var spellings = map[string]bool{"canonical": true, "lower case": false}

// newRequest returns a context whose request carries lines, name and value in turn, with the names in lower case
// unless canonical is set.
func newRequest(canonical bool, lines ...string) *fasthttp.RequestCtx { //nolint:revive // flag-parameter: see Wrap
	ctx := &fasthttp.RequestCtx{}
	if !canonical {
		ctx.Request.Header.DisableNormalizing()
	}
	for i := 0; i < len(lines); i += 2 {
		name := lines[i]
		if !canonical {
			name = strings.ToLower(name)
		}
		ctx.Request.Header.Add(name, lines[i+1])
	}
	return ctx
}

// field returns the value of the request field name, in any spelling, as fasthttp's file server reads it.
func field(ctx *fasthttp.RequestCtx, name string) string {
	return string(fieldname.First(&ctx.Request.Header, name, false))
}

func Test_Wrap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		seen  string // the If-Modified-Since the file server is run with
		lines []string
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
	} {
		for spelling, canonical := range spellings {
			t.Run(tc.name+"/"+spelling, func(t *testing.T) {
				t.Parallel()
				ctx := newRequest(canonical, tc.lines...)
				before := ctx.Request.Header.String()

				ran := false
				Wrap(func(ctx *fasthttp.RequestCtx) {
					ran = true
					require.Equal(t, tc.seen, field(ctx, fasthttp.HeaderIfModifiedSince))
				}, canonical)(ctx)

				require.True(t, ran)
				// The rest of the chain reads the request as it arrived.
				require.Equal(t, before, ctx.Request.Header.String())
			})
		}
	}
}

// The If-None-Match of a request is judged against the tag set ahead, whether it also carries a date or not (RFC 9110
// §13.1.2).
func Test_Wrap_IfNoneMatchJudgesTagSetAhead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		ahead   string   // the ETag set ahead of the file server
		method  string   // GET when empty
		span    string   // the Range, none when empty
		lines   []string // the If-None-Match lines, sent alone and with an If-Modified-Since that holds
		status  int      // the status set ahead, 200 when zero
		want    int
		missing bool
	}{
		{name: "tag set ahead", ahead: `"a"`, lines: []string{`"a"`}, want: fasthttp.StatusNotModified},
		{name: "weak, in a list", ahead: `"a"`, lines: []string{`"b", W/"a"`}, want: fasthttp.StatusNotModified},
		{name: "on a later line", ahead: `"a"`, lines: []string{`"b"`, `"a"`}, want: fasthttp.StatusNotModified},
		{name: "wildcard", ahead: `"a"`, lines: []string{"*"}, want: fasthttp.StatusNotModified},
		{name: "range", ahead: `"a"`, lines: []string{`"a"`}, span: "bytes=0-3", want: fasthttp.StatusNotModified},
		// The tag comes before the Range (§13.2.2).
		{name: "range past the end", ahead: `"a"`, lines: []string{`"a"`}, span: "bytes=5-", want: fasthttp.StatusNotModified},
		{name: "another tag, range past the end", ahead: `"a"`, lines: []string{`"b"`}, span: "bytes=5-", want: fasthttp.StatusRequestedRangeNotSatisfiable},
		{name: "another tag", ahead: `"a"`, lines: []string{`"b"`}, want: fasthttp.StatusOK},
		{name: "no tag set ahead", lines: []string{`"a"`}, want: fasthttp.StatusOK},
		{name: "wildcard, no tag set ahead", lines: []string{"*"}, want: fasthttp.StatusNotModified},
		{name: "missing file", ahead: `"a"`, lines: []string{`"a"`}, missing: true, want: fasthttp.StatusNotFound},
		{name: "HEAD", ahead: `"a"`, lines: []string{`"a"`}, method: fasthttp.MethodHead, want: fasthttp.StatusNotModified},
		// A 304 answers a GET or a HEAD only (§13.1.2): another method has acted by the time its file is sent.
		{name: "POST", ahead: `"a"`, lines: []string{`"a"`}, method: fasthttp.MethodPost, want: fasthttp.StatusOK},
		{name: "DELETE, wildcard", ahead: `"a"`, lines: []string{"*"}, method: fasthttp.MethodDelete, want: fasthttp.StatusOK},
		// The conditions are about a response that would be successful (§13.2.1).
		{name: "error status set ahead", ahead: `"a"`, lines: []string{`"a"`}, status: fasthttp.StatusNotFound, want: fasthttp.StatusOK},
	} {
		var lines []string
		for _, line := range tc.lines {
			lines = append(lines, fasthttp.HeaderIfNoneMatch, line)
		}
		if tc.span != "" {
			lines = append(lines, fasthttp.HeaderRange, tc.span)
		}
		for name, lines := range map[string][]string{
			"alone": lines, "and date": append(slices.Clone(lines), fasthttp.HeaderIfModifiedSince, modified),
		} {
			for spelling, canonical := range spellings {
				t.Run(tc.name+"/"+name+"/"+spelling, func(t *testing.T) {
					t.Parallel()
					ctx := newRequest(canonical, lines...)
					if tc.status != 0 {
						ctx.Response.SetStatusCode(tc.status)
					}
					if tc.method != "" {
						ctx.Request.Header.SetMethod(tc.method)
					}
					if tc.ahead != "" {
						ctx.Response.Header.Set(fasthttp.HeaderETag, tc.ahead)
					}

					Wrap((&fileServer{missing: tc.missing}).serve, canonical)(ctx)

					require.Equal(t, tc.want, ctx.Response.StatusCode())
					if tc.want == fasthttp.StatusNotModified {
						require.Empty(t, ctx.Response.Body())
						require.Equal(t, tc.ahead, string(ctx.Response.Header.Peek(fasthttp.HeaderETag)))
					}
				})
			}
		}
	}
}

func Test_Wrap_RestoresDateAfterPanic(t *testing.T) {
	t.Parallel()
	ctx := newRequest(true, fasthttp.HeaderIfNoneMatch, `"a"`, fasthttp.HeaderIfModifiedSince, modified)

	require.PanicsWithValue(t, "file server", func() {
		Wrap(func(*fasthttp.RequestCtx) { panic("file server") }, true)(ctx)
	})
	require.Equal(t, modified, string(ctx.Request.Header.Peek(fasthttp.HeaderIfModifiedSince)))
}

const (
	earlier = "Wed, 01 Jan 2020 03:04:05 GMT"
	later   = "Fri, 03 Jan 2020 03:04:05 GMT"
)

// fileServer stands for fasthttp's, as far as the conditions go: it misses a file that is not there, answers 412 to
// an If-Match that names a tag and to an If-Unmodified-Since, 304 to an If-Modified-Since that is not before modified,
// 206 to a Range and 416 to one past the end of the file, and sends the whole file otherwise.
type fileServer struct {
	seen     [][]string // the fields of partial each call was run with
	missing  bool
	replaced bool // the file is replaced by a newer one once the first call has read it
	empty    bool // the file has no content
}

func (f *fileServer) serve(ctx *fasthttp.RequestCtx) {
	var seen []string
	for _, name := range partial {
		if field(ctx, name) != "" {
			seen = append(seen, name)
		}
	}
	f.seen = append(f.seen, seen)

	date, err := fasthttp.ParseHTTPDate([]byte(field(ctx, fasthttp.HeaderIfModifiedSince)))
	switch {
	case f.missing:
		ctx.Response.SetStatusCode(fasthttp.StatusNotFound)
	case strings.Contains(field(ctx, fasthttp.HeaderIfMatch), `"`) || field(ctx, fasthttp.HeaderIfUnmodifiedSince) != "":
		ctx.Response.SetStatusCode(fasthttp.StatusPreconditionFailed)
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
		switch field(ctx, fasthttp.HeaderRange) {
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
		name     string
		method   string
		tag      string // the ETag set ahead of the file server
		body     string
		lines    []string
		calls    int
		status   int
		ahead    int // the status set ahead of the file server
		missing  bool
		replaced bool
		deferred bool
		left     bool // the file is sent and the condition left to the caller, see Left
		empty    bool // the file has no content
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

		// The lines of If-Match are one list: an empty element is skipped, and a wildcard sent twice counts once.
		{name: "wildcard, then an empty line", lines: []string{match, "*", match, ""}, status: 200, body: "whole", calls: 1},
		{name: "wildcard on two lines", lines: []string{match, "*", match, "*"}, status: 200, body: "whole", calls: 1},
		{name: "an empty line, then the wildcard", lines: []string{match, "", match, "*"}, status: 200, body: "whole", calls: 1},
		{name: "wildcard beside another tag", tag: `"a"`, lines: []string{match, "*", match, `"b"`}, status: 412, calls: 1},
		{
			name: "an empty line, then a deferred tag", deferred: true, lines: []string{match, "", match, `"a"`},
			status: 200, body: "whole", calls: 1, left: true,
		},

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
		{
			name: "an error status set ahead, a range and a date", ahead: 404,
			lines: []string{byRng, "bytes=0-3", fasthttp.HeaderIfModifiedSince, modified}, status: 200, body: "whole", calls: 1,
		},
	} {
		for spelling, canonical := range spellings {
			t.Run(tc.name+"/"+spelling, func(t *testing.T) {
				t.Parallel()
				ctx := newRequest(canonical, tc.lines...)
				if tc.method != "" {
					ctx.Request.Header.SetMethod(tc.method)
				}
				before := ctx.Request.Header.String()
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
				Wrap(files.serve, canonical)(ctx)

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
				require.Equal(t, before, ctx.Request.Header.String())
			})
		}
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
	ctx := newRequest(true, fasthttp.HeaderIfMatch, `"a"`)
	ctx.Request.Header.SetMethod(fasthttp.MethodHead)
	Defer(ctx)

	require.PanicsWithValue(t, "file server", func() {
		Wrap(func(*fasthttp.RequestCtx) { panic("file server") }, true)(ctx)
	})
	require.True(t, ctx.IsHead())
}

func Test_Wrap_RestoresRangeAfterPanic(t *testing.T) {
	t.Parallel()
	ctx := newRequest(true, fasthttp.HeaderIfUnmodifiedSince, modified, fasthttp.HeaderRange, "bytes=0-3")

	require.PanicsWithValue(t, "file server", func() {
		Wrap(func(*fasthttp.RequestCtx) { panic("file server") }, true)(ctx)
	})
	require.Equal(t, "bytes=0-3", string(ctx.Request.Header.Peek(fasthttp.HeaderRange)))
}

func Test_Wrap_RefusalDropsWhatDescribedAnEarlierBody(t *testing.T) {
	t.Parallel()
	ctx := newRequest(true, fasthttp.HeaderIfUnmodifiedSince, earlier)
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
	start := time.Unix(messageDate(), 0)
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

// Test_Wrap_LastModifiedNotLaterThanDate pins that the date of a file is not later than the Date of the response, which
// the server keeps for up to a second: a file asked for right after it was written has one between the two.
func Test_Wrap_LastModifiedNotLaterThanDate(t *testing.T) {
	t.Parallel()
	require.LessOrEqual(t, messageDate(), time.Now().Unix())
	ctx := &fasthttp.RequestCtx{}
	Wrap(func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.SetLastModified(time.Unix(messageDate()+1, 0))
	}, true)(ctx)

	sent, err := http.ParseTime(string(ctx.Response.Header.Peek(fasthttp.HeaderLastModified)))
	require.NoError(t, err)
	require.LessOrEqual(t, sent.Unix(), messageDate())
}

// Test_Wrap_RepeatedDate pins that a date condition sent on several lines is ignored: it holds more than one member
// (RFC 9110 Sections 13.1.3 and 13.1.4).
func Test_Wrap_RepeatedDate(t *testing.T) {
	t.Parallel()
	for _, name := range []string{fasthttp.HeaderIfModifiedSince, fasthttp.HeaderIfUnmodifiedSince} {
		for spelling, canonical := range spellings {
			t.Run(name+"/"+spelling, func(t *testing.T) {
				t.Parallel()
				ctx := newRequest(canonical, name, earlier, name, earlier)

				Wrap(func(ctx *fasthttp.RequestCtx) {
					require.Empty(t, field(ctx, name))
					ctx.Response.Header.Set(fasthttp.HeaderLastModified, modified)
					ctx.Response.SetBodyString("whole")
				}, canonical)(ctx)
				require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
				require.Equal(t, "whole", string(ctx.Response.Body()))
			})
		}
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
			ctx := newRequest(true, fasthttp.HeaderIfModifiedSince, tc.date)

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

// Test_TagWith pins what a file server asked for the tag of its files sends in place of a 304 and a 206.
func Test_TagWith(t *testing.T) {
	t.Parallel()
	tooLarge := int64(math.MaxUint32) + 1
	const date, later = "Mon, 02 Jan 2006 15:04:05 GMT", "Tue, 03 Jan 2006 15:04:05 GMT"
	const ims, rng = fasthttp.HeaderIfModifiedSince, fasthttp.HeaderRange
	notModified := (*fasthttp.RequestCtx).NotModified
	for _, tc := range []struct {
		first, second                 func(ctx *fasthttp.RequestCtx)
		name, field, ahead, body, tag string
		noneMatch, unmodifiedSince    string
		status                        int
		unmodified                    bool
	}{
		{
			name: "a 304", field: ims,
			first: notModified, second: tagTestWhole(date), status: 200, body: "0123456789", unmodified: true,
		},
		{name: "a 304 with a tag set ahead", field: ims, ahead: `"set"`, first: notModified, status: 304, tag: `"set"`},
		{
			name: "a 304 for a file too large to tag", field: ims, first: notModified, status: 304,
			second: func(ctx *fasthttp.RequestCtx) {
				ctx.Response.SetBodyStream(strings.NewReader(""), int(tooLarge))
			},
		},
		{
			name: "a 206", field: rng, noneMatch: `"other"`,
			first: tagTestPart("bytes 2-4/10"), second: tagTestWhole(date), status: 206, body: "234", tag: `"10"`,
		},
		{
			name: "a 206 whose tag the client holds", field: rng, noneMatch: `"10"`,
			first: tagTestPart("bytes 2-4/10"), second: tagTestWhole(date), status: 200, body: "0123456789",
		},
		{
			name: "a 206 of a file that fails to be read", field: rng, noneMatch: `"other"`,
			first: tagTestPart("bytes 2-4/10"), status: 206, body: "234",
			second: func(ctx *fasthttp.RequestCtx) {
				tagTestWhole(date)(ctx)
				ctx.Response.SetBodyStream(strings.NewReader("01234"), 10)
			},
		},
		{
			name: "a 206 of a file replaced once it was read", field: rng, noneMatch: `"other"`,
			first: tagTestPart("bytes 2-4/10", "bytes 2-4/11"), second: tagTestWhole(date),
			status: 200, body: "0123456789",
		},
		{
			name: "a 206 of a file replaced past the date of the request", field: rng, noneMatch: `"other"`, unmodifiedSince: date,
			first: tagTestPart("bytes 2-4/10"), second: tagTestWhole(date, later), status: 412,
		},
		{
			name: "a 206 with a tag set ahead", field: rng, noneMatch: `"other"`, ahead: `"set"`,
			first: tagTestPart("bytes 2-4/10"), status: 206, body: "234", tag: `"set"`,
		},
		{
			name: "a 206 of a file too large to tag", field: rng, noneMatch: `"other"`,
			first: tagTestPart("bytes 2-4/4294967296"), status: 206, body: "234",
		},
		{
			name: "a 206 without a range to read", field: rng, noneMatch: `"other"`,
			first: tagTestPart("bytes"), status: 206, body: "234",
		},
		{ // there is no second, so asking for the file again would panic
			name: "a 206 without If-None-Match", field: rng, first: tagTestPart("bytes 2-4/10"), status: 206, body: "234",
		},
		{
			name: "a 206 of a file replaced since", field: rng, noneMatch: `"other"`,
			first: tagTestPart("bytes 2-4/10"), second: tagTestWhole(later), status: 200, body: "0123456789",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.Set(tc.field, date)
			if tc.noneMatch != "" {
				ctx.Request.Header.Set(fasthttp.HeaderIfNoneMatch, tc.noneMatch)
			}
			if tc.unmodifiedSince != "" {
				ctx.Request.Header.Set(fasthttp.HeaderIfUnmodifiedSince, tc.unmodifiedSince)
			}
			if tc.ahead != "" {
				ctx.Response.Header.Set(fasthttp.HeaderETag, tc.ahead)
			}
			TagWith(&ctx, func(file io.Reader, size int) []byte {
				if n, err := io.Copy(io.Discard, file); err != nil || n != int64(size) {
					return nil
				}
				return fmt.Appendf(nil, "%q", strconv.Itoa(size))
			})
			Wrap(func(ctx *fasthttp.RequestCtx) {
				if len(ctx.Request.Header.Peek(tc.field)) > 0 {
					tc.first(ctx)
					return
				}
				tc.second(ctx)
			}, true)(&ctx)
			TagPart(&ctx)
			require.Equal(t, tc.status, ctx.Response.StatusCode())
			require.Equal(t, tc.body, string(ctx.Response.Body()))
			require.Equal(t, tc.unmodified, Unmodified(&ctx))
			require.Equal(t, tc.tag, string(ctx.Response.Header.Peek(fasthttp.HeaderETag)))
		})
	}
}

// tagTestWhole returns a file server that sends a whole file of ten bytes, last modified at each of dates in turn.
func tagTestWhole(dates ...string) fasthttp.RequestHandler {
	calls := 0
	return func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set(fasthttp.HeaderLastModified, dates[min(calls, len(dates)-1)])
		calls++
		ctx.Response.SetBodyStream(strings.NewReader("0123456789"), 10)
	}
}

// tagTestPart returns a file server that sends a part of that file, under each of contentRanges in turn.
func tagTestPart(contentRanges ...string) fasthttp.RequestHandler {
	calls := 0
	return func(ctx *fasthttp.RequestCtx) {
		contentRange := contentRanges[min(calls, len(contentRanges)-1)]
		calls++
		ctx.SetStatusCode(fasthttp.StatusPartialContent)
		ctx.Response.Header.Set(fasthttp.HeaderLastModified, "Mon, 02 Jan 2006 15:04:05 GMT")
		ctx.Response.Header.Set(fasthttp.HeaderContentRange, contentRange)
		ctx.Response.SetBodyStream(strings.NewReader("234"), 3)
	}
}
