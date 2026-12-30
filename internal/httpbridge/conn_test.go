package httpbridge

import (
	"crypto/tls"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_resolveRemoteAddr(t *testing.T) {
	t.Parallel()
	// A row expects an error when it names one in expectedErr or errorContains.
	tests := []struct {
		expectedErr   error
		localAddr     any
		name          string
		remoteAddr    string
		errorContains string
	}{
		{name: "valid TCP address with port", remoteAddr: "192.168.1.1:8080"},
		{name: "valid TCP address without port - should add default port 80", remoteAddr: "192.168.1.1"},
		{
			name: "unix socket - should return local addr", remoteAddr: "irrelevant",
			localAddr: &net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"},
		},
		{
			name: "invalid address - should fail", remoteAddr: "[invalid:address:format",
			errorContains: "failed to resolve TCP address:",
		},
		{
			name: "invalid address after adding port - should fail", remoteAddr: "[invalid",
			errorContains: "failed to resolve TCP address after adding port:",
		},
		{name: "empty address - should fail", remoteAddr: "", expectedErr: ErrRemoteAddrEmpty},
		{name: "too long address - should fail", remoteAddr: strings.Repeat("a", 254), expectedErr: ErrRemoteAddrTooLong},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			addr, err := resolveRemoteAddr(tt.remoteAddr, tt.localAddr)

			expectError := tt.expectedErr != nil || tt.errorContains != ""
			if expectError {
				require.Error(t, err)
				if tt.expectedErr != nil {
					require.ErrorIs(t, err, tt.expectedErr)
				}
				if tt.errorContains != "" {
					require.Contains(t, err.Error(), tt.errorContains)
				}
				require.Nil(t, addr)
			} else {
				require.NoError(t, err)
				require.NotNil(t, addr)
			}
		})
	}
}

func Test_isUnixNetwork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		network  string
		expected bool
	}{
		{"unix", "unix", true},
		{"unixgram", "unixgram", true},
		{"unixpacket", "unixpacket", true},
		{"tcp", "tcp", false},
		{"tcp4", "tcp4", false},
		{"tcp6", "tcp6", false},
		{"udp", "udp", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := isUnixNetwork(tt.network)
			require.Equal(t, tt.expected, result)
		})
	}
}

// Test_ResolveRemoteAddr_FastPathEquivalence pins the ip:port fast path to
// net.ResolveTCPAddr: for every literal form the fast path accepts, both
// must produce the same address, and inputs the fast path rejects must
// still resolve identically through the fallback.
func Test_ResolveRemoteAddr_FastPathEquivalence(t *testing.T) {
	t.Parallel()
	addrs := []string{
		"1.2.3.4:6789",
		"127.0.0.1:80",
		"255.255.255.255:65535",
		"[::1]:8080",
		"[2001:db8::1]:443",
		"[::ffff:1.2.3.4]:80",
		"[fe80::1%eth0]:80",
		"1.2.3.4:0",
	}
	for _, addr := range addrs {
		got, err := resolveRemoteAddr(addr, nil)
		require.NoError(t, err, "resolveRemoteAddr(%q)", addr)
		want, err := net.ResolveTCPAddr("tcp", addr)
		require.NoError(t, err, "ResolveTCPAddr(%q)", addr)
		gotTCP, ok := got.(*net.TCPAddr)
		require.True(t, ok, "resolveRemoteAddr(%q) type", addr)
		require.True(t, want.IP.Equal(gotTCP.IP), "IP for %q: got %v want %v", addr, gotTCP.IP, want.IP)
		require.Equal(t, want.Port, gotTCP.Port, "port for %q", addr)
		require.Equal(t, want.Zone, gotTCP.Zone, "zone for %q", addr)
		require.Equal(t, want.String(), gotTCP.String(), "String() for %q", addr)
	}

	// Rejected by the fast path, resolved by the fallback: identical results.
	fallbackAddrs := []string{
		"localhost:80",   // hostname
		"1.2.3.4:0080",   // leading-zero port (fast path parses digits only, both accept)
		"1.2.3.4",        // missing port -> :80 default via fallback
		"01.2.3.4:80",    // leading-zero octet (rejected by ParseIPv4, accepted by resolver)
		"1.2.3.4:99999",  // port out of range -> error from both? fallback errors
		"1.2.3.4:",       // empty port -> fast path rejects, resolver yields port 0
		"1.2.3.4:123456", // six digits -> fast path length guard, resolver errors
		"1.2.3.4:8a",     // non-digit port -> fast path rejects, resolver service lookup fails
	}
	for _, addr := range fallbackAddrs {
		got, gotErr := resolveRemoteAddr(addr, nil)
		want, wantErr := net.ResolveTCPAddr("tcp", addr)
		if addr == "1.2.3.4" {
			// resolveRemoteAddr appends :80 for missing ports; ResolveTCPAddr errors.
			require.NoError(t, gotErr)
			require.Equal(t, "1.2.3.4:80", got.String())
			continue
		}
		if wantErr != nil {
			require.Error(t, gotErr, "addr %q", addr)
			continue
		}
		require.NoError(t, gotErr, "addr %q", addr)
		require.Equal(t, want.String(), got.String(), "String() for %q", addr)
	}
}

// Test_resolveRemoteAddr_FastPath covers what the ip:port fast path builds beyond the address itself,
// which Test_ResolveRemoteAddr_FastPathEquivalence pins.
func Test_resolveRemoteAddr_FastPath(t *testing.T) {
	t.Parallel()
	t.Run("ipv6 keeps the zone", func(t *testing.T) {
		t.Parallel()
		addr, err := resolveRemoteAddr("[fe80::1%eth0]:6789", nil)
		require.NoError(t, err)

		tcpAddr, ok := addr.(*net.TCPAddr)
		require.True(t, ok)
		require.Equal(t, "eth0", tcpAddr.Zone)
		require.Equal(t, 6789, tcpAddr.Port)
		require.Equal(t, net.ParseIP("fe80::1"), tcpAddr.IP)
	})

	t.Run("each call returns an independent address", func(t *testing.T) {
		t.Parallel()
		first, err := resolveRemoteAddr("1.2.3.4:1111", nil)
		require.NoError(t, err)
		second, err := resolveRemoteAddr("5.6.7.8:2222", nil)
		require.NoError(t, err)

		// Callers may hold on to a remote address past the request that
		// produced it, so resolving another one must not disturb it.
		require.NotSame(t, first, second)
		require.Equal(t, "1.2.3.4:1111", first.String())
		require.Equal(t, "5.6.7.8:2222", second.String())
	})

	t.Run("the IP slice cannot be appended into its backing buffer", func(t *testing.T) {
		t.Parallel()
		addr, err := resolveRemoteAddr("1.2.3.4:6789", nil)
		require.NoError(t, err)

		tcpAddr, ok := addr.(*net.TCPAddr)
		require.True(t, ok)
		require.Equal(t, len(tcpAddr.IP), cap(tcpAddr.IP))

		grown := append(tcpAddr.IP, 9) //nolint:gocritic // deliberately appending to a copy
		require.Equal(t, net.IP{1, 2, 3, 4}, tcpAddr.IP)
		require.Len(t, grown, net.IPv4len+1)
	})
}

func Test_TLSNoopConn_HandshakeIsNoop(t *testing.T) {
	t.Parallel()
	conn := &tlsNoopConn{state: tls.ConnectionState{ServerName: "example.com"}}
	require.NoError(t, conn.Handshake())
	require.Equal(t, "example.com", conn.ConnectionState().ServerName)
}
