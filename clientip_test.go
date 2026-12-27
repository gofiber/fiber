package fiber

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/clientip"
)

// Test_ClientIPReader checks that the reader installed for middleware reads a request the
// way c.IP() does. It passes client-address resolution the peer, the trust settings, the
// ProxyHeader and EnableIPValidation, and answers with what c.IP() returns, where that
// came from and how the peer is connected. The rules of the walk are tested in
// internal/clientip.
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
	onSocket := func(ip string, source clientip.Source) clientip.Address {
		return clientip.Address{IP: ip, Source: source, Peer: clientip.OnUnixSocket, UnixSocket: true}
	}
	for _, tc := range []struct {
		config Config
		peer   net.Addr
		name   string
		header string
		want   clientip.Address
	}{
		{name: "a peer that is no trusted proxy", config: validated, peer: untrusted, header: "203.0.113.9", want: clientip.Address{IP: "198.51.100.1"}},
		{name: "no ProxyHeader set", config: Config{TrustProxy: true, TrustProxyConfig: proxies}, peer: proxy, header: "203.0.113.9", want: clientip.Address{IP: "10.0.0.1"}},
		{name: "the client's entry", config: validated, peer: proxy, header: "203.0.113.9, 10.0.0.2", want: clientip.Address{IP: "203.0.113.9", Source: clientip.ClientEntry}},
		{name: "trusted proxies alone", config: validated, peer: proxy, header: "10.0.0.2", want: clientip.Address{IP: "10.0.0.2", Source: clientip.LeftmostProxy}},
		{name: "no header", config: validated, peer: proxy, want: clientip.Address{IP: "10.0.0.1", Source: clientip.NoEntry}},
		{name: "an entry that is not an IP address", config: validated, peer: proxy, header: "unknown, 10.0.0.2", want: clientip.Address{IP: "10.0.0.2", Source: clientip.FellBack}},
		{name: "a raw chain", config: raw, peer: proxy, header: "203.0.113.9, 10.0.0.2", want: clientip.Address{IP: "203.0.113.9, 10.0.0.2", Source: clientip.RawValue}},
		{name: "no raw header", config: raw, peer: proxy, want: clientip.Address{Source: clientip.NoEntry}},
		{name: "a socket's rightmost entry", config: socket, peer: unix, header: "198.51.100.7, 203.0.113.66", want: onSocket("203.0.113.66", clientip.ClientEntry)},
		{name: "a socket that is no trusted proxy", config: validated, peer: unix, header: "203.0.113.9", want: onSocket("0.0.0.0", clientip.Peer)},
		{name: "a peer without an address", config: validated, peer: &net.TCPAddr{}, want: clientip.Address{}},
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
			client := clientip.Of(c)
			require.Equal(t, tc.want, client)
			require.Equal(t, c.IP(), client.IP, "the reader answers as c.IP() does")
		})
	}
}

// Test_ClientIPReader_NotACtx checks that the reader reads nothing for what is not
// a context, and that it cannot be replaced.
func Test_ClientIPReader_NotACtx(t *testing.T) {
	t.Parallel()
	for _, arg := range []any{nil, "ctx", 0, New(), DefaultReq{}} {
		require.Equal(t, clientip.Address{}, clientip.Of(arg), "%T must not answer", arg)
	}
	// init installed the reader, so no later caller can change what a context reads.
	clientip.SetReader(func(any) clientip.Address { return clientip.Address{IP: "203.0.113.9", Source: clientip.ClientEntry} })
	clientip.SetReader(nil)
	require.Equal(t, "0.0.0.0", clientip.Of(apptest.Ctx(t, New())).IP)
}

// overrideCtx is a context whose IP() returns ip and whose IsFromUnixSocket() returns
// socket, whatever the request says.
type overrideCtx struct {
	ip string
	DefaultCtx
	socket bool
}

func (c *overrideCtx) IP() string { return c.ip }

func (c *overrideCtx) IsFromUnixSocket() bool { return c.socket }

// socketCtx is a context that overrides IsFromUnixSocket() but not IP().
type socketCtx struct {
	DefaultCtx
	socket bool
}

func (c *socketCtx) IsFromUnixSocket() bool { return c.socket }

// baseIPCtx and derivedIPCtx check that an IP() override inherited through an embedded
// type is still recognized as an override.
type baseIPCtx struct{ DefaultCtx }

func (*baseIPCtx) IP() string { return "203.0.113.9" }

type derivedIPCtx struct{ baseIPCtx }

// Test_ClientIPReader_CustomCtx checks that a context which overrides IP() without asking
// Fiber is read as custom, even when it returns the walk's own address. It also checks that
// the context's IsFromUnixSocket() decides whether the request came over a Unix socket
// and that a context that does not override IP() keeps the walk's source.
func Test_ClientIPReader_CustomCtx(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		ip     string
		want   clientip.Address
		socket bool
	}{
		{name: "an override", ip: "203.0.113.9", want: clientip.Address{IP: "203.0.113.9", Source: clientip.Custom}},
		{name: "an override of the walk's own address", ip: "198.51.100.1", want: clientip.Address{IP: "198.51.100.1", Source: clientip.Custom}},
		{name: "an override and a socket", ip: "198.51.100.1", socket: true, want: clientip.Address{IP: "198.51.100.1", Source: clientip.Custom, UnixSocket: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := NewWithCustomCtx(func(app *App) CustomCtx {
				return &overrideCtx{DefaultCtx: *NewDefaultCtx(app), ip: tc.ip, socket: tc.socket}
			})
			fctx := &fasthttp.RequestCtx{}
			fctx.SetRemoteAddr(&net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234})
			require.Equal(t, tc.want, clientip.Of(apptest.CtxFor(t, app, fctx)))
		})
	}
	t.Run("a context without an IP override", func(t *testing.T) {
		t.Parallel()
		app := NewWithCustomCtx(func(app *App) CustomCtx {
			return &socketCtx{DefaultCtx: *NewDefaultCtx(app), socket: true}
		})
		fctx := &fasthttp.RequestCtx{}
		fctx.SetRemoteAddr(&net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234})
		want := clientip.Address{IP: "198.51.100.1", Source: clientip.Peer, UnixSocket: true}
		require.Equal(t, want, clientip.Of(apptest.CtxFor(t, app, fctx)))
	})
	t.Run("an inherited IP override", func(t *testing.T) {
		t.Parallel()
		app := NewWithCustomCtx(func(app *App) CustomCtx {
			return &derivedIPCtx{baseIPCtx: baseIPCtx{DefaultCtx: *NewDefaultCtx(app)}}
		})
		fctx := &fasthttp.RequestCtx{}
		fctx.SetRemoteAddr(&net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234})
		want := clientip.Address{IP: "203.0.113.9", Source: clientip.Custom}
		require.Equal(t, want, clientip.Of(apptest.CtxFor(t, app, fctx)))
	})
	t.Run("Fiber's IP() asked by the previous request", func(t *testing.T) {
		t.Parallel()
		app := NewWithCustomCtx(func(app *App) CustomCtx {
			return &overrideCtx{DefaultCtx: *NewDefaultCtx(app), ip: "198.51.100.1"}
		})
		fctx := &fasthttp.RequestCtx{}
		fctx.SetRemoteAddr(&net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234})
		c, ok := apptest.CtxFor(t, app, fctx).(*overrideCtx)
		require.True(t, ok)
		require.Equal(t, "198.51.100.1", c.DefaultCtx.IP())
		require.Equal(t, clientip.Peer, clientip.Of(c).Source)
		c.Reset(fctx)
		require.Equal(t, clientip.Custom, clientip.Of(c).Source)
	})
}
