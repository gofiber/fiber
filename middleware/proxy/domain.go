package proxy

import (
	"net"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	hostnamepkg "github.com/gofiber/fiber/v3/internal/hostname"
	"github.com/gofiber/fiber/v3/internal/ipv6host"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// foldHostnameLabel returns hostname with its host label folded to lowercase
// Punycode, preserving an explicit port unchanged. It is the construction-time
// counterpart to the SplitPort in DomainForward.
func foldHostnameLabel(hostname string) string {
	if host, port, ok := utils.SplitHostPort(hostname); ok {
		return net.JoinHostPort(hostnamepkg.ToASCII(utilsstrings.ToLower(host)), port)
	}
	return hostnamepkg.ToASCII(utilsstrings.ToLower(hostname))
}

// canonicalHost returns what all spellings of a host without a port have in common, as hostauthorization reads it.
func canonicalHost(host string) string {
	literal := strings.Trim(host, "[]")
	if addr, ok := ipv6host.Parse(literal); ok {
		return ipv6host.String(addr.Unmap(), literal)
	}
	return hostnamepkg.ToASCII(utilsstrings.ToLower(utils.TrimRight(host, '.')))
}

// canonicalPort returns port without its leading zeros, and "" for none.
func canonicalPort(port string) string {
	if digits := utils.TrimLeft(port, '0'); digits != "" || port == "" {
		return digits
	}
	return "0"
}

// DomainForward performs an http request based on the given domain and populates the given http response.
// This method will return a fiber.Handler. It answers a Host that spells hostname in another way, such as with a final
// dot, with fiber.ErrMisdirectedRequest, and leaves every other host to the next handler.
//
// The upstream addr is validated at handler construction: scheme allowlist,
// SSRF block, and URL parsing all run once. Unlike Balancer (which defers
// DNS to dial time to survive transient resolver failures at startup), this
// construction check resolves the host, so a misconfigured or unresolvable
// addr panics at startup instead of failing per request. Each request also
// re-validates the host against the current policy before dispatch.
//
// SSRF note: the per-request validation is an up-front host check, and
// when AllowPrivateIPs is false the dispatching client's dial-time guard
// re-validates the resolved IP at connect time — so a rebinding-capable
// resolver cannot reach a private address through this handler.
func DomainForward(hostname, addr string, clients ...*fasthttp.Client) fiber.Handler {
	base, err := validateUpstream(addr, currentSecurityPolicy(), nil)
	if err != nil {
		panic(err)
	}
	if base.RawQuery != "" {
		base.RawQuery = escapeRawQuery(base.RawQuery)
	}
	// A Unicode hostname literal — entirely natural to write for a non-ASCII
	// domain — never appears on the wire: a conforming client always sends
	// the Punycode form (RFC 5891), so folding once here, rather than on
	// every request, is what makes the two sides comparable at all.
	hostname = foldHostnameLabel(hostname)
	name, port := hostnamepkg.SplitPort(hostname)
	name, port = canonicalHost(name), canonicalPort(port)
	return func(c fiber.Ctx) error {
		// Host names are case-insensitive (RFC 9110 §4.2.3), so compare with EqualFold.
		// Match the host with or without its port; another host is passed on to the next handler.
		host := utils.UnsafeString(c.Request().Host())
		bare, hostPort := hostnamepkg.SplitPort(host)
		spelled := utils.EqualFold(host, hostname) || utils.EqualFold(bare, hostname)
		if !spelled && (!utils.EqualFold(canonicalHost(bare), name) || port != "" && canonicalPort(hostPort) != port) {
			return c.Next()
		}
		// See Balancer: a refused request is not forwarded.
		if errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}
		// The handlers behind must not answer for this host, and a check in front that goes by the spelling did not see it.
		if !spelled {
			return fiber.ErrMisdirectedRequest
		}
		return forwardRouted(c, base, clients...)
	}
}
