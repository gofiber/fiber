package fiber

import (
	"net/netip"

	"github.com/gofiber/fiber/v3/internal/proxytrust"
)

// A middleware that decides by c.IP(), as ipfilter does, has to know whether
// that address is a trusted proxy's: behind trusted proxies it can be one,
// standing in for a client the ProxyHeader names by no IP address. It cannot
// ask the config directly: config is unexported, and importing the package it
// asks through here would be a cycle.
//
// From init rather than New, so no request can reach it before it is set.
func init() {
	proxytrust.SetReader(func(a any, addr netip.Addr) bool {
		app, ok := a.(*App)
		if !ok {
			return false
		}
		// A nil app faults here, as reading Config() off one would. No proxy is
		// listed with a zone, which is local to the host that wrote it.
		return app.config.TrustProxy && addr.Zone() == "" && app.config.TrustProxyConfig.trusts(addr.Unmap())
	})
}
