package fiber

import (
	"testing"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// originCtx returns the Ctx of a request sent to host over scheme, as a proxy the app trusts reports it.
func originCtx(t *testing.T, scheme, host string) Ctx {
	t.Helper()
	app := New(Config{TrustProxy: true, TrustProxyConfig: TrustProxyConfig{Loopback: true, Proxies: []string{"0.0.0.0"}}})
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetHost(host)
	fctx.Request.Header.Set(HeaderXForwardedProto, scheme)
	return apptest.CtxFor(t, app, fctx)
}

func Test_IsSameOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		scheme string
		host   string
		origin string
		want   bool
	}{
		{name: "the request's own origin", scheme: "https", host: "api.example.com", origin: "https://api.example.com", want: true},
		{name: "in another letter case", scheme: "https", host: "api.example.com", origin: "HTTPS://API.Example.com", want: true},
		{name: "with the scheme's own port", scheme: "https", host: "api.example.com", origin: "https://api.example.com:443", want: true},
		{name: "the port left out on the request's side", scheme: "http", host: "api.example.com:80", origin: "http://api.example.com", want: true},
		{name: "another scheme", scheme: "https", host: "api.example.com", origin: "http://api.example.com"},
		{name: "another port", scheme: "https", host: "api.example.com", origin: "https://api.example.com:8443"},
		{name: "another host", scheme: "https", host: "api.example.com", origin: "https://evil.example"},
		{name: "a subdomain", scheme: "https", host: "example.com", origin: "https://app.example.com"},
		{name: "no origin", scheme: "https", host: "api.example.com", origin: ""},
		{name: "the origin of a page that has none to name", scheme: "https", host: "api.example.com", origin: "null"},
		{name: "what is no URL", scheme: "https", host: "api.example.com", origin: "https://api.example.com:port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, IsSameOrigin(originCtx(t, tc.scheme, tc.host), tc.origin))
		})
	}
}

func Test_NewOriginList(t *testing.T) {
	t.Parallel()
	list, err := NewOriginList("https://app.example.com", " https://*.example.org ", "tauri://localhost")
	require.NoError(t, err)
	for _, tc := range []struct {
		origin string
		want   bool
	}{
		{origin: "https://app.example.com", want: true},
		{origin: "HTTPS://App.Example.com", want: true},
		{origin: "https://a.example.org", want: true},
		{origin: "https://a.b.example.org", want: true},
		{origin: "tauri://localhost", want: true},
		{origin: "https://example.org"},             // the wildcard names the subdomains only
		{origin: "http://app.example.com"},          // another scheme
		{origin: "https://app.example.com:8443"},    // another port
		{origin: "https://app.example.com:443"},     // a browser leaves the scheme's own port out, and so does the list
		{origin: "https://app.example.com/"},        // no origin as a browser sends one
		{origin: "https://app.example.com.evil.io"}, // only ends in a listed name
		{origin: "null"},
		{origin: ""},
	} {
		t.Run(tc.origin, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, list.Allows(tc.origin))
		})
	}
}

func Test_NewOriginList_Ports(t *testing.T) {
	t.Parallel()
	list, err := NewOriginList("https://app.example.com:8443", "http://app.example.com:443", "tauri://localhost:80")
	require.NoError(t, err, "a port that is not the scheme's own is part of the origin")
	require.True(t, list.Allows("https://app.example.com:8443"))
	require.True(t, list.Allows("http://app.example.com:443"))
	require.True(t, list.Allows("tauri://localhost:80"))
	require.False(t, list.Allows("https://app.example.com"))
}

func Test_NewOriginList_All(t *testing.T) {
	t.Parallel()
	list, err := NewOriginList("https://app.example.com", " * ")
	require.NoError(t, err)
	require.True(t, list.Allows("https://anything.example"))
	require.True(t, list.Allows("null"))
	require.False(t, list.Allows(""), "a request without an Origin names none to allow")
}

func Test_NewOriginList_Empty(t *testing.T) {
	t.Parallel()
	list, err := NewOriginList()
	require.NoError(t, err)
	require.False(t, list.Allows("https://app.example.com"))
	require.False(t, OriginList{}.Allows("https://app.example.com"), "the zero value is an empty list")
}

func Test_NewOriginList_ClonesMutableInput(t *testing.T) {
	t.Parallel()
	exactBuf := []byte("https://app.example.com")
	wildBuf := []byte("https://*.example.org")
	list, err := NewOriginList(utils.UnsafeString(exactBuf), utils.UnsafeString(wildBuf))
	require.NoError(t, err)

	// Overwrite the caller buffers as fasthttp does when reusing request memory with Immutable=false.
	copy(exactBuf, "https://mut.invalid.net")
	copy(wildBuf, "https://*.invalid.net")

	require.True(t, list.Allows("https://app.example.com"))
	require.True(t, list.Allows("https://sub.example.org"))
	require.False(t, list.Allows("https://mut.invalid.net"))
	require.False(t, list.Allows("https://sub.invalid.net"))
}

func Test_NewOriginList_Invalid(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{
		"app.example.com", "//app.example.com", "://app.example.com", "//*.example.com", "https://app.example.com/path",
		"https://user@app.example.com", "https://*", "https://app.example.com?x=1", "",
		// With the port of the scheme, which a browser leaves out: the entry would match no request.
		"https://app.example.com:443", "http://app.example.com:80", "https://*.example.com:443", "HTTPS://app.example.com:443",
		// With a port a browser writes otherwise: without leading zeros, and not at all when it is empty.
		"https://app.example.com:0443", "http://app.example.com:080", "https://app.example.com:08443", "https://app.example.com:00",
		"https://*.example.com:0443", "https://[::1]:0443", "tauri://localhost:080", "https://app.example.com:",
		"https://app.example.com:65536", "https://app.example.com:abc",
		// Without a host, or with an empty label in it: a wildcard would allow every host written with a final dot.
		"https://:8443", "https://*.:8443", "https://*.", "https://*..", "https://.", "https://..",
		"https://.example.com", "https://*..example.com", "https://a..example.com", "https://example.com..",
	} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			_, err := NewOriginList("https://ok.example", entry)
			require.ErrorIs(t, err, ErrInvalidOrigin)
			require.ErrorContains(t, err, `"`+entry+`"`)
		})
	}
}

// AllocsPerRun panics under t.Parallel, so this test stays sequential.
func Test_IsSameOrigin_Allocations(t *testing.T) {
	app := New(Config{TrustProxy: true, TrustProxyConfig: TrustProxyConfig{Loopback: true, Proxies: []string{"0.0.0.0"}}})
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetHost("api.example.com")
	fctx.Request.Header.Set(HeaderXForwardedProto, "https")
	c := app.AcquireCtx(fctx)
	defer app.ReleaseCtx(c)

	for _, tc := range []struct {
		name   string
		origin string
		want   bool
	}{
		{name: "same origin", origin: "https://api.example.com", want: true},
		{name: "mixed case", origin: "HTTPS://API.Example.com", want: true},
		{name: "default port", origin: "https://api.example.com:443", want: true},
		{name: "cross origin", origin: "https://evil.example", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			allocs := testing.AllocsPerRun(100, func() {
				got = IsSameOrigin(c, tc.origin)
			})
			require.Equal(t, tc.want, got)
			require.Zero(t, allocs)
		})
	}
}

func Benchmark_IsSameOrigin(b *testing.B) {
	app := New(Config{TrustProxy: true, TrustProxyConfig: TrustProxyConfig{Loopback: true, Proxies: []string{"0.0.0.0"}}})
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetHost("api.example.com")
	fctx.Request.Header.Set(HeaderXForwardedProto, "https")
	c := app.AcquireCtx(fctx)
	defer app.ReleaseCtx(c)

	for _, tc := range []struct {
		name   string
		origin string
	}{
		{name: "same_origin", origin: "https://api.example.com"},
		{name: "mixed_case", origin: "HTTPS://API.Example.com"},
		{name: "default_port", origin: "https://api.example.com:443"},
		{name: "cross_origin", origin: "https://evil.example"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = IsSameOrigin(c, tc.origin)
			}
		})
	}
}
