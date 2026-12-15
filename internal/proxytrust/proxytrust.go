// Package proxytrust tells a middleware whether an address is one of an app's
// trusted proxies, which only package fiber can answer.
//
// Behind trusted proxies c.IP() can be a proxy's own address, standing in for a
// client whose entry in the ProxyHeader is not an IP address. A middleware that
// decides by c.IP(), as ipfilter does, has to tell that address from a client's.
// The trusted proxies sit in fiber's unexported config, and importing fiber here
// would be a cycle, so package fiber installs a reader, as it does for appconfig.
package proxytrust

import (
	"net/netip"
	"sync"
)

var (
	// read answers Trusts. Every caller holds a fiber.Ctx and so has imported
	// fiber, whose init is ordered before them, and none can see this one.
	read = func(any, netip.Addr) bool { return false }
	// readOnce makes "installed once, before main" true of the code rather
	// than of a comment: without it any package could retarget whom every app
	// trusts, and could do it while requests are being served.
	readOnce sync.Once
)

// SetReader installs the function Trusts answers with. The first call wins, later
// calls and a nil reader are ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetReader(fn func(app any, addr netip.Addr) bool) {
	if fn == nil {
		return
	}
	readOnce.Do(func() { read = fn })
}

// Trusts reports whether app, which must be a *fiber.App, counts addr among its
// trusted proxies: TrustProxy is on, and addr is one of TrustProxyConfig's Proxies
// or lies in a range its Loopback, Private or LinkLocal turns on. An IPv4-mapped
// IPv6 address is read as the IPv4 address it carries, and a zoned address is
// never a trusted proxy's.
func Trusts(app any, addr netip.Addr) bool {
	return read(app, addr)
}
