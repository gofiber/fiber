package clientip

import (
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/iprange"
)

// Test_Walk pins the client address c.IP() reads from a trusted proxy's ProxyHeader and the Source it reports, for each
// documented rule of the walk, with and without EnableIPValidation, and for each kind of peer the walk falls back to.
func Test_Walk(t *testing.T) {
	t.Parallel()
	var proxies iprange.Set
	proxies.Add(netip.MustParsePrefix("10.0.0.1/32"))
	proxies.Add(netip.MustParsePrefix("10.0.0.2/32"))
	listed := Trust{Proxies: &proxies}
	everyRange := Trust{Proxies: &proxies, Loopback: true, Private: true, LinkLocal: true}
	tcp := net.ParseIP("10.0.0.1")
	for _, tc := range []struct {
		trust     Trust
		name      string
		header    string
		want      string
		peer      net.IP
		source    Source
		transport Transport
		raw       bool // without EnableIPValidation
	}{
		// Without validation c.IP() is the ProxyHeader as sent.
		{name: "a raw chain", raw: true, trust: listed, peer: tcp, header: "203.0.113.9, 10.0.0.2", want: "203.0.113.9, 10.0.0.2", source: RawValue},
		{name: "a raw value that names nothing", raw: true, trust: listed, peer: tcp, header: " , ", want: " , ", source: RawValue},
		{name: "no raw header", raw: true, trust: listed, peer: tcp, want: "", source: NoEntry},
		// With it the chain is walked from the right, past the trusted proxies, to the first other entry.
		{name: "the client's entry", trust: listed, peer: tcp, header: "203.0.113.9, 10.0.0.2", want: "203.0.113.9", source: ClientEntry},
		{name: "an entry left of the client's is not read", trust: listed, peer: tcp, header: "198.51.100.7, 203.0.113.9, 10.0.0.2", want: "203.0.113.9", source: ClientEntry},
		{name: "an IPv4-mapped trusted proxy", trust: listed, peer: tcp, header: "203.0.113.9, ::ffff:10.0.0.2", want: "203.0.113.9", source: ClientEntry},
		{name: "an IPv4-mapped client, as written", trust: listed, peer: tcp, header: "::ffff:203.0.113.9, 10.0.0.2", want: "::ffff:203.0.113.9", source: ClientEntry},
		{name: "an IPv6 client", trust: listed, peer: tcp, header: "2001:db8::9, 10.0.0.2", want: "2001:db8::9", source: ClientEntry},
		{name: "OWS and empty elements", trust: listed, peer: tcp, header: ",\t203.0.113.9\t,, 10.0.0.2 ,", want: "203.0.113.9", source: ClientEntry},
		{name: "no trusted proxy, the rightmost entry", peer: tcp, header: "203.0.113.9, 198.51.100.7", want: "198.51.100.7", source: ClientEntry},
		{name: "trusted proxies alone, the leftmost", trust: listed, peer: tcp, header: "10.0.0.2, 10.0.0.1", want: "10.0.0.2", source: LeftmostProxy},
		{name: "no header, the peer", trust: listed, peer: tcp, want: "10.0.0.1", source: NoEntry},
		{name: "empty elements alone, the peer", trust: listed, peer: tcp, header: " , \t,", want: "10.0.0.1", source: NoEntry},
		// An entry that is not an IP address ends the walk, which falls back to the last trusted proxy it passed.
		{name: "IP:port left of a trusted proxy", trust: listed, peer: tcp, header: "203.0.113.9:51234, 10.0.0.2", want: "10.0.0.2", source: FellBack},
		{name: "unknown, the peer", trust: listed, peer: tcp, header: "unknown", want: "10.0.0.1", source: FellBack},
		{name: "unknown left of the client is no matter", trust: listed, peer: tcp, header: "unknown, 203.0.113.9, 10.0.0.2", want: "203.0.113.9", source: ClientEntry},
		{name: "a vertical tab after the client's entry", trust: listed, peer: tcp, header: "203.0.113.9\v, 10.0.0.2", want: "10.0.0.2", source: FellBack},
		{name: "a form feed before the client's entry", trust: listed, peer: tcp, header: "\f203.0.113.9, 10.0.0.2", want: "10.0.0.2", source: FellBack},
		{name: "a carriage return after the client's entry", trust: listed, peer: tcp, header: "203.0.113.9\r", want: "10.0.0.1", source: FellBack},
		{name: "a zoned entry", trust: listed, peer: tcp, header: "fe80::1%eth0, 10.0.0.2", want: "10.0.0.2", source: FellBack},
		{name: "an entry that is not an IP address is no trusted proxy's", trust: everyRange, peer: tcp, header: "10.9.9.9, unknown", want: "10.0.0.1", source: FellBack},
		// A fallback to the peer gives its address as c.IP() reads it.
		{name: "the socket's rightmost entry", transport: OnUnixSocket, header: "198.51.100.7, 203.0.113.66", want: "203.0.113.66", source: ClientEntry},
		{name: "no entry from a Unix socket", transport: OnUnixSocket, header: " , ", want: "0.0.0.0", source: NoEntry},
		{name: "falling back to a Unix socket", transport: OnUnixSocket, header: "unknown", want: "0.0.0.0", source: FellBack},
		{name: "falling back to a peer on another transport", transport: OnOther, header: "unknown", want: "0.0.0.0", source: FellBack},
		{name: "falling back to a peer without an address", header: "unknown", want: "", source: FellBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Walk(tc.header, &tc.trust, tc.peer, tc.transport)
			if tc.raw {
				got = Raw(tc.header, tc.transport)
			}
			require.Equal(t, tc.want, got.IP)
			require.Equal(t, tc.source, got.Source)
			require.Equal(t, tc.transport, got.Peer, "the walk reports how the peer is connected")
			require.Equal(t, tc.transport == OnUnixSocket, got.UnixSocket)
		})
	}
}

// Test_FromPeer pins the client address of a request whose ProxyHeader is not read, which is the peer's own address in
// the form c.IP() returns, for each way a peer can be connected.
func Test_FromPeer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		addr      net.Addr
		name      string
		want      string
		transport Transport
		socket    bool
	}{
		{name: "TCP", addr: &net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1234}, want: "198.51.100.1", transport: OnIP},
		{name: "IPv4 in its 4-byte form", addr: &net.TCPAddr{IP: net.ParseIP("198.51.100.1").To4()}, want: "198.51.100.1", transport: OnIP},
		{name: "UDP", addr: &net.UDPAddr{IP: net.ParseIP("2001:db8::1")}, want: "2001:db8::1", transport: OnIP},
		{name: "TCP without an address", addr: &net.TCPAddr{}, want: "", transport: OnIP},
		{name: "Unix socket", addr: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, want: "0.0.0.0", transport: OnUnixSocket, socket: true},
		{name: "another transport", addr: &net.IPAddr{IP: net.IP{192, 0, 2, 1}}, want: "0.0.0.0", transport: OnOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := Address{IP: tc.want, Source: Peer, Peer: tc.transport, UnixSocket: tc.socket}
			require.Equal(t, want, FromPeer(PeerIP(tc.addr)))
		})
	}
}

// walkChains is how many random chains Test_Walk_RandomChains walks for each of its trust settings: enough to put every
// kind of entry and separator at every position of a chain of up to five entries.
const walkChains = 20_000

// Test_Walk_RandomChains checks Walk against guideWalk, a second implementation of the walk the reverse proxy guide
// describes, written with netip and strings. The random chains mix trusted proxies, clients, entries that are not IP
// addresses, and entries carrying whitespace that is not OWS (VT, FF, CR, LF). Entries are joined by commas with OWS
// and empty elements around them, and the peer is a TCP address or a Unix socket. The generator is seeded, so a
// failing chain fails again on the next run.
func Test_Walk_RandomChains(t *testing.T) {
	t.Parallel()
	entries := []string{
		"10.0.0.2", "10.0.0.3", "::ffff:10.0.0.2", "0.0.0.0", "2001:db8:ffff::1", "10.9.9.9", "192.168.1.1", "127.0.0.1", "fd00::1", "::",
		"203.0.113.9", "198.51.100.7", "2001:db8::9", "::ffff:203.0.113.9", "8.8.8.8",
		"unknown", "203.0.113.9:51234", "[2001:db8::1]:443", "fe80::1%eth0", "_hidden", "1.2.3", "10.0.0.2:80", "010.0.0.2",
		"", " ", "\t", "\v", "203.0.113.9\v", "\f10.0.0.2", "10.0.0.2\r", "\n203.0.113.9", "198.51.100.7\r\n", " 203.0.113.9\t",
	}
	separators := []string{",", ", ", " ,", ",\t", ",,", ", ,"}
	var proxies iprange.Set
	for _, prefix := range []string{"0.0.0.0/32", "10.0.0.2/32", "10.0.0.3/32", "2001:db8:ffff::/48"} {
		proxies.Add(netip.MustParsePrefix(prefix))
	}
	listed := netip.MustParsePrefix("2001:db8:ffff::/48")
	for _, tc := range []struct {
		trusted func(ip netip.Addr) bool
		trust   Trust
		name    string
	}{
		{name: "listed proxies", trust: Trust{Proxies: &proxies}, trusted: func(ip netip.Addr) bool {
			return ip == netip.IPv4Unspecified() || ip == netip.MustParseAddr("10.0.0.2") || ip == netip.MustParseAddr("10.0.0.3") || listed.Contains(ip)
		}},
		{name: "private and loopback ranges", trust: Trust{Private: true, Loopback: true}, trusted: func(ip netip.Addr) bool {
			return ip.IsPrivate() || ip.IsLoopback()
		}},
		{name: "nothing listed", trusted: func(netip.Addr) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(20261220, 2))
			for range walkChains {
				var header []byte
				for i := range rng.IntN(6) {
					if i > 0 {
						header = append(header, separators[rng.IntN(len(separators))]...)
					}
					header = append(header, entries[rng.IntN(len(entries))]...)
				}
				chain := string(header)
				peer, transport, peerIP := net.ParseIP("10.0.0.1"), OnIP, "10.0.0.1"
				if rng.IntN(4) == 0 {
					peer, transport, peerIP = nil, OnUnixSocket, "0.0.0.0"
				}

				wantIP, wantSource := guideWalk(chain, tc.trusted, peerIP)
				got := Walk(chain, &tc.trust, peer, transport)
				if got.IP != wantIP || got.Source != wantSource {
					t.Fatalf("chain %q from %v: Walk answers %q (source %d), the guide's walk %q (source %d)", chain, transport, got.IP, got.Source, wantIP, wantSource)
				}
				raw := Raw(chain, transport)
				if raw.IP != chain || (raw.Source == NoEntry) != (chain == "") {
					t.Fatalf("chain %q without validation: Walk answers %q (source %d)", chain, raw.IP, raw.Source)
				}
			}
		})
	}
}

// guideWalk walks chain from the right as the reverse proxy guide describes, for a peer whose address c.IP() reads as
// peerIP. It skips every entry that trusted reports true for and returns the first other IP address. An entry that is
// not an IP address, including a zoned one, stops the walk at the last trusted proxy it passed, or at the peer if it
// passed none.
func guideWalk(chain string, trusted func(ip netip.Addr) bool, peerIP string) (string, Source) {
	passed := ""
	for _, element := range slices.Backward(strings.Split(chain, ",")) {
		entry := strings.Trim(element, " \t") // OWS is SP and HTAB alone (RFC 9110 Section 5.6.3)
		if entry == "" {
			continue
		}
		ip, err := netip.ParseAddr(entry)
		switch {
		case err != nil || ip.Zone() != "":
			if passed == "" {
				return peerIP, FellBack
			}
			return passed, FellBack
		case !trusted(ip.Unmap()):
			return entry, ClientEntry
		default:
			passed = entry
		}
	}
	if passed == "" {
		return peerIP, NoEntry
	}
	return passed, LeftmostProxy
}
