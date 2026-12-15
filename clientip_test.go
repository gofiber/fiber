package fiber

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/clientip"
)

// Test_ClientIPReader checks that the reader a middleware asks returns what c.IP()
// returns for the same request, and says where that address came from.
func Test_ClientIPReader(t *testing.T) {
	t.Parallel()
	proxies := TrustProxyConfig{Proxies: []string{"10.0.0.1", "10.0.0.2"}}
	validated := forwardedForConfig(proxies)
	raw := validated
	raw.EnableIPValidation = false
	socket := forwardedForConfig(TrustProxyConfig{UnixSocket: true})
	proxy := &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234}
	untrusted := &net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234}
	unix := &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}
	for _, tc := range []struct {
		config Config
		peer   net.Addr
		name   string
		header string
		want   string
		source clientip.Source
	}{
		{name: "a peer that is no trusted proxy", config: validated, peer: untrusted, header: "203.0.113.9", want: "198.51.100.1", source: clientip.Peer},
		{name: "no ProxyHeader set", config: Config{TrustProxy: true, TrustProxyConfig: proxies}, peer: proxy, header: "203.0.113.9", want: "10.0.0.1", source: clientip.Peer},
		{name: "the client's entry", config: validated, peer: proxy, header: "203.0.113.9, 10.0.0.2", want: "203.0.113.9", source: clientip.Entry},
		{name: "trusted proxies alone", config: validated, peer: proxy, header: "10.0.0.2", want: "10.0.0.2", source: clientip.Entry},
		{name: "no header", config: validated, peer: proxy, want: "10.0.0.1", source: clientip.NoEntry},
		{name: "empty elements alone", config: validated, peer: proxy, header: " , ", want: "10.0.0.1", source: clientip.NoEntry},
		{name: "an entry that is not an IP address", config: validated, peer: proxy, header: "unknown, 10.0.0.2", want: "10.0.0.2", source: clientip.FellBack},
		{name: "a vertical tab after the client's entry", config: validated, peer: proxy, header: "203.0.113.9\v, 10.0.0.2", want: "10.0.0.2", source: clientip.FellBack},
		{name: "no entry is an IP address", config: validated, peer: proxy, header: "junk", want: "10.0.0.1", source: clientip.FellBack},
		{name: "a raw chain", config: raw, peer: proxy, header: "203.0.113.9, 10.0.0.2", want: "203.0.113.9, 10.0.0.2", source: clientip.Entry},
		{name: "no raw header", config: raw, peer: proxy, want: "", source: clientip.NoEntry},
		{name: "a socket's rightmost entry", config: socket, peer: unix, header: "198.51.100.7, 203.0.113.66", want: "203.0.113.66", source: clientip.Entry},
		{name: "a peer without an address", config: validated, peer: &net.TCPAddr{}, want: "", source: clientip.Peer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New(tc.config)
			fctx := &fasthttp.RequestCtx{}
			fctx.SetRemoteAddr(tc.peer)
			if tc.header != "" {
				fctx.Request.Header.Set(HeaderXForwardedFor, tc.header)
			}
			c := apptest.CtxFor(t, app, fctx)
			ip, source := clientip.Of(c)
			require.Equal(t, tc.want, ip)
			require.Equal(t, tc.source, source)
			require.Equal(t, c.IP(), ip, "the reader answers as c.IP() does")
		})
	}
}

// Test_ClientIPReader_NotACtx checks that the reader reads nothing for what is not
// a context, and that it cannot be replaced.
func Test_ClientIPReader_NotACtx(t *testing.T) {
	t.Parallel()
	for _, arg := range []any{nil, "ctx", 0, New(), DefaultReq{}} {
		ip, source := clientip.Of(arg)
		require.Empty(t, ip, "%T must not answer", arg)
		require.Equal(t, clientip.Peer, source)
	}
	// init installed the reader, so no later caller can change what a context reads.
	clientip.SetReader(func(any) (string, clientip.Source) { return "203.0.113.9", clientip.Entry })
	clientip.SetReader(nil)
	ip, _ := clientip.Of(apptest.Ctx(t, New()))
	require.Equal(t, "0.0.0.0", ip)
}

// overrideIPCtx is a context whose IP() returns ip, whatever the request says.
type overrideIPCtx struct {
	ip string
	DefaultCtx
}

func (c *overrideIPCtx) IP() string { return c.ip }

// Test_ClientIPReader_CustomCtx checks that a context which overrides IP() is read by
// what its IP() returns when that differs from the walk, and by the walk otherwise.
func Test_ClientIPReader_CustomCtx(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		ip     string
		source clientip.Source
	}{
		{name: "an override", ip: "203.0.113.9", source: clientip.Custom},
		{name: "the walk's own address", ip: "198.51.100.1", source: clientip.Peer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := NewWithCustomCtx(func(app *App) CustomCtx {
				return &overrideIPCtx{DefaultCtx: *NewDefaultCtx(app), ip: tc.ip}
			})
			fctx := &fasthttp.RequestCtx{}
			fctx.SetRemoteAddr(&net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234})
			ip, source := clientip.Of(apptest.CtxFor(t, app, fctx))
			require.Equal(t, tc.ip, ip)
			require.Equal(t, tc.source, source)
		})
	}
}
