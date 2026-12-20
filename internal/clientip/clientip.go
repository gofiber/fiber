// Package clientip is client-address resolution: it turns the peer a request came
// from, the trust settings and the ProxyHeader into the client address c.IP()
// returns, and says where that address came from.
//
// It reads the peer (PeerIP, ReadPeer, FromPeer), judges whether an address is a
// trusted proxy's (Trust), and reads a trusted proxy's ProxyHeader as sent (Raw) or
// walks it (Walk). Package fiber gathers those inputs from a request and its config.
//
// Behind trusted proxies c.IP() can be a proxy's own address, standing in for a
// client whose entry in the ProxyHeader is not an IP address, or the 0.0.0.0 that
// stands for the address a peer on a Unix socket does not have. A middleware that
// decides by c.IP(), as ipfilter does, has to tell those from a client's address,
// and Of tells it, with the Address that c.IP() was read from. Only package fiber
// can answer for a context, and importing fiber here would be a cycle, so fiber
// installs the reader, as it does for appconfig.
package clientip

import (
	"sync"
)

// Source says where the address c.IP() returns came from.
type Source uint8

const (
	// Peer is the peer's own address: no ProxyHeader is read, because the peer is
	// not a trusted proxy or no ProxyHeader is set.
	Peer Source = iota
	// ClientEntry is the first entry of the ProxyHeader, from the right, that is
	// not a trusted proxy's, read with EnableIPValidation.
	ClientEntry
	// LeftmostProxy is the leftmost entry of a ProxyHeader whose entries are all
	// trusted proxies', read with EnableIPValidation.
	LeftmostProxy
	// FellBack is the last trusted proxy the walk passed, or the peer: the walk
	// ended on an entry that is not an IP address, and nothing left of it is read.
	FellBack
	// NoEntry is what c.IP() returns when the ProxyHeader holds no entry: the
	// peer's address with EnableIPValidation, and "" without it.
	NoEntry
	// RawValue is the whole value of the ProxyHeader, as sent, read without
	// EnableIPValidation.
	RawValue
	// Custom is what a context that overrides IP() returns, when that differs from
	// what the walk chose.
	Custom
)

// Address is the client address of a request, as client-address resolution found
// it.
type Address struct {
	// IP is what c.IP() returns.
	IP string
	// Source says where IP came from.
	Source Source
	// Peer is how the peer of the request is connected. A peer on neither TCP nor
	// UDP has no address, so where IP is the peer's, it is the 0.0.0.0 that stands
	// for the address it does not have.
	Peer Transport
	// UnixSocket is whether the request came over a Unix socket, as
	// c.IsFromUnixSocket() answers: by Peer, unless the context overrides it.
	UnixSocket bool
}

var (
	// read answers Of. Every caller holds a fiber.Ctx and so has imported
	// fiber, whose init is ordered before them, and none can see this one.
	read = func(any) Address { return Address{} }
	// readOnce makes "installed once, before main" true of the code rather
	// than of a comment: without it any package could change the address every
	// app reads, and could do it while requests are being served.
	readOnce sync.Once
)

// SetReader installs the function Of answers with. The first call wins, later
// calls and a nil reader are ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetReader(fn func(c any) Address) {
	if fn == nil {
		return
	}
	readOnce.Do(func() { read = fn })
}

// Of returns the client address of c, which must be a fiber.Ctx: what c.IP()
// returns, where that came from and how the peer is connected.
func Of(c any) Address {
	return read(c)
}
