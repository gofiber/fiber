package clientip

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/iprange"
)

// Test_Trust pins which ProxyHeader entries the trust settings make a trusted proxy's: those in a range a flag turns
// on, and those among Proxies, an IPv4-mapped one as the IPv4 address it carries.
func Test_Trust(t *testing.T) {
	t.Parallel()
	var proxies iprange.Set
	proxies.Add(netip.MustParsePrefix("192.0.2.0/24"))
	proxies.Add(netip.MustParsePrefix("2001:db8::1/128"))

	for _, tc := range []struct {
		trust Trust
		name  string
		addr  string
		want  bool
	}{
		{name: "in Proxies", trust: Trust{Proxies: &proxies}, addr: "192.0.2.9", want: true},
		{name: "IPv6 in Proxies", trust: Trust{Proxies: &proxies}, addr: "2001:db8::1", want: true},
		{name: "IPv4-mapped in Proxies", trust: Trust{Proxies: &proxies}, addr: "::ffff:192.0.2.9", want: true},
		{name: "outside Proxies", trust: Trust{Proxies: &proxies}, addr: "198.51.100.7", want: false},
		{name: "no Proxies", trust: Trust{}, addr: "192.0.2.9", want: false},
		{name: "loopback", trust: Trust{Loopback: true}, addr: "127.0.0.1", want: true},
		{name: "IPv6 loopback", trust: Trust{Loopback: true}, addr: "::1", want: true},
		{name: "private", trust: Trust{Private: true}, addr: "10.1.2.3", want: true},
		{name: "IPv4-mapped private", trust: Trust{Private: true}, addr: "::ffff:10.1.2.3", want: true},
		{name: "unique local", trust: Trust{Private: true}, addr: "fd00::1", want: true},
		{name: "link-local", trust: Trust{LinkLocal: true}, addr: "169.254.1.1", want: true},
		{name: "IPv6 link-local", trust: Trust{LinkLocal: true}, addr: "fe80::1", want: true},
		{name: "loopback without its flag", trust: Trust{Private: true, LinkLocal: true}, addr: "127.0.0.1", want: false},
		{name: "public, every flag", trust: Trust{Loopback: true, Private: true, LinkLocal: true}, addr: "203.0.113.9", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.trust.TrustsAddr(netip.MustParseAddr(tc.addr)))
		})
	}
}

// Test_Trust_Entry pins that a ProxyHeader entry is judged by the address it names, with an IPv4-mapped entry judged as
// the IPv4 address it carries, and that an entry naming no address is never trusted, whatever the settings.
func Test_Trust_Entry(t *testing.T) {
	t.Parallel()
	var proxies iprange.Set
	proxies.Add(netip.MustParsePrefix("192.0.2.0/24"))
	every := Trust{Proxies: &proxies, Loopback: true, Private: true, LinkLocal: true}
	for _, tc := range []struct {
		entry string
		want  bool
	}{
		{entry: "192.0.2.9", want: true},
		{entry: "::ffff:192.0.2.9", want: true},
		{entry: "10.1.2.3", want: true},
		{entry: "203.0.113.9", want: false},
		{entry: "unknown", want: false},
		{entry: "192.0.2.9:80", want: false},
		{entry: "", want: false},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, every.trustsEntry(tc.entry))
		})
	}
}
