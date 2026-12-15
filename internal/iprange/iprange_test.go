package iprange

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_ParseLenient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		entry string
		want  string // empty: the entry is refused
	}{
		{name: "IPv4 prefix", entry: "10.0.0.0/8", want: "10.0.0.0/8"},
		{name: "host bits masked", entry: "10.0.0.5/8", want: "10.0.0.0/8"},
		{name: "prefix length with a leading zero", entry: "10.0.0.0/08", want: "10.0.0.0/8"},
		{name: "IPv4-mapped prefix read as IPv4", entry: "::ffff:10.0.0.0/104", want: "10.0.0.0/8"},
		{name: "short IPv4-mapped prefix stays IPv6", entry: "::ffff:0:0/80", want: "::/80"},
		{name: "IPv6 prefix, host bits masked", entry: "2001:db8::1/32", want: "2001:db8::/32"},
		{name: "IPv4 address", entry: "10.0.0.5", want: "10.0.0.5/32"},
		{name: "IPv4-mapped address", entry: "::ffff:10.0.0.5", want: "10.0.0.5/32"},
		{name: "upper-case IPv6 address", entry: "2001:DB8::1", want: "2001:db8::1/128"},
		{name: "zoned address", entry: "fe80::1%eth0"},
		{name: "zoned prefix", entry: "fe80::/10%eth0"},
		{name: "not an address", entry: "not-an-ip"},
		{name: "prefix too long", entry: "10.0.0.0/33"},
		{name: "empty", entry: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseLenient(tc.entry)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.String())
		})
	}
}

func Test_ParseStrict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		entry   string
		want    string   // empty: the entry is refused
		mention []string // what the refusal must name
	}{
		{name: "IPv4 prefix", entry: "10.0.0.0/8", want: "10.0.0.0/8"},
		{name: "IPv6 prefix", entry: "2001:db8::/32", want: "2001:db8::/32"},
		{name: "every IPv4 address", entry: "0.0.0.0/0", want: "0.0.0.0/0"},
		{name: "IPv4-mapped prefix read as IPv4", entry: "::ffff:10.0.0.0/104", want: "10.0.0.0/8"},
		{name: "IPv4-mapped /96 is every IPv4 address", entry: "::ffff:0:0/96", want: "0.0.0.0/0"},
		{name: "IPv4-mapped single address", entry: "::ffff:10.0.0.5/128", want: "10.0.0.5/32"},
		{name: "IPv4 address", entry: "10.0.0.5", want: "10.0.0.5/32"},
		{name: "IPv4-mapped address", entry: "::ffff:10.0.0.5", want: "10.0.0.5/32"},
		{name: "upper-case IPv6 address", entry: "2001:DB8::1", want: "2001:db8::1/128"},
		{name: "unspecified IPv4 address", entry: "0.0.0.0", want: "0.0.0.0/32"},
		{name: "unspecified IPv6 address", entry: "::", want: "::/128"},
		{name: "IPv4 host bits set", entry: "10.0.0.5/8", mention: []string{"10.0.0.0/8", "10.0.0.5"}},
		{name: "IPv6 host bits set", entry: "2001:db8::1/32", mention: []string{"2001:db8::/32", "2001:db8::1"}},
		{name: "host bits set on a zero-length prefix", entry: "1.2.3.4/0", mention: []string{"0.0.0.0/0", "1.2.3.4"}},
		{name: "prefix length with a leading zero", entry: "10.0.0.0/08"},
		{name: "short IPv4-mapped prefix", entry: "::ffff:0:0/80", mention: []string{"/96"}},
		{name: "zoned address", entry: "fe80::1%eth0", mention: []string{"zone"}},
		{name: "zoned prefix", entry: "fe80::/10%eth0"},
		{name: "leading space", entry: " 10.0.0.1"},
		{name: "trailing space", entry: "10.0.0.1 "},
		{name: "not an address", entry: "not-an-ip"},
		{name: "empty", entry: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseStrict(tc.entry)
			if tc.want == "" {
				require.Error(t, err)
				for _, part := range tc.mention {
					require.ErrorContains(t, err, part)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.String())
		})
	}
}

func Test_Set_Contains(t *testing.T) {
	t.Parallel()
	var set Set
	require.True(t, set.Empty())
	require.False(t, set.Contains(netip.MustParseAddr("10.0.0.5")))
	for _, prefix := range []string{"10.0.0.5/32", "192.168.0.0/16", "2001:db8::1/128", "2001:db8:1::/48", "fe80::/10"} {
		set.Add(netip.MustParsePrefix(prefix))
	}
	require.False(t, set.Empty())
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{addr: "10.0.0.5", want: true},
		{addr: "::ffff:10.0.0.5", want: true},
		{addr: "10.0.0.6", want: false},
		{addr: "192.168.10.20", want: true},
		{addr: "::ffff:192.168.10.20", want: true},
		{addr: "192.169.0.1", want: false},
		{addr: "2001:db8::1", want: true},
		{addr: "2001:db8::2", want: false},
		{addr: "2001:db8:1:ffff::1", want: true},
		{addr: "2001:db8:2::1", want: false},
		{addr: "fe80::1", want: true},
		{addr: "fe80::1%eth0", want: false}, // a zoned address never matches a prefix
		{addr: "::ffff:10.0.0.5%eth0", want: false},
		{addr: "::ffff:192.168.10.20%eth0", want: false},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, set.Contains(netip.MustParseAddr(tc.addr)))
		})
	}
}

func Test_Set_ContainsKeepsFamiliesApart(t *testing.T) {
	t.Parallel()
	var ipv4, ipv6 Set
	ipv4.Add(netip.MustParsePrefix("0.0.0.0/0"))
	ipv6.Add(netip.MustParsePrefix("::/0"))
	for _, tc := range []struct {
		addr       string
		ipv4, ipv6 bool
	}{
		{addr: "10.1.2.3", ipv4: true, ipv6: false},
		{addr: "::ffff:10.1.2.3", ipv4: true, ipv6: false},
		{addr: "2001:db8::1", ipv4: false, ipv6: true},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			t.Parallel()
			addr := netip.MustParseAddr(tc.addr)
			require.Equal(t, tc.ipv4, ipv4.Contains(addr), "0.0.0.0/0")
			require.Equal(t, tc.ipv6, ipv6.Contains(addr), "::/0")
		})
	}
}
