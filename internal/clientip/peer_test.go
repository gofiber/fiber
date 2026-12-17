package clientip

import (
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_ReadPeer pins how a peer is read from the address its connection reports: a peer on TCP or UDP by its own IP
// address, as IPv4 when it is IPv4-mapped and without a zone, and a peer on a Unix socket or any other transport by
// no address at all, not by the 0.0.0.0 that c.IP() answers for it.
func Test_ReadPeer(t *testing.T) {
	t.Parallel()
	ipv4 := netip.MustParseAddr("192.0.2.1")
	ipv6 := netip.MustParseAddr("2001:db8::1")
	for _, tc := range []struct {
		addr net.Addr
		name string
		want PeerAddr
	}{
		{name: "TCP, 4 bytes", addr: &net.TCPAddr{IP: net.IP{192, 0, 2, 1}, Port: 80}, want: PeerAddr{Addr: ipv4}},
		{name: "TCP, 16 bytes", addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}, want: PeerAddr{Addr: ipv4}},
		{name: "TCP, IPv6", addr: &net.TCPAddr{IP: net.ParseIP("2001:db8::1")}, want: PeerAddr{Addr: ipv6}},
		{name: "TCP, zone left out", addr: &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Zone: "eth0"}, want: PeerAddr{Addr: ipv6}},
		{name: "UDP", addr: &net.UDPAddr{IP: net.IP{192, 0, 2, 1}, Port: 53}, want: PeerAddr{Addr: ipv4}},
		{name: "TCP without an address", addr: &net.TCPAddr{}, want: PeerAddr{Transport: OnIP}},
		{name: "TCP, malformed address", addr: &net.TCPAddr{IP: net.IP{192, 0, 2}}, want: PeerAddr{Transport: OnIP}},
		{name: "Unix socket", addr: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, want: PeerAddr{Transport: OnUnixSocket}},
		{name: "another transport", addr: &net.IPAddr{IP: net.IP{192, 0, 2, 1}}, want: PeerAddr{Transport: OnOther}},
		{name: "no address at all", addr: nil, want: PeerAddr{Transport: OnOther}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ReadPeer(tc.addr))
		})
	}
}
