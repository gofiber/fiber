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
		{name: "IPv6 address without port", remoteAddr: "2001:db8::9"},
		{name: "IPv6 address in brackets without port", remoteAddr: "[2001:db8::9]"},
		{name: "name, which is not looked up", remoteAddr: "localhost:80", errorContains: "is no IP address"},
		{
			name: "unix socket - should return local addr", remoteAddr: "irrelevant",
			localAddr: &net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"},
		},
		{name: "empty port", remoteAddr: "192.168.1.1:"},
		{name: "invalid address - should fail", remoteAddr: "[invalid:address:format", errorContains: "is no IP address"},
		{name: "invalid port - should fail", remoteAddr: "192.168.1.1:99999", errorContains: "is no IP address"},
		{name: "octal number, which some take for another address - should fail", remoteAddr: "010.0.0.1:80", errorContains: "is no IP address"},
		{name: "empty address - should fail", remoteAddr: "", expectedErr: ErrRemoteAddrEmpty},
		{name: "too long address - should fail", remoteAddr: strings.Repeat("a", 254), expectedErr: ErrRemoteAddrTooLong},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			addr, err := resolveRemoteAddr(tt.remoteAddr, tt.localAddr, new(tcpAddrBuf))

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

// Test_resolveRemoteAddr_Equivalence pins that an IP address with a port is read as net.ResolveTCPAddr reads it.
func Test_resolveRemoteAddr_Equivalence(t *testing.T) {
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
		got, err := resolveRemoteAddr(addr, nil, new(tcpAddrBuf))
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
}

// Test_resolveRemoteAddr_Result covers what is returned beyond the address itself, which Test_resolveRemoteAddr_Equivalence
// pins.
func Test_resolveRemoteAddr_Result(t *testing.T) {
	t.Parallel()
	t.Run("ipv6 keeps the zone", func(t *testing.T) {
		t.Parallel()
		addr, err := resolveRemoteAddr("[fe80::1%eth0]:6789", nil, new(tcpAddrBuf))
		require.NoError(t, err)

		tcpAddr, ok := addr.(*net.TCPAddr)
		require.True(t, ok)
		require.Equal(t, "eth0", tcpAddr.Zone)
		require.Equal(t, 6789, tcpAddr.Port)
		require.Equal(t, net.ParseIP("fe80::1"), tcpAddr.IP)
	})

	t.Run("the IP slice cannot be appended into its backing buffer", func(t *testing.T) {
		t.Parallel()
		addr, err := resolveRemoteAddr("1.2.3.4:6789", nil, new(tcpAddrBuf))
		require.NoError(t, err)

		tcpAddr, ok := addr.(*net.TCPAddr)
		require.True(t, ok)
		require.Equal(t, len(tcpAddr.IP), cap(tcpAddr.IP))

		grown := append(tcpAddr.IP, 9) //nolint:gocritic // deliberately appending to a copy
		require.Equal(t, net.IP{1, 2, 3, 4}, tcpAddr.IP)
		require.Len(t, grown, net.IPv4len+1)
	})
}

func Test_tlsAnswerConn(t *testing.T) {
	t.Parallel()
	conn := &tlsAnswerConn{state: &tls.ConnectionState{ServerName: "example.com"}}
	require.NoError(t, conn.Handshake())
	require.Equal(t, "example.com", conn.ConnectionState().ServerName)
}
