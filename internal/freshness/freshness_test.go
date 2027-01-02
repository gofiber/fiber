package freshness

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

func Test_Withhold(t *testing.T) {
	t.Parallel()
	const date = "Wed, 21 Oct 2099 07:28:00 GMT"
	for _, tc := range []struct {
		name   string
		fields []string // the names and values on the response, in order
		kept   []string // the ones that stay, as fasthttp spells and orders them
		asSent bool     // the header keeps names as they are spelled
	}{
		{name: "public freshness", fields: []string{"Cache-Control", "public, max-age=3600"}},
		{name: "freshness alone", fields: []string{"Cache-Control", "max-age=60"}},
		{name: "freshness for shared caches", fields: []string{"Cache-Control", "s-maxage=60"}},
		// A cache that stores it has to ask the origin server again before every reuse (RFC 9111 Section 5.2.2.4).
		{name: "stored and revalidated", fields: []string{"Cache-Control", "no-cache, max-age=60"}, kept: []string{"Cache-Control", "no-cache, max-age=60"}},
		{name: "no-cache", fields: []string{"Cache-Control", "no-cache"}, kept: []string{"Cache-Control", "no-cache"}},
		{name: "no-cache for one field", fields: []string{"Cache-Control", `no-cache="Set-Cookie", max-age=60`}},
		{name: "no freshness", fields: []string{"Cache-Control", "max-age=0"}, kept: []string{"Cache-Control", "max-age=0"}},
		{name: "no freshness, quoted", fields: []string{"Cache-Control", `max-age="0"`}, kept: []string{"Cache-Control", `max-age="0"`}},
		// A shared cache reads s-maxage in place of max-age (RFC 9111 Section 5.2.2.10).
		{
			name: "no freshness for shared caches", fields: []string{"Cache-Control", "max-age=60, s-maxage=0"},
			kept: []string{"Cache-Control", "max-age=60, s-maxage=0"},
		},
		{name: "freshness for shared caches alone", fields: []string{"Cache-Control", "max-age=0, s-maxage=60"}},
		{name: "private", fields: []string{"Cache-Control", "private"}, kept: []string{"Cache-Control", "private"}},
		{
			name: "private with freshness", fields: []string{"Cache-Control", "private, max-age=60"},
			kept: []string{"Cache-Control", "private, max-age=60"},
		},
		{name: "no-store", fields: []string{"Cache-Control", "no-store"}, kept: []string{"Cache-Control", "no-store"}},
		{
			name: "a guard's say in another case", fields: []string{"Cache-Control", "Private, NO-STORE"},
			kept: []string{"Cache-Control", "Private, NO-STORE"},
		},
		// Only the named fields are private then: a shared cache may store the rest (RFC 9111 Section 5.2.2.7).
		{name: "private for one field", fields: []string{"Cache-Control", `private="Set-Cookie", max-age=60`}},
		{name: "a directive inside a quoted argument", fields: []string{"Cache-Control", `ext="a, private", max-age=60`}},
		{name: "a directive that only starts like one", fields: []string{"Cache-Control", "no-store-remote, max-age=60"}},
		// The lines of a field are one list (RFC 9110 Section 5.3).
		{
			name: "private on a second line", fields: []string{"Cache-Control", "max-age=60", "Cache-Control", "private"},
			kept: []string{"Cache-Control", "max-age=60", "Cache-Control", "private"},
		},
		{name: "two lines of freshness", fields: []string{"Cache-Control", "public", "Cache-Control", "max-age=60"}},
		// The lines combine into `ext="a, private, b", max-age=60`, where private is inside the quoted string.
		{name: "a quoted string across two lines", fields: []string{"Cache-Control", `ext="a`, "Cache-Control", `private, b", max-age=60`}},
		{name: "a name as the handler spelled it", asSent: true, fields: []string{"cache-control", "public, max-age=60"}},
		{
			name: "private under two spellings", asSent: true,
			fields: []string{"cache-control", "max-age=60", "Cache-Control", "private"},
			kept:   []string{"cache-control", "max-age=60", "Cache-Control", "private"},
		},
		{name: "a date to keep it until", fields: []string{"Expires", date}},
		// A date that is no HTTP-date, "0" above all, is one in the past (RFC 9111 Section 5.3).
		{name: "already expired", fields: []string{"Expires", "0"}, kept: []string{"Expires", "0"}},
		{name: "a date in the past", fields: []string{"Expires", "Thu, 01 Jan 1970 00:00:00 GMT"}, kept: []string{"Expires", "Thu, 01 Jan 1970 00:00:00 GMT"}},
		{name: "a date beside a guard's say", fields: []string{"Cache-Control", "private", "Expires", date}, kept: []string{"Cache-Control", "private"}},
		{name: "freshness for CDNs", fields: []string{"CDN-Cache-Control", "max-age=600"}},
		{name: "freshness for one CDN", fields: []string{"Cloudflare-CDN-Cache-Control", "max-age=600"}},
		{name: "no-store for CDNs", fields: []string{"CDN-Cache-Control", "no-store"}, kept: []string{"Cdn-Cache-Control", "no-store"}},
		{name: "freshness for surrogates", fields: []string{"Surrogate-Control", "max-age=3600"}},
		{name: "no-store set to false", fields: []string{"CDN-Cache-Control", "no-store=?0, max-age=60"}},
		{name: "no-store set to true with a parameter", fields: []string{"CDN-Cache-Control", "no-store=?1;note=1, max-age=60"}, kept: []string{"Cdn-Cache-Control", "no-store=?1;note=1, max-age=60"}},
		{name: "no-store set to false with a parameter", fields: []string{"CDN-Cache-Control", "no-store=?0;note=1, max-age=60"}},
		{name: "no-store set to true", fields: []string{"CDN-Cache-Control", "no-store=?1, max-age=60"}, kept: []string{"Cdn-Cache-Control", "no-store=?1, max-age=60"}},
		{name: "no-store for surrogates", fields: []string{"Surrogate-Control", "no-store"}, kept: []string{"Surrogate-Control", "no-store"}},
		{name: "a time for nginx", fields: []string{"X-Accel-Expires", "3600"}},
		{name: "no time for nginx", fields: []string{"X-Accel-Expires", "0"}, kept: []string{"X-Accel-Expires", "0"}},
		{name: "no time for nginx, as a number", fields: []string{"X-Accel-Expires", "00"}, kept: []string{"X-Accel-Expires", "00"}},
		{name: "no time and a time for nginx", fields: []string{"X-Accel-Expires", "0", "X-Accel-Expires", "3600"}},
		// A cache reads the field written for it ahead of Cache-Control (RFC 9213 Section 2.2), so each is judged alone.
		{
			name: "private, with freshness for CDNs", fields: []string{"Cache-Control", "private", "CDN-Cache-Control", "max-age=600"},
			kept: []string{"Cache-Control", "private"},
		},
		{
			name: "public, with no-store for CDNs", fields: []string{"Cache-Control", "public, max-age=60", "CDN-Cache-Control", "no-store"},
			kept: []string{"Cdn-Cache-Control", "no-store"},
		},
		{
			name:   "the rest of the response",
			fields: []string{"Etag", `"v2"`, "Vary", "Cookie", "Cache-Control", "public, max-age=60", "X-Frame-Options", "DENY", "Set-Cookie", "session=s1"},
			// fasthttp keeps cookies apart and walks them first
			kept: []string{"Set-Cookie", "session=s1", "Etag", `"v2"`, "Vary", "Cookie", "X-Frame-Options", "DENY"},
		},
		{name: "nothing about caching", fields: []string{"Vary", "Cookie"}, kept: []string{"Vary", "Cookie"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var h fasthttp.ResponseHeader
			h.SetNoDefaultContentType(true)
			if tc.asSent {
				h.DisableNormalizing()
			}
			for name, value := range apptest.Pairs(tc.fields) {
				h.Add(name, value)
			}

			Withhold(&h)

			var kept []string
			for name, value := range h.All() {
				kept = append(kept, string(name), string(value))
			}
			require.Equal(t, tc.kept, kept)
		})
	}
}

// Test_Finish pins that Finish withholds the freshness of a response Mark was called for, also what was written to it
// after Mark, and leaves a response Mark was not called for as it is.
func Test_Finish(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		kept   string // the Cache-Control that goes out
		marked bool
	}{
		{name: "a refusal", marked: true},
		{name: "a response that was not refused", kept: "public, max-age=60"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ctx fasthttp.RequestCtx
			ctx.Response.Header.Set(fasthttp.HeaderExpires, "Wed, 21 Oct 2099 07:28:00 GMT")
			if tc.marked {
				Mark(&ctx)
			}
			ctx.Response.Header.Set(fasthttp.HeaderCacheControl, "public, max-age=60")

			Finish(&ctx)

			require.Equal(t, tc.kept, string(ctx.Response.Header.Peek(fasthttp.HeaderCacheControl)))
			require.Equal(t, !tc.marked, len(ctx.Response.Header.Peek(fasthttp.HeaderExpires)) > 0)
		})
	}
}

func Test_Private(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lines []string
		want  []string
	}{
		"none":               {want: []string{"private"}},
		"max-age":            {lines: []string{"max-age=60"}, want: []string{"private, max-age=60"}},
		"no-cache":           {lines: []string{"no-cache"}, want: []string{"private, no-cache"}},
		"two lines":          {lines: []string{"max-age=60", "immutable"}, want: []string{"private, max-age=60, immutable"}},
		"quoted":             {lines: []string{`ext="public", max-age=60`}, want: []string{`private, ext="public", max-age=60`}},
		"no-store":           {lines: []string{"No-Store"}, want: []string{"No-Store"}},
		"private":            {lines: []string{"max-age=60, private"}, want: []string{"max-age=60, private"}},
		"private for fields": {lines: []string{`private="X-A"`}, want: []string{`private, private="X-A"`}},
		"public":             {lines: []string{"public, max-age=60"}, want: []string{"public, max-age=60"}},
		"s-maxage":           {lines: []string{"max-age=0", "s-maxage=60"}, want: []string{"max-age=0", "s-maxage=60"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var h fasthttp.ResponseHeader
			for _, line := range tc.lines {
				h.Add(fasthttp.HeaderCacheControl, line)
			}
			for range 2 { // a session can be saved more than once
				Private(&h)
				var got []string
				for _, line := range h.PeekAll(fasthttp.HeaderCacheControl) {
					got = append(got, string(line))
				}
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func Benchmark_Private(b *testing.B) {
	for _, sent := range []string{"", "max-age=60", "no-store"} {
		b.Run(sent, func(b *testing.B) {
			var h fasthttp.ResponseHeader
			b.ReportAllocs()
			for b.Loop() {
				h.Reset()
				h.SetContentType("text/plain")
				h.Set("X-Session-Id", "id")
				if sent != "" {
					h.Set(fasthttp.HeaderCacheControl, sent)
				}
				Private(&h)
			}
		})
	}
}
