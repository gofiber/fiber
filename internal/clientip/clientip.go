// Package clientip resolves the client address of a request: it reads the peer the
// request came from (PeerIP, ReadPeer), judges whether a ProxyHeader entry is a
// trusted proxy's (Trust), and tells a middleware the address c.IP() returns and
// where that address came from (Of), which only package fiber can answer.
//
// Behind trusted proxies c.IP() can be a proxy's own address, standing in for a
// client whose entry in the ProxyHeader is not an IP address. A middleware that
// decides by c.IP(), as ipfilter does, has to tell that address from a client's,
// and only the walk that chose it knows which it is. The walk is unexported, and
// importing fiber here would be a cycle, so package fiber installs a reader, as it
// does for appconfig.
package clientip

import (
	"sync"
)

// Source says where the address c.IP() returns came from.
type Source uint8

const (
	// Peer is the peer's address: no ProxyHeader is read for the request, because
	// the peer is not a trusted proxy or no ProxyHeader is set.
	Peer Source = iota
	// Entry is an entry of the ProxyHeader, or its whole value without
	// EnableIPValidation.
	Entry
	// NoEntry is what c.IP() returns when the ProxyHeader holds no entry: the
	// peer's address with EnableIPValidation, and "" without it.
	NoEntry
	// FellBack is the last trusted proxy the walk passed, or the peer: the walk
	// ended on an entry that is not an IP address, and nothing left of it is read.
	FellBack
	// Custom is what a context that overrides IP() returns, when that differs from
	// what the walk chose.
	Custom
)

var (
	// read answers Of. Every caller holds a fiber.Ctx and so has imported
	// fiber, whose init is ordered before them, and none can see this one.
	read = func(any) (string, Source) { return "", Peer }
	// readOnce makes "installed once, before main" true of the code rather
	// than of a comment: without it any package could change the address every
	// app reads, and could do it while requests are being served.
	readOnce sync.Once
)

// SetReader installs the function Of answers with. The first call wins, later
// calls and a nil reader are ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetReader(fn func(c any) (string, Source)) {
	if fn == nil {
		return
	}
	readOnce.Do(func() { read = fn })
}

// Of returns what c.IP() returns for c, which must be a fiber.Ctx, and where that
// address came from.
func Of(c any) (string, Source) {
	return read(c)
}
