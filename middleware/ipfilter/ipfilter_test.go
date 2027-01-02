package ipfilter

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/loggertest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// behindProxy is the config of an app that takes the client from X-Forwarded-For, sent by the
// in-memory peer (0.0.0.0) it trusts, and validates the chain so that c.IP() is one address.
var behindProxy = fiber.Config{
	TrustProxy:         true,
	ProxyHeader:        fiber.HeaderXForwardedFor,
	EnableIPValidation: true,
	TrustProxyConfig:   fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
}

// rawChain is behindProxy without validation: c.IP() is X-Forwarded-For as sent, chain and all.
var rawChain = fiber.Config{
	TrustProxy:       true,
	ProxyHeader:      fiber.HeaderXForwardedFor,
	TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
}

// newApp returns an app built from appConfig that answers GET / with 200 behind filter.
func newApp(filter fiber.Handler, appConfig ...fiber.Config) *fiber.App {
	app := fiber.New(appConfig...)
	app.Use(filter)
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	return app
}

// fromClient returns a GET / whose X-Forwarded-For names client.
func fromClient(client string) *http.Request {
	return apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderXForwardedFor, client))
}

// serve sends GET / to app from the peer remote, with the header name and value pairs given,
// and returns the status of the response.
func serve(tb testing.TB, app *fiber.App, remote net.Addr, header ...string) int {
	tb.Helper()
	var req fasthttp.Request
	if app.Config().DisableHeaderNormalizing {
		req.Header.DisableNormalizing() // as the server does: names stay as sent
	}
	req.SetRequestURI("http://example.com/")
	for name, value := range apptest.Pairs(header) {
		req.Header.Set(name, value)
	}
	fctx := &fasthttp.RequestCtx{}
	fctx.Init(&req, remote, nil)
	app.Handler()(fctx)
	return fctx.Response.StatusCode()
}

func Test_IPFilter_ConfigPanics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		msg    string
		config Config
	}{
		{name: "no rules", config: Config{}, msg: "AllowedIPs, DeniedIPs or AllowedIPsFunc is required"},
		{name: "unparsable allowed entry", config: Config{AllowedIPs: []string{"not-an-ip"}}, msg: `AllowedIPs: "not-an-ip"`},
		{name: "unparsable denied entry", config: Config{DeniedIPs: []string{"10.0.0.0/33"}}, msg: `DeniedIPs: "10.0.0.0/33"`},
		{name: "host bits set", config: Config{AllowedIPs: []string{"192.168.1.10/24"}}, msg: "192.168.1.0/24"},
		{name: "zoned entry", config: Config{DeniedIPs: []string{"fe80::1%eth0"}}, msg: "zone"},
		{name: "short IPv4-mapped prefix", config: Config{AllowedIPs: []string{"::ffff:0:0/80"}}, msg: "/96"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				New(tc.config)
			}()
			require.NotNil(t, recovered, "New must panic")
			require.Contains(t, fmt.Sprint(recovered), tc.msg)
		})
	}
}

func Test_IPFilter_Decisions(t *testing.T) {
	t.Parallel()
	admitOnly := func(want string) func(netip.Addr) bool {
		return func(ip netip.Addr) bool { return ip == netip.MustParseAddr(want) }
	}
	never := func(netip.Addr) bool { return false }
	always := func(netip.Addr) bool { return true }
	for _, tc := range []struct {
		name   string
		client string
		config Config
		want   int
	}{
		{name: "allowed range", config: Config{AllowedIPs: []string{"10.0.0.0/8"}}, client: "10.1.2.3", want: fiber.StatusOK},
		{name: "outside the allowed range", config: Config{AllowedIPs: []string{"10.0.0.0/8"}}, client: "11.0.0.1", want: fiber.StatusForbidden},
		{name: "IPv4-mapped client in the allowed range", config: Config{AllowedIPs: []string{"10.0.0.0/8"}}, client: "::ffff:10.1.2.3", want: fiber.StatusOK},
		{name: "allowed IPv6 range", config: Config{AllowedIPs: []string{"2001:db8::/32"}}, client: "2001:db8::1", want: fiber.StatusOK},
		{name: "outside the allowed IPv6 range", config: Config{AllowedIPs: []string{"2001:db8::/32"}}, client: "2001:db9::1", want: fiber.StatusForbidden},
		{name: "denied range", config: Config{DeniedIPs: []string{"10.0.0.0/8"}}, client: "10.1.2.3", want: fiber.StatusForbidden},
		{name: "outside the denied range", config: Config{DeniedIPs: []string{"10.0.0.0/8"}}, client: "11.0.0.1", want: fiber.StatusOK},
		{name: "denied beats allowed", config: Config{DeniedIPs: []string{"10.0.0.5"}, AllowedIPs: []string{"10.0.0.0/8"}}, client: "10.0.0.5", want: fiber.StatusForbidden},
		{name: "allowed beside a denied address", config: Config{DeniedIPs: []string{"10.0.0.5"}, AllowedIPs: []string{"10.0.0.0/8"}}, client: "10.0.0.6", want: fiber.StatusOK},
		{name: "matching neither list, with an allow list", config: Config{DeniedIPs: []string{"10.0.0.5"}, AllowedIPs: []string{"10.0.0.0/8"}}, client: "11.0.0.1", want: fiber.StatusForbidden},
		{name: "func admits", config: Config{AllowedIPsFunc: admitOnly("203.0.113.7")}, client: "203.0.113.7", want: fiber.StatusOK},
		{name: "func refuses", config: Config{AllowedIPsFunc: admitOnly("203.0.113.7")}, client: "203.0.113.8", want: fiber.StatusForbidden},
		{name: "func gets the unmapped address", config: Config{AllowedIPsFunc: admitOnly("203.0.113.7")}, client: "::ffff:203.0.113.7", want: fiber.StatusOK},
		{name: "allowed entry before the func", config: Config{AllowedIPs: []string{"10.0.0.0/8"}, AllowedIPsFunc: never}, client: "10.1.2.3", want: fiber.StatusOK},
		{name: "func when no allowed entry matches", config: Config{AllowedIPs: []string{"10.0.0.0/8"}, AllowedIPsFunc: always}, client: "11.0.0.1", want: fiber.StatusOK},
		{name: "denied entry before the func", config: Config{DeniedIPs: []string{"10.0.0.5"}, AllowedIPsFunc: always}, client: "10.0.0.5", want: fiber.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			apptest.Expect(t, newApp(New(tc.config), behindProxy), fromClient(tc.client), tc.want)
		})
	}
}

func Test_IPFilter_UnusableClientIP(t *testing.T) {
	t.Parallel()
	realIP := fiber.Config{TrustProxy: true, ProxyHeader: "X-Real-IP", TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}}
	// The deny list admits every address it can judge, so a refusal means the address could not be judged.
	config := Config{DeniedIPs: []string{"192.0.2.0/24"}}
	for _, tc := range []struct {
		appConfig fiber.Config
		name      string
		header    []string
		want      int
	}{
		{name: "one address without validation", appConfig: rawChain, header: []string{fiber.HeaderXForwardedFor, "10.1.2.3"}, want: fiber.StatusOK},
		{name: "raw chain without validation", appConfig: rawChain, header: []string{fiber.HeaderXForwardedFor, "10.1.2.3, 11.0.0.1"}, want: fiber.StatusForbidden},
		{name: "proxy header missing", appConfig: rawChain, want: fiber.StatusForbidden},
		{name: "zoned address", appConfig: realIP, header: []string{"X-Real-IP", "fe80::1%eth0"}, want: fiber.StatusForbidden},
		{name: "not an address", appConfig: realIP, header: []string{"X-Real-IP", "unknown"}, want: fiber.StatusForbidden},
		{name: "0.0.0.0 without validation", appConfig: realIP, header: []string{"X-Real-IP", "0.0.0.0"}, want: fiber.StatusOK},
		// With validation, a chain whose last entry is not an IP address makes c.IP() the trusted proxy itself.
		{name: "IP:port entry with validation", appConfig: behindProxy, header: []string{fiber.HeaderXForwardedFor, "203.0.113.9:51234"}, want: fiber.StatusForbidden},
		{name: "unknown entry with validation", appConfig: behindProxy, header: []string{fiber.HeaderXForwardedFor, "unknown"}, want: fiber.StatusForbidden},
		{name: "client left of an IP:port entry", appConfig: behindProxy, header: []string{fiber.HeaderXForwardedFor, "10.1.2.3, 203.0.113.9:51234"}, want: fiber.StatusForbidden},
		{name: "proxy header missing with validation", appConfig: behindProxy, want: fiber.StatusOK},
		{name: "proxy names itself with validation", appConfig: behindProxy, header: []string{fiber.HeaderXForwardedFor, "0.0.0.0"}, want: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := make([]apptest.Option, 0, 1)
			for name, value := range apptest.Pairs(tc.header) {
				opts = append(opts, apptest.WithHeader(name, value))
			}
			apptest.Expect(t, newApp(New(config), tc.appConfig), apptest.Req(fiber.MethodGet, "/", opts...), tc.want)
		})
	}
}

// Test_IPFilter_TrustedProxyInPlaceOfClient covers a chain behind several trusted proxies. An entry that is
// not an IP address ends c.IP()'s walk of the chain, which then returns the last trusted proxy it passed: that
// address stands in for a client the chain does not name, so it is refused, whatever list covers the proxy.
func Test_IPFilter_TrustedProxyInPlaceOfClient(t *testing.T) {
	t.Parallel()
	// The peer, 0.0.0.0, is the inner proxy and 10.0.0.2 the outer one.
	hops, private, socket := behindProxy, behindProxy, behindProxy
	hops.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0", "10.0.0.2"}}
	private.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}, Private: true}
	socket.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: []string{"10.0.0.2"}, UnixSocket: true}
	proxies := Config{AllowedIPs: []string{"10.0.0.0/8"}}     // an allow list that covers the proxies
	clients := Config{AllowedIPs: []string{"203.0.113.0/24"}} // one that covers the client
	onSocket := Config{AllowedIPs: []string{"10.0.0.0/8"}, AllowUnixSocket: true}
	tcp := &net.TCPAddr{IP: net.IPv4zero, Port: 1234}
	for _, tc := range []struct {
		appConfig fiber.Config
		peer      net.Addr
		name      string
		chain     string
		config    Config
		want      int
	}{
		{name: "IP:port left of a trusted proxy", appConfig: hops, config: proxies, chain: "203.0.113.9:51234, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "unknown left of a trusted proxy", appConfig: hops, config: proxies, chain: "unknown, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "IP:port of a denied client", appConfig: hops, config: Config{DeniedIPs: []string{"203.0.113.0/24"}}, chain: "203.0.113.9:51234, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "unknown left of the peer's own address", appConfig: hops, config: Config{AllowedIPs: []string{"0.0.0.0"}}, chain: "unknown, 0.0.0.0", want: fiber.StatusForbidden},
		// The HTTP parser refuses a vertical tab, but an adaptor or a middleware can set one. The walk then reads no
		// IP address in that entry, and the filter has to agree with it.
		{name: "vertical tab after the client, set in code", appConfig: hops, config: proxies, chain: "203.0.113.66\v, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "unknown left of the client is no matter", appConfig: hops, config: clients, chain: "unknown, 203.0.113.9, 10.0.0.2", want: fiber.StatusOK},
		{name: "and the client is the one judged", appConfig: hops, config: proxies, chain: "unknown, 203.0.113.9, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "client and trusted proxy", appConfig: hops, config: clients, chain: "203.0.113.9, 10.0.0.2", want: fiber.StatusOK},
		{name: "a trusted proxy's own request", appConfig: hops, config: proxies, chain: "10.0.0.2", want: fiber.StatusOK},
		{name: "private ranges trusted, unknown left of a proxy", appConfig: private, config: proxies, chain: "unknown, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "private ranges trusted, junk left of two proxies", appConfig: private, config: proxies, chain: "junk, 10.9.9.9, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "private ranges trusted, unknown left of the client", appConfig: private, config: clients, chain: "unknown, 203.0.113.9, 10.0.0.2", want: fiber.StatusOK},
		{name: "private ranges trusted, a proxy's own request", appConfig: private, config: proxies, chain: "10.0.0.2", want: fiber.StatusOK},
		// A chain of trusted proxies alone is judged by its leftmost entry, which a client can write when a proxy
		// passes the header on unchanged.
		{name: "private ranges trusted, the leftmost of two proxies", appConfig: private, config: Config{AllowedIPs: []string{"10.9.9.9"}}, chain: "10.9.9.9, 10.0.0.2", want: fiber.StatusOK},
		{name: "private ranges trusted, not the proxy right of it", appConfig: private, config: Config{AllowedIPs: []string{"10.0.0.2"}}, chain: "10.9.9.9, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "Unix socket, unknown left of a trusted proxy", appConfig: socket, config: onSocket, peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, chain: "unknown, 10.0.0.2", want: fiber.StatusForbidden},
		{name: "Unix socket, client and trusted proxy", appConfig: socket, config: Config{AllowedIPs: []string{"203.0.113.0/24"}}, peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, chain: "203.0.113.9, 10.0.0.2", want: fiber.StatusOK},
		{name: "Unix socket, client not allowed", appConfig: socket, config: onSocket, peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, chain: "203.0.113.9, 10.0.0.2", want: fiber.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer := tc.peer
			if peer == nil {
				peer = tcp
			}
			require.Equal(t, tc.want, serve(t, newApp(New(tc.config), tc.appConfig), peer, fiber.HeaderXForwardedFor, tc.chain))
		})
	}
}

// Test_IPFilter_InMemoryPeer pins that the TCP peer app.Test reports, 0.0.0.0, is judged like any
// address, so an app's own tests reach its routes unless its lists say otherwise.
func Test_IPFilter_InMemoryPeer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		config Config
		want   int
	}{
		{name: "deny list without it", config: Config{DeniedIPs: []string{"192.0.2.0/24"}}, want: fiber.StatusOK},
		{name: "allow list without it", config: Config{AllowedIPs: []string{"10.0.0.0/8"}}, want: fiber.StatusForbidden},
		{name: "allow list naming it", config: Config{AllowedIPs: []string{"0.0.0.0"}}, want: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			apptest.Expect(t, newApp(New(tc.config)), "/", tc.want)
		})
	}
}

func Test_IPFilter_UseRemoteIP(t *testing.T) {
	t.Parallel()
	// The app trusts every IPv4 peer to name the client, but the filter judges the peer itself.
	appConfig := behindProxy
	appConfig.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0/0"}}
	app := newApp(New(Config{UseRemoteIP: true, AllowedIPs: []string{"198.51.100.0/24"}}), appConfig)
	peer := net.ParseIP("198.51.100.1")
	require.Equal(t, fiber.StatusOK, serve(t, app, &net.TCPAddr{IP: peer.To4(), Port: 1234}, fiber.HeaderXForwardedFor, "11.0.0.1"))
	require.Equal(t, fiber.StatusOK, serve(t, app, &net.TCPAddr{IP: peer.To16(), Port: 1234}, fiber.HeaderXForwardedFor, "11.0.0.1"))
	other := &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1234}
	require.Equal(t, fiber.StatusForbidden, serve(t, app, other, fiber.HeaderXForwardedFor, "198.51.100.7"))

	// AllowedIPsFunc gets the 16-byte form of an IPv4 peer as IPv4.
	want := netip.MustParseAddr("198.51.100.1")
	app = newApp(New(Config{UseRemoteIP: true, AllowedIPsFunc: func(ip netip.Addr) bool { return ip == want }}), appConfig)
	require.Equal(t, fiber.StatusOK, serve(t, app, &net.TCPAddr{IP: peer.To16(), Port: 1234}))
}

// pipeAddr is the address of a peer that is not on TCP, UDP or a Unix socket, such as an in-memory pipe.
type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// Test_IPFilter_PeerNotOnTCP pins that a UDP peer is judged by its own address, as c.IP() and UseRemoteIP
// read it, and that the 0.0.0.0 standing for a peer on any other transport names no client address.
func Test_IPFilter_PeerNotOnTCP(t *testing.T) {
	t.Parallel()
	udp := &net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234}
	deny := []string{"192.0.2.0/24"}
	for _, tc := range []struct {
		peer   net.Addr
		name   string
		config Config
		want   int
	}{
		{name: "UDP peer denied", peer: udp, config: Config{DeniedIPs: []string{"198.51.100.0/24"}}, want: fiber.StatusForbidden},
		{name: "UDP peer allowed", peer: udp, config: Config{AllowedIPs: []string{"198.51.100.0/24"}}, want: fiber.StatusOK},
		{name: "UDP peer outside the deny list", peer: udp, config: Config{DeniedIPs: deny}, want: fiber.StatusOK},
		{name: "pipe peer", peer: pipeAddr{}, config: Config{DeniedIPs: deny}, want: fiber.StatusForbidden},
		{name: "pipe peer, allow list naming 0.0.0.0", peer: pipeAddr{}, config: Config{AllowedIPs: []string{"0.0.0.0"}}, want: fiber.StatusForbidden},
		{name: "UDP peer at 0.0.0.0, allow list naming it", peer: &net.UDPAddr{IP: net.IPv4zero, Port: 1234}, config: Config{AllowedIPs: []string{"0.0.0.0"}}, want: fiber.StatusOK},
		{name: "pipe peer, AllowUnixSocket", peer: pipeAddr{}, config: Config{DeniedIPs: deny, AllowUnixSocket: true}, want: fiber.StatusForbidden},
		{name: "remote pipe peer", peer: pipeAddr{}, config: Config{UseRemoteIP: true, DeniedIPs: deny}, want: fiber.StatusForbidden},
		{name: "remote UDP peer denied", peer: udp, config: Config{UseRemoteIP: true, DeniedIPs: []string{"198.51.100.0/24"}}, want: fiber.StatusForbidden},
		{name: "remote UDP peer allowed", peer: udp, config: Config{UseRemoteIP: true, AllowedIPs: []string{"198.51.100.0/24"}}, want: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, serve(t, newApp(New(tc.config)), tc.peer))
		})
	}
}

// Test_IPFilter_ClientAddress pins what the filter judges for each way c.IP() can come about: the client
// address, or, when the request names none, the cause its warning gives.
func Test_IPFilter_ClientAddress(t *testing.T) {
	t.Parallel()
	tcp := &net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234}
	inMemory := &net.TCPAddr{IP: net.IPv4zero, Port: 1234}
	socket := &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}
	// realIP and twoHops trust the in-memory peer; fromPeer trusts tcp alone, so an entry of 0.0.0.0 is a client's.
	realIP := fiber.Config{TrustProxy: true, ProxyHeader: "X-Real-IP", TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}}
	twoHops, fromPeer := behindProxy, behindProxy
	twoHops.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0", "10.0.0.2"}}
	fromPeer.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: []string{"198.51.100.1"}}
	// rawSocket and onSocket trust the socket alone; hopsOnSocket trusts 0.0.0.0 and 10.0.0.2 behind it as well.
	rawSocket := fiber.Config{TrustProxy: true, ProxyHeader: "X-Real-IP", TrustProxyConfig: fiber.TrustProxyConfig{UnixSocket: true}}
	onSocket := fiber.Config{TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true, TrustProxyConfig: fiber.TrustProxyConfig{UnixSocket: true}}
	hopsOnSocket := onSocket
	hopsOnSocket.TrustProxyConfig.Proxies = []string{"0.0.0.0", "10.0.0.2"}
	xff := func(chain string) []string { return []string{fiber.HeaderXForwardedFor, chain} }
	xRealIP := func(value string) []string { return []string{"X-Real-IP", value} }
	for _, tc := range []struct {
		appConfig fiber.Config
		peer      net.Addr
		ctx       func(app *fiber.App) fiber.CustomCtx
		name      string
		addr      string // the address judged, for a request that names one
		header    []string
		want      cause
		remote    bool
	}{
		// No ProxyHeader is read: c.IP() is the peer's.
		{name: "TCP peer", peer: tcp, addr: "198.51.100.1"},
		{name: "UDP peer", peer: &net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234}, addr: "198.51.100.1"},
		{name: "in-memory TCP peer at 0.0.0.0", peer: inMemory, addr: "0.0.0.0"},
		{name: "TCP peer without an IP", peer: &net.TCPAddr{}, want: causeNoPeerIP},
		{name: "Unix socket", peer: socket, want: causeUnixSocket},
		{name: "pipe peer", peer: pipeAddr{}, want: causeNotOnTCPOrUDP},
		{name: "a pipe peer's header is not read", appConfig: rawSocket, peer: pipeAddr{}, header: xRealIP("203.0.113.9"), want: causeNotOnTCPOrUDP},
		{name: "TCP peer, UseRemoteIP", peer: tcp, remote: true, addr: "198.51.100.1"},
		{name: "Unix socket, UseRemoteIP", peer: socket, remote: true, want: causeUnixSocketPeer},
		{name: "pipe peer, UseRemoteIP", peer: pipeAddr{}, remote: true, want: causeNoPeerIP},
		{name: "TCP peer without an IP, UseRemoteIP", peer: &net.TCPAddr{}, remote: true, want: causeNoPeerIP},
		// Without validation c.IP() is the ProxyHeader as sent.
		{name: "one raw address", appConfig: realIP, peer: inMemory, header: xRealIP("203.0.113.9"), addr: "203.0.113.9"},
		{name: "a raw IPv4-mapped address", appConfig: realIP, peer: inMemory, header: xRealIP("::ffff:203.0.113.9"), addr: "203.0.113.9"},
		{name: "a raw chain", appConfig: rawChain, peer: inMemory, header: xff("203.0.113.9, 10.0.0.2"), want: causeNotOneIP},
		{name: "a raw value that is no address", appConfig: realIP, peer: inMemory, header: xRealIP("unknown"), want: causeNotOneIP},
		{name: "a raw zoned address", appConfig: realIP, peer: inMemory, header: xRealIP("fe80::1%eth0"), want: causeZonedIP},
		{name: "trusted proxy sent no header", appConfig: rawChain, peer: inMemory, want: causeEmptyIP},
		{name: "a raw 0.0.0.0 over TCP", appConfig: realIP, peer: inMemory, header: xRealIP("0.0.0.0"), addr: "0.0.0.0"},
		{name: "a raw address over a Unix socket", appConfig: rawSocket, peer: socket, header: xRealIP("203.0.113.9"), addr: "203.0.113.9"},
		{name: "a raw 0.0.0.0 over a Unix socket", appConfig: rawSocket, peer: socket, header: xRealIP("0.0.0.0"), want: causeHeaderNoIP},
		{name: "a raw :: over a Unix socket", appConfig: rawSocket, peer: socket, header: xRealIP("::"), want: causeHeaderNoIP},
		{name: "a trusted socket sent no header", appConfig: rawSocket, peer: socket, want: causeEmptyIP},
		// With validation c.IP() is where the walk of the chain from the right stops.
		{name: "the client's entry", appConfig: twoHops, peer: inMemory, header: xff("203.0.113.9, 10.0.0.2"), addr: "203.0.113.9"},
		{name: "trusted proxies alone, the leftmost", appConfig: twoHops, peer: inMemory, header: xff("10.0.0.2, 0.0.0.0"), addr: "10.0.0.2"},
		{name: "a client's 0.0.0.0 over TCP", appConfig: fromPeer, peer: tcp, header: xff("0.0.0.0"), addr: "0.0.0.0"},
		{name: "no entry, the proxy's own address", appConfig: behindProxy, peer: inMemory, addr: "0.0.0.0"},
		{name: "empty elements alone, the proxy's own address", appConfig: behindProxy, peer: inMemory, header: xff(" , "), addr: "0.0.0.0"},
		{name: "trusted proxy sent IP:port", appConfig: behindProxy, peer: inMemory, header: xff("203.0.113.9:51234"), want: causeFellBack},
		{name: "IP:port left of a second trusted proxy", appConfig: twoHops, peer: inMemory, header: xff("203.0.113.9:51234, 10.0.0.2"), want: causeFellBack},
		{name: "the client's entry over a Unix socket", appConfig: hopsOnSocket, peer: socket, header: xff("203.0.113.9, 10.0.0.2"), addr: "203.0.113.9"},
		{name: "a client's 0.0.0.0 over a Unix socket", appConfig: onSocket, peer: socket, header: xff("0.0.0.0"), want: causeHeaderNoIP},
		{name: "a client's :: over a Unix socket", appConfig: onSocket, peer: socket, header: xff("::"), want: causeHeaderNoIP},
		{name: "trusted proxies alone over a Unix socket, the leftmost 0.0.0.0", appConfig: hopsOnSocket, peer: socket, header: xff("0.0.0.0, 10.0.0.2"), want: causeHeaderNoIP},
		{name: "fell back to the Unix socket", appConfig: onSocket, peer: socket, header: xff("unknown"), want: causeHeaderNoIP},
		{name: "fell back to a trusted proxy over a Unix socket", appConfig: hopsOnSocket, peer: socket, header: xff("unknown, 10.0.0.2"), want: causeFellBack},
		{name: "no entry over a Unix socket", appConfig: onSocket, peer: socket, want: causeUnixSocket},
		{name: "empty elements alone over a Unix socket", appConfig: onSocket, peer: socket, header: xff(" , "), want: causeUnixSocket},
		// A context that overrides IP() is judged by what its IP() returns.
		{name: "an override", peer: tcp, ctx: withIP("203.0.113.9"), addr: "203.0.113.9"},
		{name: "an override that returns the walk's address", peer: tcp, ctx: withIP("198.51.100.1"), addr: "198.51.100.1"},
		{name: "an override that is no address", peer: tcp, ctx: withIP("unknown"), want: causeCustomIP},
		{name: "an empty override", peer: tcp, ctx: withIP(""), want: causeCustomIP},
		{name: "an override of 0.0.0.0", peer: tcp, ctx: withIP("0.0.0.0"), want: causeCustomIP},
		{name: "an override of a zoned address", peer: tcp, ctx: withIP("fe80::1%eth0"), want: causeZonedIP},
		// A context that overrides IsFromUnixSocket() decides whether a peer without an address is on a socket.
		{name: "a pipe the context calls a Unix socket", peer: pipeAddr{}, ctx: socketSays(true), want: causeUnixSocket},
		{name: "a Unix socket the context says is not one", peer: socket, ctx: socketSays(false), want: causeNotOnTCPOrUDP},
		{name: "a TCP peer at 0.0.0.0 the context calls a Unix socket", peer: inMemory, ctx: socketSays(true), addr: "0.0.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fctx := &fasthttp.RequestCtx{}
			fctx.Init(&fasthttp.Request{}, tc.peer, nil)
			for name, value := range apptest.Pairs(tc.header) {
				fctx.Request.Header.Set(name, value)
			}
			app := fiber.New(tc.appConfig)
			if tc.ctx != nil {
				app = fiber.NewWithCustomCtx(tc.ctx, tc.appConfig)
			}
			find := clientIPAddr
			if tc.remote {
				find = remoteAddr
			}
			addr, why, _ := find(apptest.CtxFor(t, app, fctx))
			if tc.addr == "" {
				require.Equal(t, tc.want, why)
				require.Equal(t, netip.Addr{}, addr)
				return
			}
			require.Zero(t, why, "the request names its client")
			require.Equal(t, netip.MustParseAddr(tc.addr), addr)
		})
	}
}

// Test_IPFilter_ContextSaysUnixSocket pins that AllowUnixSocket follows a context that overrides
// IsFromUnixSocket(), both for a peer without an address and for a trusted proxy that sent no ProxyHeader.
func Test_IPFilter_ContextSaysUnixSocket(t *testing.T) {
	t.Parallel()
	socket := &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}
	rawSocket := fiber.Config{TrustProxy: true, ProxyHeader: "X-Real-IP", TrustProxyConfig: fiber.TrustProxyConfig{UnixSocket: true}}
	for _, tc := range []struct {
		appConfig fiber.Config
		peer      net.Addr
		name      string
		want      int
		socket    bool
	}{
		{name: "a pipe it calls a socket", peer: pipeAddr{}, socket: true, want: fiber.StatusOK},
		{name: "a socket it says is not one", peer: socket, want: fiber.StatusForbidden},
		{name: "a trusted TCP proxy it calls a socket sent no header", appConfig: rawChain, peer: &net.TCPAddr{IP: net.IPv4zero}, socket: true, want: fiber.StatusOK},
		{name: "a trusted socket it says is not one sent no header", appConfig: rawSocket, peer: socket, want: fiber.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.NewWithCustomCtx(socketSays(tc.socket), tc.appConfig)
			app.Use(New(Config{DeniedIPs: []string{"192.0.2.0/24"}, AllowUnixSocket: true}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			require.Equal(t, tc.want, serve(t, app, tc.peer))
		})
	}
}

// fixedIPCtx is a context whose IP() returns ip, whatever the request says.
type fixedIPCtx struct {
	ip string
	fiber.DefaultCtx
}

func (c *fixedIPCtx) IP() string { return c.ip }

// withIP returns the constructor of a fixedIPCtx whose IP() returns ip.
func withIP(ip string) func(app *fiber.App) fiber.CustomCtx {
	return func(app *fiber.App) fiber.CustomCtx {
		return &fixedIPCtx{DefaultCtx: *fiber.NewDefaultCtx(app), ip: ip}
	}
}

// socketCtx is a context whose IsFromUnixSocket() returns socket, whatever the peer is.
type socketCtx struct {
	fiber.DefaultCtx
	socket bool
}

func (c *socketCtx) IsFromUnixSocket() bool { return c.socket }

// socketSays returns the constructor of a socketCtx whose IsFromUnixSocket() returns socket.
func socketSays(socket bool) func(app *fiber.App) fiber.CustomCtx {
	return func(app *fiber.App) fiber.CustomCtx {
		return &socketCtx{DefaultCtx: *fiber.NewDefaultCtx(app), socket: socket}
	}
}

// Test_IPFilter_CustomIP pins that a context which overrides IP() is judged by what
// its IP() returns, not by the address fiber's own walk chooses.
func Test_IPFilter_CustomIP(t *testing.T) {
	t.Parallel()
	peer := &net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234}
	proxy := fiber.Config{TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}}}
	for _, tc := range []struct {
		appConfig fiber.Config
		peer      net.Addr
		name      string
		ip        string
		header    []string
		config    Config
		want      int
	}{
		{name: "a denied override", ip: "203.0.113.9", config: Config{DeniedIPs: []string{"203.0.113.9"}}, want: fiber.StatusForbidden},
		{name: "an allowed override", ip: "203.0.113.9", config: Config{AllowedIPs: []string{"203.0.113.9"}}, want: fiber.StatusOK},
		{name: "not the peer", ip: "203.0.113.9", config: Config{AllowedIPs: []string{"198.51.100.1"}}, want: fiber.StatusForbidden},
		{name: "an override that is no address", ip: "unknown", config: Config{DeniedIPs: []string{"192.0.2.0/24"}}, want: fiber.StatusForbidden},
		{name: "an override of 0.0.0.0", ip: "0.0.0.0", config: Config{DeniedIPs: []string{"192.0.2.0/24"}}, want: fiber.StatusForbidden},
		{name: "an override of ::", ip: "::", config: Config{DeniedIPs: []string{"192.0.2.0/24"}}, want: fiber.StatusForbidden},
		{name: "an override that returns the peer", ip: "198.51.100.1", config: Config{AllowedIPs: []string{"198.51.100.1"}}, want: fiber.StatusOK},
		// An override that matches the socket's 0.0.0.0 must not inherit AllowUnixSocket.
		{name: "an override of 0.0.0.0 over a Unix socket", ip: "0.0.0.0", peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, config: Config{AllowedIPs: []string{"10.0.0.0/8"}, AllowUnixSocket: true}, want: fiber.StatusForbidden},
		// An override that matches the trusted proxy must not inherit the header's FellBack refusal.
		{name: "an override matching the trusted proxy", appConfig: proxy, peer: &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234}, ip: "10.0.0.1", header: []string{fiber.HeaderXForwardedFor, "not-an-ip"}, config: Config{AllowedIPs: []string{"10.0.0.1"}}, want: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
				return &fixedIPCtx{DefaultCtx: *fiber.NewDefaultCtx(app), ip: tc.ip}
			}, tc.appConfig)
			app.Use(New(tc.config))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			remote := tc.peer
			if remote == nil {
				remote = peer
			}
			require.Equal(t, tc.want, serve(t, app, remote, tc.header...))
		})
	}
}

func Test_IPFilter_UnixSocket(t *testing.T) {
	t.Parallel()
	socket := &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}
	trustSocket := fiber.Config{TrustProxy: true, ProxyHeader: "X-Real-IP", TrustProxyConfig: fiber.TrustProxyConfig{UnixSocket: true}}
	validatedSocket := trustSocket
	validatedSocket.EnableIPValidation = true
	trustSocketChain := fiber.Config{TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, TrustProxyConfig: fiber.TrustProxyConfig{UnixSocket: true}}
	validatedSocketChain := trustSocketChain
	validatedSocketChain.EnableIPValidation = true
	asSent, validatedAsSent := trustSocket, validatedSocket
	asSent.DisableHeaderNormalizing, validatedAsSent.DisableHeaderNormalizing = true, true
	deny := []string{"192.0.2.0/24"}
	allow := []string{"10.0.0.0/8"}
	for _, tc := range []struct {
		appConfig fiber.Config
		name      string
		header    []string
		config    Config
		want      int
	}{
		{name: "no client address", config: Config{DeniedIPs: deny}, want: fiber.StatusForbidden},
		{name: "no client address, admitted", config: Config{DeniedIPs: deny, AllowUnixSocket: true}, want: fiber.StatusOK},
		{name: "allow list, admitted all the same", config: Config{AllowedIPs: allow, AllowUnixSocket: true}, want: fiber.StatusOK},
		{name: "remote IP", config: Config{UseRemoteIP: true, DeniedIPs: deny}, want: fiber.StatusForbidden},
		{name: "remote IP, admitted", config: Config{UseRemoteIP: true, DeniedIPs: deny, AllowUnixSocket: true}, want: fiber.StatusOK},
		{name: "trusted socket names an allowed client", appConfig: trustSocket, config: Config{AllowedIPs: allow}, header: []string{"X-Real-IP", "10.1.2.3"}, want: fiber.StatusOK},
		{name: "trusted socket names another client", appConfig: trustSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", "11.0.0.1"}, want: fiber.StatusForbidden},
		{name: "trusted socket names no client", appConfig: trustSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, want: fiber.StatusOK},
		// A value from a trusted socket that is not one address may come from the client, so AllowUnixSocket does
		// not admit it.
		{name: "trusted socket names no address", appConfig: trustSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", "junk"}, want: fiber.StatusForbidden},
		{name: "trusted socket names a zoned address", appConfig: trustSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", "fe80::1%eth0"}, want: fiber.StatusForbidden},
		{name: "trusted socket passes a chain", appConfig: trustSocketChain, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{fiber.HeaderXForwardedFor, "10.1.2.3, 11.0.0.1"}, want: fiber.StatusForbidden},
		{name: "trusted socket names 0.0.0.0", appConfig: trustSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", "0.0.0.0"}, want: fiber.StatusForbidden},
		{name: "trusted socket names 0.0.0.0, an allow list naming it", appConfig: trustSocket, config: Config{AllowedIPs: []string{"0.0.0.0"}}, header: []string{"X-Real-IP", "0.0.0.0"}, want: fiber.StatusForbidden},
		{name: "trusted socket header blank", appConfig: trustSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", " , "}, want: fiber.StatusForbidden},
		// With validation, a header holding no valid address makes c.IP() the socket's 0.0.0.0.
		{name: "validated socket header names no address", appConfig: validatedSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", "junk"}, want: fiber.StatusForbidden},
		{name: "validated socket header names 0.0.0.0", appConfig: validatedSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", "0.0.0.0"}, want: fiber.StatusForbidden},
		{name: "validated socket header names 0.0.0.0, an allow list naming it", appConfig: validatedSocket, config: Config{AllowedIPs: []string{"0.0.0.0"}}, header: []string{"X-Real-IP", "0.0.0.0"}, want: fiber.StatusForbidden},
		{name: "validated socket names no client", appConfig: validatedSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, want: fiber.StatusOK},
		{name: "validated socket header blank", appConfig: validatedSocket, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"X-Real-IP", " , "}, want: fiber.StatusOK},
		// With only UnixSocket trusted, c.IP() takes the rightmost entry of a validated chain, the one the proxy on
		// the socket appended, and never one the client wrote left of it.
		{name: "validated socket chain, the rightmost entry", appConfig: validatedSocketChain, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{fiber.HeaderXForwardedFor, "11.0.0.1, 10.1.2.3"}, want: fiber.StatusOK},
		{name: "validated socket chain, not the client's entry left of it", appConfig: validatedSocketChain, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{fiber.HeaderXForwardedFor, "10.1.2.3, 11.0.0.1"}, want: fiber.StatusForbidden},
		{name: "validated socket chain ending in no address", appConfig: validatedSocketChain, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{fiber.HeaderXForwardedFor, "10.1.2.3, unknown"}, want: fiber.StatusForbidden},
		// c.IP() reads the ProxyHeader whatever the case of its name, which DisableHeaderNormalizing keeps as sent.
		{name: "lower-case header names an allowed client", appConfig: asSent, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"x-real-ip", "10.1.2.3"}, want: fiber.StatusOK},
		{name: "lower-case header names 0.0.0.0", appConfig: asSent, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"x-real-ip", "0.0.0.0"}, want: fiber.StatusForbidden},
		{name: "lower-case validated header names no address", appConfig: validatedAsSent, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"x-real-ip", "junk"}, want: fiber.StatusForbidden},
		{name: "lower-case validated header names 0.0.0.0", appConfig: validatedAsSent, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, header: []string{"x-real-ip", "0.0.0.0"}, want: fiber.StatusForbidden},
		{name: "names kept as sent, no header", appConfig: validatedAsSent, config: Config{AllowedIPs: allow, AllowUnixSocket: true}, want: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, serve(t, newApp(New(tc.config), tc.appConfig), socket, tc.header...))
		})
	}
}

func Test_IPFilter_Next(t *testing.T) {
	t.Parallel()
	app := newApp(New(Config{
		AllowedIPs: []string{"10.0.0.0/8"},
		Next:       func(c fiber.Ctx) bool { return c.Get("X-Skip") == "yes" },
	}), behindProxy)
	apptest.Expect(t, app, fromClient("11.0.0.1"), fiber.StatusForbidden)
	skipped := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderXForwardedFor, "11.0.0.1"), apptest.WithHeader("X-Skip", "yes"))
	apptest.Expect(t, app, skipped, fiber.StatusOK)
}

func Test_IPFilter_ErrorHandler(t *testing.T) {
	t.Parallel()
	t.Run("default answers through the app's ErrorHandler", func(t *testing.T) {
		t.Parallel()
		appConfig := behindProxy
		appConfig.ErrorHandler = func(c fiber.Ctx, err error) error {
			if fe, ok := errors.AsType[*fiber.Error](err); ok {
				return c.Status(fe.Code).SendString("app: " + fe.Message)
			}
			return c.Status(fiber.StatusInternalServerError).SendString("unexpected error")
		}
		app := newApp(New(Config{AllowedIPs: []string{"10.0.0.0/8"}}), appConfig)
		apptest.ExpectBody(t, app, fromClient("11.0.0.1"), fiber.StatusForbidden, "app: Forbidden")
	})
	t.Run("a custom ErrorHandler is told why", func(t *testing.T) {
		t.Parallel()
		why := func(c fiber.Ctx, err error) error {
			switch {
			case errors.Is(err, ErrForbiddenIP):
				return c.Status(fiber.StatusForbidden).SendString("forbidden ip")
			case errors.Is(err, ErrNoClientIP):
				return c.Status(fiber.StatusForbidden).SendString("no client ip")
			default:
				return c.Status(fiber.StatusInternalServerError).SendString("unexpected error")
			}
		}
		config := Config{DeniedIPs: []string{"10.0.0.0/8"}, ErrorHandler: why}
		apptest.ExpectBody(t, newApp(New(config), behindProxy), fromClient("10.1.2.3"), fiber.StatusForbidden, "forbidden ip")
		apptest.ExpectBody(t, newApp(New(config), rawChain), fromClient("10.1.2.3, 11.0.0.1"), fiber.StatusForbidden, "no client ip")
	})
}

// Test_IPFilter_WarnsOncePerCause runs serially because it captures the package-global logger.
// conventions:ignore parallel: replaces the package-global logger output and context format
func Test_IPFilter_WarnsOncePerCause(t *testing.T) {
	logged := loggertest.CaptureContextLog(t, "")
	chained := newApp(New(Config{DeniedIPs: []string{"192.0.2.0/24"}}), rawChain)
	// A request from the trusted proxy without the header, such as a health check, warns once...
	for range 2 {
		apptest.Expect(t, chained, "/", fiber.StatusForbidden)
	}
	require.Equal(t, 1, strings.Count(logged.String(), "ipfilter:"))
	// ...and does not hide another cause, which warns once too.
	for range 3 {
		apptest.Expect(t, chained, fromClient("10.1.2.3, 11.0.0.1"), fiber.StatusForbidden)
	}
	require.Equal(t, 2, strings.Count(logged.String(), "ipfilter:"), "one warning per cause")
	require.Contains(t, logged.String(), "EnableIPValidation")
	require.NotContains(t, logged.String(), "10.1.2.3", "the client's header is not logged")

	socket := newApp(New(Config{DeniedIPs: []string{"192.0.2.0/24"}}))
	for range 2 {
		require.Equal(t, fiber.StatusForbidden, serve(t, socket, &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}))
	}
	require.Equal(t, 3, strings.Count(logged.String(), "ipfilter:"), "each middleware warns for itself")
	require.Contains(t, logged.String(), "AllowUnixSocket")
}

func Benchmark_IPFilter(b *testing.B) {
	prefixes := make([]string, 0, 64)
	for i := range 64 {
		prefixes = append(prefixes, fmt.Sprintf("10.%d.0.0/16", i))
	}
	for _, bc := range []struct {
		name   string
		client string
		config Config
	}{
		{name: "allowed address", config: Config{AllowedIPs: []string{"10.1.2.3"}}, client: "10.1.2.3"},
		{name: "allowed range", config: Config{AllowedIPs: []string{"10.0.0.0/8"}}, client: "10.1.2.3"},
		{name: "denied range", config: Config{DeniedIPs: []string{"10.0.0.0/8"}}, client: "10.1.2.3"},
		{name: "last of 64 ranges", config: Config{AllowedIPs: prefixes}, client: "10.63.2.3"},
		{name: "IPv6 range", config: Config{AllowedIPs: []string{"2001:db8::/32"}}, client: "2001:db8::1"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			handler := newApp(New(bc.config), behindProxy).Handler()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/")
			fctx.Request.Header.Set(fiber.HeaderXForwardedFor, bc.client)
			b.ReportAllocs()
			for b.Loop() {
				handler(fctx)
			}
		})
	}
}

// cachedIPCtx is a context whose IP() takes Fiber's address, once per request.
type cachedIPCtx struct{ fiber.DefaultCtx }

func (c *cachedIPCtx) IP() string {
	ip, ok := c.Locals("ip").(string)
	if !ok {
		ip = c.DefaultCtx.IP()
		c.Locals("ip", ip)
	}
	return ip
}

// fallbackIPCtx is a context whose IP() reads a CDN's header, and is Fiber's address without one.
type fallbackIPCtx struct{ fiber.DefaultCtx }

func (c *fallbackIPCtx) IP() string {
	if ip := c.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	return c.DefaultCtx.IP()
}

// wrappedCtx has its methods from an interface, so its type does not tell whose IP() it calls.
type wrappedCtx struct{ fiber.CustomCtx }

// recursiveCtx embeds itself, next to the DefaultCtx that has its methods.
type recursiveCtx struct {
	*recursiveCtx //nolint:unused // only its type matters
	fiber.DefaultCtx
}

// An address that comes from Fiber is judged by where Fiber found it, whatever the context's type is, and also when a
// middleware in front, such as an access log, asked for it first.
func Test_IPFilter_CustomIP_FromFiber(t *testing.T) {
	t.Parallel()
	appConfig := fiber.Config{TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}}}
	config := Config{AllowedIPs: []string{"10.0.0.0/8"}, AllowUnixSocket: true}
	askIP := func(c fiber.Ctx) error {
		_ = c.IP()
		return c.Next()
	}
	for _, tc := range []struct {
		newCtx func(app *fiber.App) fiber.CustomCtx
		name   string
	}{
		{name: "cached", newCtx: func(app *fiber.App) fiber.CustomCtx { return &cachedIPCtx{DefaultCtx: *fiber.NewDefaultCtx(app)} }},
		{name: "fallback", newCtx: func(app *fiber.App) fiber.CustomCtx { return &fallbackIPCtx{DefaultCtx: *fiber.NewDefaultCtx(app)} }},
		{name: "embedded interface", newCtx: func(app *fiber.App) fiber.CustomCtx { return &wrappedCtx{fiber.NewDefaultCtx(app)} }},
		{name: "recursive type", newCtx: func(app *fiber.App) fiber.CustomCtx { return &recursiveCtx{DefaultCtx: *fiber.NewDefaultCtx(app)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, before := range [][]any{nil, {askIP}} {
				app := fiber.NewWithCustomCtx(tc.newCtx, appConfig)
				app.Use(append(before, New(config))...)
				app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
				proxy := &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234}
				// The entry is not an IP address, so the proxy's own address stands in for the client.
				require.Equal(t, fiber.StatusForbidden, serve(t, app, proxy, fiber.HeaderXForwardedFor, "203.0.113.9:4711"))
				require.Equal(t, fiber.StatusOK, serve(t, app, proxy, fiber.HeaderXForwardedFor, "10.1.2.3"))
				require.Equal(t, fiber.StatusOK, serve(t, app, &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}))
			}
		})
	}
}

// unnamedPeer is a connection that reports no peer, which fasthttp reads as a TCP peer at 0.0.0.0.
type unnamedPeer struct{ *apptest.SlowConn }

func (unnamedPeer) RemoteAddr() net.Addr { return nil }

// A deny list cannot judge a peer that has no address, so its request is refused and not taken for one from 0.0.0.0.
func Test_ConnectionWithoutPeer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config fiber.Config
		remote bool
	}{
		"client address": {},
		"UseRemoteIP":    {remote: true},
		"proxy trusted by 0.0.0.0": {config: fiber.Config{
			TrustProxy: true, ProxyHeader: "X-Real-IP", TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0/0"}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(tc.config)
			app.Use(func(c fiber.Ctx) error {
				k := fiber.CopyCtx(c)
				defer k.Release()
				copied, done := k.Ctx()
				defer done()
				require.False(t, copied.IsProxyTrusted())
				return c.Next()
			})
			app.Use(New(Config{DeniedIPs: []string{"198.51.100.1"}, UseRemoteIP: tc.remote}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("page") })
			app.Handler() // builds the routes
			conn := unnamedPeer{apptest.NewSlowConn("GET / HTTP/1.1\r\nHost: example.com\r\nX-Real-IP: 203.0.113.9\r\nConnection: close\r\n\r\n")}
			require.NoError(t, app.Server().ServeConn(conn))
			require.Contains(t, conn.Written(), "HTTP/1.1 403 ")
		})
	}
}
