package httpbridge

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
)

// noopConn is the net.Conn handed to fasthttp's RequestCtx for the requests of a
// net/http server. Unlike fasthttp's internal fakeAddrer (installed by
// RequestCtx.Init), whose Write panics, it silently discards writes so that
// interim responses written directly to the connection (e.g. a 103 from
// SendEarlyHints) degrade gracefully: the final response is still delivered
// through the http.ResponseWriter copy-back. It records a Close, as c.Drop and
// c.End make, and whether a final response was written before it, as c.End does.
type noopConn struct {
	remoteAddr net.Addr
	localAddr  net.Addr // the address net/http's server took the connection on, nil when it names none
	closed     atomic.Bool
	answered   atomic.Bool
}

func (c *noopConn) reset(remoteAddr, localAddr net.Addr) {
	c.remoteAddr = remoteAddr
	c.localAddr = localAddr
	c.closed.Store(false)
	c.answered.Store(false)
}

// dropped reports whether the handler closed the connection without writing a response to it.
func (c *noopConn) dropped() bool {
	return c.closed.Load() && !c.answered.Load()
}

// Discards reports whether what is written to conn is dropped, as net/http sends the response once the handlers have returned.
func Discards(conn net.Conn) bool {
	switch conn.(type) {
	case *noopConn, *tlsNoopConn:
		return true
	default:
		return false
	}
}

// tlsNoopConn is the connection handed to fasthttp for a request net/http
// served over TLS; fasthttp detects TLS by a ConnectionState method.
type tlsNoopConn struct {
	noopConn
	state tls.ConnectionState
}

func (c *tlsNoopConn) ConnectionState() tls.ConnectionState {
	return c.state
}

// Handshake is a no-op; net/http already performed the real one.
func (*tlsNoopConn) Handshake() error {
	return nil
}

func (*noopConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c *noopConn) Write(p []byte) (int, error) {
	if !c.closed.Load() && isFinalResponse(p) {
		c.answered.Store(true)
	}
	return len(p), nil
}

func (c *noopConn) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *noopConn) LocalAddr() net.Addr {
	if c.localAddr == nil {
		return &net.TCPAddr{}
	}
	return c.localAddr
}

func (c *noopConn) RemoteAddr() net.Addr {
	if c.remoteAddr == nil {
		return &net.TCPAddr{}
	}
	return c.remoteAddr
}

func (*noopConn) SetDeadline(time.Time) error      { return nil }
func (*noopConn) SetReadDeadline(time.Time) error  { return nil }
func (*noopConn) SetWriteDeadline(time.Time) error { return nil }

// isFinalResponse reports whether p begins with the status line of a response other than an interim one (1xx but 101).
func isFinalResponse(p []byte) bool {
	const prefix = "HTTP/"
	if len(p) < len(prefix) || string(p[:len(prefix)]) != prefix {
		return false
	}
	sp := bytes.IndexByte(p, ' ')
	if sp < 0 || len(p) < sp+4 {
		return false
	}
	status := p[sp+1 : sp+4]
	return status[0] != '1' || string(status) == "101"
}

// tcpAddrBuf co-locates a net.TCPAddr with the storage for its IP so the
// common "ip:port" remote address form costs one allocation instead of two
// (one for the address, one for the IP slice).
//
// The buffer is deliberately not pooled: RemoteAddr()/RemoteIP() hand this
// value to user code, which may legitimately keep it past the handler — an
// async access log, a connection registry — so every request gets its own.
type tcpAddrBuf struct {
	addr net.TCPAddr
	ip   [16]byte
}

// newTCPAddr returns a TCPAddr backed by inline IP storage. The IP slice is
// capped at its length so appending to it allocates instead of writing into
// the rest of the buffer.
func newTCPAddr(ip []byte, port int, zone string) *net.TCPAddr {
	buf := &tcpAddrBuf{}
	n := copy(buf.ip[:], ip)
	buf.addr.IP = buf.ip[:n:n]
	buf.addr.Port = port
	buf.addr.Zone = zone
	return &buf.addr
}

var (
	ErrRemoteAddrEmpty   = errors.New("remote address cannot be empty")
	ErrRemoteAddrTooLong = errors.New("remote address too long")
)

func isUnixNetwork(network string) bool {
	return network == "unix" || network == "unixgram" || network == "unixpacket"
}

// parseDecimalPort parses a purely numeric port string. Anything else —
// signs, service names like "http", overflow — reports ok=false so the
// caller falls back to net.ResolveTCPAddr, which handles the long tail.
func parseDecimalPort(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	port := 0
	for i := 0; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return 0, false
		}
		port = port*10 + int(d)
	}
	return port, port <= 65535
}

func resolveRemoteAddr(remoteAddr string, localAddr any) (net.Addr, error) {
	if addr, ok := localAddr.(net.Addr); ok && isUnixNetwork(addr.Network()) {
		return addr, nil
	}

	// Validate input to prevent malformed addresses
	if remoteAddr == "" {
		return nil, ErrRemoteAddrEmpty
	}

	// Fast path: "ip:port" literals — the only form net/http servers set on
	// Request.RemoteAddr — build the TCPAddr directly instead of going
	// through net.ResolveTCPAddr's resolver machinery. Hostnames, service
	// port names, and anything else fall through to the resolver below.
	if host, portStr, hasPort := utils.SplitHostPort(remoteAddr); hasPort {
		if port, ok := parseDecimalPort(portStr); ok {
			if ip, ok := utils.ParseIPv4(host); ok {
				a := ip.As4()
				return newTCPAddr(a[:], port, ""), nil
			}
			if ip, ok := utils.ParseIPv6(host); ok {
				a := ip.As16()
				return newTCPAddr(a[:], port, ip.Zone()), nil
			}
		}
	}

	resolved, err := net.ResolveTCPAddr("tcp", remoteAddr)
	if err == nil {
		return resolved, nil
	}

	var addrErr *net.AddrError
	if errors.As(err, &addrErr) && addrErr != nil && addrErr.Err == "missing port in address" {
		if len(remoteAddr) > 253 { // Max hostname length
			return nil, ErrRemoteAddrTooLong
		}
		remoteAddr = net.JoinHostPort(remoteAddr, "80")
		resolved, err2 := net.ResolveTCPAddr("tcp", remoteAddr)
		if err2 != nil {
			return nil, fmt.Errorf("failed to resolve TCP address after adding port: %w", err2)
		}
		return resolved, nil
	}
	return nil, fmt.Errorf("failed to resolve TCP address: %w", err)
}
