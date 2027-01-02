package clientip

import (
	"net"
	"net/netip"

	"github.com/valyala/fasthttp"
)

// Transport says how a peer is connected, as far as its address goes.
type Transport uint8

const (
	// OnIP is a peer on TCP or UDP, which is read by its own IP address.
	OnIP Transport = iota
	// OnUnixSocket is a peer on a Unix socket, which has no address.
	OnUnixSocket
	// OnOther is a peer on any other transport, whose address is not read.
	OnOther
)

// PeerIP reads the peer of a request from the address its connection reports: its IP address on TCP or UDP, which
// may be missing, and how it is connected. fasthttp's RemoteIP reads the address of a peer on TCP only and reports
// every other peer as 0.0.0.0, so a peer on UDP is read by its own address here as well.
//
// This is the only place where core and ipfilter tell transports apart. It is small enough to inline, so the hot paths
// of IsProxyTrusted, IsFromLocal and c.IP() read the peer through it without a call.
func PeerIP(addr net.Addr) (net.IP, Transport) {
	// TCP, the common case, goes first by a single comparison: a type switch tries its cases in the order of their
	// type hashes, which puts the Unix-socket case before it.
	if peer, ok := addr.(*net.TCPAddr); ok {
		return peer.IP, OnIP
	}
	switch peer := addr.(type) {
	case *net.UDPAddr:
		return peer.IP, OnIP
	case *net.UnixAddr:
		return nil, OnUnixSocket
	default:
		return nil, OnOther
	}
}

// RemoteAddr returns the address of the peer of fctx, or nil where its connection reports none, as one the peer has reset
// may. fasthttp reads that as a TCP peer at 0.0.0.0, which a check of the address would take for the peer's own.
func RemoteAddr(fctx *fasthttp.RequestCtx) net.Addr {
	addr := fctx.RemoteAddr()
	if peer, ok := addr.(*net.TCPAddr); ok && peer.IP.IsUnspecified() && ReportsNone(fctx) {
		return nil
	}
	return addr
}

// ReportsNone reports whether the connection of fctx has no address of its peer.
func ReportsNone(fctx *fasthttp.RequestCtx) bool {
	conn := fctx.Conn()
	return conn != nil && conn.RemoteAddr() == nil
}

// PeerString returns the address of a peer, which PeerIP read as ip on transport, in the form c.IP() answers with: ""
// for a peer on TCP or UDP whose address is missing, and 0.0.0.0 for a peer on any other transport, such as a Unix
// socket, which has no address. It is small enough to inline.
func PeerString(ip net.IP, transport Transport) string {
	switch {
	case transport != OnIP:
		return "0.0.0.0"
	case ip == nil:
		return ""
	default:
		return ip.String()
	}
}

// FromPeer returns the client address of a request whose ProxyHeader is not read: its peer's address, which PeerIP
// read as ip on transport.
func FromPeer(ip net.IP, transport Transport) Address {
	return Address{IP: PeerString(ip, transport), Source: Peer, Peer: transport, UnixSocket: transport == OnUnixSocket}
}

// PeerAddr is the peer of a request as a netip address. Addr is read as IPv4 when it is IPv4-mapped and without a
// zone; it is valid only for a peer on TCP or UDP, and not for one of those whose address is missing.
type PeerAddr struct {
	Addr      netip.Addr
	Transport Transport
}

// ReadPeer reads the peer as PeerIP does, as a netip address.
func ReadPeer(addr net.Addr) PeerAddr {
	ip, transport := PeerIP(addr)
	if transport != OnIP {
		return PeerAddr{Transport: transport}
	}
	// A missing or malformed address stays invalid. The zone of an IPv6 address is left out: c.IP() never answered
	// with it.
	parsed, ok := netip.AddrFromSlice(ip)
	if !ok {
		return PeerAddr{Transport: OnIP}
	}
	return PeerAddr{Addr: parsed.Unmap(), Transport: OnIP}
}
