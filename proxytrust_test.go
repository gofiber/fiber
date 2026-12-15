package fiber

import (
	"net/netip"
	"testing"

	"github.com/gofiber/fiber/v3/internal/proxytrust"
	"github.com/stretchr/testify/require"
)

// Test_ProxyTrustReader_AnswersAsTheForwardedForWalk checks that the reader, which
// tells a middleware whether an address is a trusted proxy's, agrees with what c.IP()
// does with that address in X-Forwarded-For: c.IP() skips a trusted proxy's address
// and returns any other.
func Test_ProxyTrustReader_AnswersAsTheForwardedForWalk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		addr  string
		trust TrustProxyConfig
		want  bool
	}{
		{name: "listed address", trust: TrustProxyConfig{Proxies: []string{"10.0.0.5"}}, addr: "10.0.0.5", want: true},
		{name: "listed address, IPv4-mapped", trust: TrustProxyConfig{Proxies: []string{"10.0.0.5"}}, addr: "::ffff:10.0.0.5", want: true},
		{name: "another address", trust: TrustProxyConfig{Proxies: []string{"10.0.0.5"}}, addr: "10.0.0.6", want: false},
		{name: "listed range", trust: TrustProxyConfig{Proxies: []string{"10.0.0.0/8"}}, addr: "10.200.0.1", want: true},
		{name: "outside the range", trust: TrustProxyConfig{Proxies: []string{"10.0.0.0/8"}}, addr: "11.0.0.1", want: false},
		{name: "IPv6 range", trust: TrustProxyConfig{Proxies: []string{"2001:db8::/32"}}, addr: "2001:db8:1::1", want: true},
		{name: "outside the IPv6 range", trust: TrustProxyConfig{Proxies: []string{"2001:db8::/32"}}, addr: "2001:db9::1", want: false},
		{name: "loopback", trust: TrustProxyConfig{Loopback: true}, addr: "127.0.0.9", want: true},
		{name: "IPv6 loopback", trust: TrustProxyConfig{Loopback: true}, addr: "::1", want: true},
		{name: "private", trust: TrustProxyConfig{Private: true}, addr: "192.168.1.1", want: true},
		{name: "IPv6 unique local", trust: TrustProxyConfig{Private: true}, addr: "fd00::1", want: true},
		{name: "link-local", trust: TrustProxyConfig{LinkLocal: true}, addr: "169.254.1.1", want: true},
		{name: "IPv6 link-local", trust: TrustProxyConfig{LinkLocal: true}, addr: "fe80::1", want: true},
		{name: "loopback, IPv4-mapped", trust: TrustProxyConfig{Loopback: true}, addr: "::ffff:127.0.0.9", want: true},
		{name: "private, IPv4-mapped", trust: TrustProxyConfig{Private: true}, addr: "::ffff:192.168.1.1", want: true},
		{name: "link-local, IPv4-mapped", trust: TrustProxyConfig{LinkLocal: true}, addr: "::ffff:169.254.1.1", want: true},
		{name: "private address, loopback trusted", trust: TrustProxyConfig{Loopback: true}, addr: "192.168.1.1", want: false},
		{name: "nothing else trusted", addr: "10.0.0.5", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// 192.0.2.1 is the connecting proxy, which c.IP() has to trust to read the header at all.
			trust := tc.trust
			trust.Proxies = append([]string{"192.0.2.1"}, trust.Proxies...)
			app := New(forwardedForConfig(trust))
			require.Equal(t, tc.want, proxytrust.Trusts(app, netip.MustParseAddr(tc.addr)))

			c := ctxFromIP(t, app, "192.0.2.1")
			c.Request().Header.Set(HeaderXForwardedFor, "198.51.100.77, "+tc.addr)
			skipped := c.IP() == "198.51.100.77"
			require.Equal(t, tc.want, skipped, "c.IP() skips the address exactly when it is a trusted proxy's")
		})
	}
}

// Test_ProxyTrustReader covers what the reader answers apart from the walk: nothing
// while TrustProxy is off, and nothing for a zoned address or for what is not an app.
// It also checks that the reader cannot be replaced.
func Test_ProxyTrustReader(t *testing.T) {
	t.Parallel()
	addr := netip.MustParseAddr("10.0.0.5")
	trust := TrustProxyConfig{Proxies: []string{"10.0.0.5"}, Private: true, LinkLocal: true}

	t.Run("trusts nothing while TrustProxy is off", func(t *testing.T) {
		t.Parallel()
		require.True(t, proxytrust.Trusts(New(Config{TrustProxy: true, TrustProxyConfig: trust}), addr))
		require.False(t, proxytrust.Trusts(New(Config{TrustProxyConfig: trust}), addr))
	})

	t.Run("a zoned address is no proxy's", func(t *testing.T) {
		t.Parallel()
		app := New(Config{TrustProxy: true, TrustProxyConfig: trust})
		require.True(t, proxytrust.Trusts(app, netip.MustParseAddr("fe80::1")))
		require.False(t, proxytrust.Trusts(app, netip.MustParseAddr("fe80::1%eth0")))
	})

	t.Run("answers nothing for what is not an app", func(t *testing.T) {
		t.Parallel()
		for _, arg := range []any{nil, "app", 0, App{}} {
			require.False(t, proxytrust.Trusts(arg, addr), "%T must not answer", arg)
		}
	})

	t.Run("the reader cannot be replaced", func(t *testing.T) {
		t.Parallel()
		// init installed the reader, so no later caller can change whom an app
		// trusts for the rest of the process.
		proxytrust.SetReader(func(any, netip.Addr) bool { return true })
		proxytrust.SetReader(nil)

		require.False(t, proxytrust.Trusts(New(), addr))
	})
}
