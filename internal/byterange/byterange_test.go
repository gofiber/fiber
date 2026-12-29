package byterange

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
)

func Test_classify(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		field     string
		canonical string
		verdict   verdict
	}{
		// Handed on as they are.
		{name: "single range", field: "bytes=0-4", verdict: pass},
		{name: "open ended", field: "bytes=5-", verdict: pass},
		{name: "suffix", field: "bytes=-5", verdict: pass},

		// Spelled the way the file server parses them.
		{name: "unit in upper case", field: "BYTES=0-4", canonical: "bytes=0-4", verdict: rewrite},
		{name: "unit in mixed case", field: "Bytes=0-4", canonical: "bytes=0-4", verdict: rewrite},
		{name: "space after the equals sign", field: "bytes= 0-4", canonical: "bytes=0-4", verdict: rewrite},
		{name: "space before the equals sign", field: "bytes =0-4", canonical: "bytes=0-4", verdict: rewrite},
		{name: "trailing comma", field: "bytes=0-4,", canonical: "bytes=0-4", verdict: rewrite},
		{name: "leading comma", field: "bytes=,0-4", canonical: "bytes=0-4", verdict: rewrite},
		{name: "empty elements around", field: "bytes=, ,0-4, ,", canonical: "bytes=0-4", verdict: rewrite},
		{name: "space around the spec", field: "bytes=  0-4  ", canonical: "bytes=0-4", verdict: rewrite},

		// Numbers past the largest int, which the file server cannot parse: the end of the file and all of it (§14.1.2).
		{name: "end past int", field: "bytes=5-99999999999999999999", canonical: "bytes=5-", verdict: rewrite},
		{name: "suffix past int", field: "bytes=-99999999999999999999", canonical: "bytes=0-", verdict: rewrite},
		{name: "end past int, unit in upper case", field: "BYTES=5-99999999999999999999", canonical: "bytes=5-", verdict: rewrite},
		{name: "long end with leading zeros", field: "bytes=5-0000000000000000000000000009", verdict: pass},
		{name: "start past int", field: "bytes=99999999999999999999-", verdict: pass},
		{name: "long end that is no number", field: "bytes=5-99999999999999999999x", verdict: pass},
		{name: "long signed end", field: "bytes=5-+99999999999999999999", verdict: pass},

		// Unknown units are ignored.
		{name: "unknown unit", field: "items=0-4", verdict: ignore},
		{name: "unknown unit with several ranges", field: "items=0-4,6-9", verdict: ignore},
		{name: "unit that only starts like bytes", field: "bytes2=0-4", verdict: ignore},

		// Several ranges are ignored, not refused.
		{name: "two ranges", field: "bytes=0-1,3-4", verdict: ignore},
		{name: "two ranges with empty elements between", field: "bytes=0-1,,3-4", verdict: ignore},
		{name: "three ranges", field: "bytes=0-1,3-4,6-", verdict: ignore},
		{name: "overlapping ranges", field: "bytes=0-5,3-8", verdict: ignore},

		// Not a ranges-specifier: left to the file server.
		{name: "no equals sign", field: "bytes", verdict: pass},
		{name: "no unit", field: "=0-4", verdict: pass},
		{name: "no range set", field: "bytes=", verdict: pass},
		{name: "only empty elements", field: "bytes=,,", verdict: pass},
		{name: "garbage", field: "garbage", verdict: pass},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf [64]byte
			got := classify(buf[:0], []byte(tc.field))
			require.Equal(t, tc.verdict, got.verdict)
			if tc.verdict == rewrite {
				require.Equal(t, tc.canonical, string(got.canonical))
			} else {
				require.Nil(t, got.canonical)
			}
		})
	}
}

const (
	fileContent  = "0123456789abcdefghij"
	fileModified = "Thu, 02 Jan 2020 03:04:05 GMT"
)

// newFileServer serves a 20-byte file, old enough for a strong Last-Modified,
// through fasthttp's file server with ranges enabled, as the callers of Wrap set it up.
func newFileServer(t *testing.T) fasthttp.RequestHandler {
	t.Helper()

	dir := t.TempDir()
	name := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(name, []byte(fileContent), 0o600))
	require.NoError(t, os.Chtimes(name, time.Time{}, time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)))

	server := &fasthttp.FS{Root: dir, AcceptByteRange: true, SkipCache: true, KeepHeadersOnError: true}
	return server.NewRequestHandler()
}

// discardLogger is the logger of the contexts the tests build.
type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}

// reply is a response read back out of a RequestCtx.
type reply struct {
	ctx  *fasthttp.RequestCtx
	body string
}

func (r reply) status() int            { return r.ctx.Response.StatusCode() }
func (r reply) header(k string) string { return string(r.ctx.Response.Header.Peek(k)) }

// request runs Serve for a request to the file with the given method and fields.
func request(t *testing.T, handler fasthttp.RequestHandler, method string, fields map[string]string, prepare ...func(*fasthttp.RequestCtx)) reply {
	t.Helper()

	return requestAt(t, time.Now, handler, method, fields, prepare...)
}

// lowerCase returns fields with their names as HTTP/2 and 3 send them, which an app that sets DisableHeaderNormalizing
// keeps, as request does.
func lowerCase(fields map[string]string) map[string]string {
	lower := make(map[string]string, len(fields))
	for k, v := range fields {
		lower[strings.ToLower(k)] = v
	}
	return lower
}

// requestAt is request with the clock that ages Last-Modified given.
func requestAt(t *testing.T, now func() time.Time, handler fasthttp.RequestHandler, method string, fields map[string]string, prepare ...func(*fasthttp.RequestCtx)) reply {
	t.Helper()

	var req fasthttp.Request
	canonical := true
	for k := range fields {
		canonical = canonical && fieldname.IsCanonical(k)
	}
	if !canonical {
		req.Header.DisableNormalizing()
	}
	req.Header.SetMethod(method)
	req.SetRequestURI("/file.txt")
	for k, v := range fields {
		req.Header.Set(k, v)
	}

	// The file server logs the ranges it refuses, which needs a logger.
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, discardLogger{})
	for _, p := range prepare {
		p(ctx)
	}
	before := ctx.Request.Header.String()

	serveAt(ctx, handler, canonical, now)

	// The rest of the chain sees the request as it came.
	require.Equal(t, before, ctx.Request.Header.String())
	// Reading the body of a stream drains and closes it.
	return reply{ctx: ctx, body: string(ctx.Response.Body())}
}

func Test_Wrap_RangeRules(t *testing.T) {
	t.Parallel()
	handler := newFileServer(t)

	tests := []struct {
		name         string
		method       string
		rangeField   string
		wantRange    string // Content-Range of the response
		wantBody     string
		wantLength   string
		wantStatus   int
		wantAccepted bool // Accept-Ranges is advertised
	}{
		{name: "no Range", method: fasthttp.MethodGet, wantStatus: 200, wantBody: fileContent, wantLength: "20", wantAccepted: true},
		{name: "a range", method: fasthttp.MethodGet, rangeField: "bytes=0-4", wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20", wantLength: "5", wantAccepted: true},
		{name: "suffix range", method: fasthttp.MethodGet, rangeField: "bytes=-5", wantStatus: 206, wantBody: "fghij", wantRange: "bytes 15-19/20", wantLength: "5", wantAccepted: true},
		{name: "open ended range", method: fasthttp.MethodGet, rangeField: "bytes=15-", wantStatus: 206, wantBody: "fghij", wantRange: "bytes 15-19/20", wantLength: "5", wantAccepted: true},

		// Units are case-insensitive (§14.1).
		{name: "unit in upper case", method: fasthttp.MethodGet, rangeField: "BYTES=0-4", wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20", wantLength: "5", wantAccepted: true},
		{name: "unit in mixed case", method: fasthttp.MethodGet, rangeField: "Bytes=-5", wantStatus: 206, wantBody: "fghij", wantRange: "bytes 15-19/20", wantLength: "5", wantAccepted: true},
		{name: "space after the equals sign", method: fasthttp.MethodGet, rangeField: "bytes= 0-4", wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20", wantLength: "5", wantAccepted: true},
		{name: "empty list elements", method: fasthttp.MethodGet, rangeField: "bytes=,0-4,", wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20", wantLength: "5", wantAccepted: true},

		// The whole representation: Range is ignored.
		{name: "several ranges", method: fasthttp.MethodGet, rangeField: "bytes=0-1,3-4", wantStatus: 200, wantBody: fileContent, wantLength: "20", wantAccepted: true},
		{name: "several ranges, one of them unsatisfiable", method: fasthttp.MethodGet, rangeField: "bytes=0-1,100-200", wantStatus: 200, wantBody: fileContent, wantLength: "20", wantAccepted: true},
		{name: "unknown unit", method: fasthttp.MethodGet, rangeField: "items=0-4", wantStatus: 200, wantBody: fileContent, wantLength: "20", wantAccepted: true},
		{name: "only GET has ranges: HEAD", method: fasthttp.MethodHead, rangeField: "bytes=0-4", wantStatus: 200, wantLength: "20", wantAccepted: true},

		// Refused by the file server, with the current length (§15.5.17).
		{name: "start past the end", method: fasthttp.MethodGet, rangeField: "bytes=100-200", wantStatus: 416, wantBody: "Range Not Satisfiable", wantRange: "bytes */20"},
	}

	for _, tc := range tests {
		fields := map[string]string{}
		if tc.rangeField != "" {
			fields[fasthttp.HeaderRange] = tc.rangeField
		}
		for spelling, fields := range map[string]map[string]string{"canonical": fields, "lower case": lowerCase(fields)} {
			t.Run(tc.name+"/"+spelling, func(t *testing.T) {
				t.Parallel()
				got := request(t, handler, tc.method, fields)

				require.Equal(t, tc.wantStatus, got.status())
				require.Equal(t, tc.wantBody, got.body)
				require.Equal(t, tc.wantRange, got.header(fasthttp.HeaderContentRange))
				if tc.wantLength != "" {
					require.Equal(t, tc.wantLength, got.header("Content-Length"))
				}
				if tc.wantAccepted {
					require.Equal(t, "bytes", got.header("Accept-Ranges"))
				}
			})
		}
	}
}

func Test_Wrap_IfRange(t *testing.T) {
	t.Parallel()
	handler := newFileServer(t)

	const stale = "Wed, 01 Jan 2020 03:04:05 GMT"

	tests := []struct {
		name       string
		rangeField string
		ifRange    string
		ahead      [2]string // a field set by the caller
		wantRange  string
		wantBody   string
		wantStatus int
	}{
		// The validator matches: the range is served.
		{name: "matching date", rangeField: "bytes=0-4", ifRange: fileModified, wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20"},
		{name: "the caller's strong ETag", rangeField: "bytes=0-4", ifRange: `"v1"`, ahead: [2]string{fasthttp.HeaderETag, `"v1"`}, wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20"},
		{name: "the caller's strong ETag, spelled etag", rangeField: "bytes=0-4", ifRange: `"v1"`, ahead: [2]string{"etag", `"v1"`}, wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20"},
		{name: "matching date, unit in upper case", rangeField: "BYTES=0-4", ifRange: fileModified, wantStatus: 206, wantBody: "01234", wantRange: "bytes 0-4/20"},
		{name: "matching date, unsatisfiable range", rangeField: "bytes=100-200", ifRange: fileModified, wantStatus: 416, wantBody: "Range Not Satisfiable", wantRange: "bytes */20"},

		// It does not: the whole file is sent (§13.1.5).
		{name: "stale date", rangeField: "bytes=0-4", ifRange: stale, wantStatus: 200, wantBody: fileContent},
		{name: "stale date, suffix range", rangeField: "bytes=-5", ifRange: stale, wantStatus: 200, wantBody: fileContent},
		{name: "stale date, unsatisfiable range", rangeField: "bytes=100-200", ifRange: stale, wantStatus: 200, wantBody: fileContent},
		{name: "entity-tag the file server never sent", rangeField: "bytes=0-4", ifRange: `"deadbeef"`, wantStatus: 200, wantBody: fileContent},
		{name: "another ETag than the caller's", rangeField: "bytes=0-4", ifRange: `"v2"`, ahead: [2]string{fasthttp.HeaderETag, `"v1"`}, wantStatus: 200, wantBody: fileContent},
		{name: "strong tag against the caller's weak ETag", rangeField: "bytes=0-4", ifRange: `"v1"`, ahead: [2]string{fasthttp.HeaderETag, `W/"v1"`}, wantStatus: 200, wantBody: fileContent},
		{name: "weak entity-tag", rangeField: "bytes=0-4", ifRange: `W/"v1"`, ahead: [2]string{fasthttp.HeaderETag, `W/"v1"`}, wantStatus: 200, wantBody: fileContent},
		{name: "the caller's date beside the file's", rangeField: "bytes=0-4", ifRange: stale, ahead: [2]string{"last-modified", stale}, wantStatus: 200, wantBody: fileContent},
		{name: "not a validator", rangeField: "bytes=0-4", ifRange: "later", wantStatus: 200, wantBody: fileContent},

		// Ranges that were ignored anyway.
		{name: "matching date, several ranges", rangeField: "bytes=0-1,3-4", ifRange: fileModified, wantStatus: 200, wantBody: fileContent},
		{name: "stale date, several ranges", rangeField: "bytes=0-1,3-4", ifRange: stale, wantStatus: 200, wantBody: fileContent},
		{name: "stale date, unknown unit", rangeField: "items=0-4", ifRange: stale, wantStatus: 200, wantBody: fileContent},

		// If-Range means nothing without Range.
		{name: "no Range", ifRange: stale, wantStatus: 200, wantBody: fileContent},
	}

	for _, tc := range tests {
		fields := map[string]string{fasthttp.HeaderIfRange: tc.ifRange}
		if tc.rangeField != "" {
			fields[fasthttp.HeaderRange] = tc.rangeField
		}
		for spelling, fields := range map[string]map[string]string{"canonical": fields, "lower case": lowerCase(fields)} {
			t.Run(tc.name+"/"+spelling, func(t *testing.T) {
				t.Parallel()
				got := request(t, handler, fasthttp.MethodGet, fields, func(ctx *fasthttp.RequestCtx) {
					if tc.ahead[0] != "" {
						ctx.Response.Header.DisableNormalizing()
						ctx.Response.Header.Set(tc.ahead[0], tc.ahead[1])
					}
				})

				require.Equal(t, tc.wantStatus, got.status())
				require.Equal(t, tc.wantBody, got.body)
				require.Equal(t, tc.wantRange, got.header(fasthttp.HeaderContentRange))
				if tc.wantStatus == 200 {
					// A whole representation, framed as one.
					require.Equal(t, "20", got.header("Content-Length"))
					require.Equal(t, fileModified, got.header(fasthttp.HeaderLastModified))
					require.Equal(t, "bytes", got.header("Accept-Ranges"))
				}
			})
		}
	}
}

// A date that the caller set for a file without one goes out with the file, so an
// If-Range that sends it back matches.
func Test_Wrap_IfRange_DateSetByTheCaller(t *testing.T) {
	t.Parallel()
	server := &fasthttp.FS{
		FS: fstest.MapFS{"file.txt": {Data: []byte(fileContent)}}, AllowEmptyRoot: true,
		AcceptByteRange: true, SkipCache: true, KeepHeadersOnError: true,
	}
	handler := server.NewRequestHandler()
	for _, tc := range []struct {
		name, rangeField, ifRange, wantRange string
		wantStatus                           int
	}{
		{name: "matching", rangeField: "bytes=0-4", ifRange: fileModified, wantStatus: 206, wantRange: "bytes 0-4/20"},
		{name: "matching, unsatisfiable range", rangeField: "bytes=100-200", ifRange: fileModified, wantStatus: 416, wantRange: "bytes */20"},
		{name: "another", rangeField: "bytes=0-4", ifRange: "Wed, 01 Jan 2020 03:04:05 GMT", wantStatus: 200},
	} {
		for _, name := range []string{fasthttp.HeaderLastModified, "last-modified"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				fields := map[string]string{fasthttp.HeaderRange: tc.rangeField, fasthttp.HeaderIfRange: tc.ifRange}
				got := request(t, handler, fasthttp.MethodGet, fields, func(ctx *fasthttp.RequestCtx) {
					ctx.Response.Header.DisableNormalizing()
					ctx.Response.Header.Set(name, fileModified)
				})
				require.Equal(t, tc.wantStatus, got.status())
				require.Equal(t, tc.wantRange, got.header(fasthttp.HeaderContentRange))
			})
		}
	}
}

// A file modified less than strongAfter ago has no strong validator, so no
// If-Range date matches it (§8.8.2.2).
func Test_Wrap_IfRange_Strength(t *testing.T) {
	t.Parallel()
	handler := newFileServer(t)
	modifiedAt := time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)

	for age, wantStatus := range map[time.Duration]int{
		-time.Hour:                    200, // a date in the future
		0:                             200,
		time.Second:                   200,
		strongAfter - time.Nanosecond: 200,
		strongAfter:                   206,
		time.Hour:                     206,
	} {
		t.Run(age.String(), func(t *testing.T) {
			t.Parallel()
			now := func() time.Time { return modifiedAt.Add(age) }
			fields := map[string]string{fasthttp.HeaderRange: "bytes=0-4", fasthttp.HeaderIfRange: fileModified}
			require.Equal(t, wantStatus, requestAt(t, now, handler, fasthttp.MethodGet, fields).status())
			require.Equal(t, wantStatus, requestAt(t, now, handler, fasthttp.MethodGet, lowerCase(fields)).status())
		})
	}
}

// Headers set before the file server ran survive every outcome.
func Test_Wrap_KeepsCallerHeaders(t *testing.T) {
	t.Parallel()
	handler := newFileServer(t)
	prepare := func(ctx *fasthttp.RequestCtx) { ctx.Response.Header.Set("X-Request", "kept") }
	const stale = "Wed, 01 Jan 2020 03:04:05 GMT"

	for name, fields := range map[string]map[string]string{
		"range served":               {fasthttp.HeaderRange: "bytes=0-4"},
		"range ignored":              {fasthttp.HeaderRange: "bytes=0-1,3-4"},
		"range dropped for If-Range": {fasthttp.HeaderRange: "bytes=0-4", fasthttp.HeaderIfRange: stale},
		"unsatisfiable range":        {fasthttp.HeaderRange: "bytes=100-200", fasthttp.HeaderIfRange: fileModified},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := request(t, handler, fasthttp.MethodGet, fields, prepare)
			require.Equal(t, "kept", got.header("X-Request"))
		})
	}
}

func Benchmark_Wrap_NoRange(b *testing.B) {
	dir := b.TempDir()
	require.NoError(b, os.WriteFile(filepath.Join(dir, "file.txt"), []byte(fileContent), 0o600))
	server := &fasthttp.FS{Root: dir, AcceptByteRange: true}
	handler := Wrap(server.NewRequestHandler(), true)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/file.txt")

	b.ReportAllocs()
	for b.Loop() {
		handler(ctx)
		ctx.Response.Reset()
	}
}

func Benchmark_Wrap_SingleRange(b *testing.B) {
	dir := b.TempDir()
	require.NoError(b, os.WriteFile(filepath.Join(dir, "file.txt"), []byte(fileContent), 0o600))
	server := &fasthttp.FS{Root: dir, AcceptByteRange: true}
	handler := Wrap(server.NewRequestHandler(), true)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/file.txt")
	ctx.Request.Header.Set(fasthttp.HeaderRange, "bytes=0-4")

	b.ReportAllocs()
	for b.Loop() {
		handler(ctx)
		ctx.Response.Reset()
	}
}

// The Range field is put back even when the handler panics.
func Test_Wrap_RestoresRangeAfterPanic(t *testing.T) {
	t.Parallel()
	handler := Wrap(func(*fasthttp.RequestCtx) { panic("handler broke") }, true)

	for _, tc := range []struct{ method, field string }{
		{method: fasthttp.MethodGet, field: "bytes=0-4"},
		{method: fasthttp.MethodGet, field: "Bytes=0-4"},
		{method: fasthttp.MethodGet, field: "bytes=0-1,3-4"},
		{method: fasthttp.MethodGet, field: "items=0-4"},
		{method: fasthttp.MethodHead, field: "bytes=0-4"},
	} {
		var req fasthttp.Request
		req.Header.SetMethod(tc.method)
		req.SetRequestURI("/file.txt")
		req.Header.Set(fasthttp.HeaderRange, tc.field)
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, discardLogger{})

		require.Panics(t, func() { handler(ctx) })
		require.Equal(t, tc.field, string(ctx.Request.Header.Peek(fasthttp.HeaderRange)), tc.method+" "+tc.field)
	}
}
