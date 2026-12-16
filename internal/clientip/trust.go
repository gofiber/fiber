package clientip

import (
	"net/netip"

	"github.com/gofiber/fiber/v3/internal/iprange"
)

// Trust is which addresses are a trusted proxy's, as TrustProxyConfig sets them: Proxies holds the addresses and
// ranges its Proxies name, and the flags are its range settings.
type Trust struct {
	Proxies   *iprange.Set
	Loopback  bool
	Private   bool
	LinkLocal bool
}

// TrustsAddr reports whether addr is a trusted proxy's: in a range that Loopback, Private or LinkLocal turns on, or
// among Proxies. An IPv4-mapped address is read as the IPv4 address it carries, by the range checks and the set alike.
//
// It judges the entries of the ProxyHeader. IsProxyTrusted judges the peer by the same settings with checks of its
// own, inline on its hot path, and the tests of both hold them to the same answers.
func (t *Trust) TrustsAddr(addr netip.Addr) bool {
	if t.Loopback && addr.IsLoopback() {
		return true
	}
	if t.Private && addr.IsPrivate() {
		return true
	}
	if t.LinkLocal && addr.IsLinkLocalUnicast() {
		return true
	}
	// Empty inlines, so a config that names no proxy answers without a call into the set.
	return t.Proxies != nil && !t.Proxies.Empty() && t.Proxies.Contains(addr)
}
