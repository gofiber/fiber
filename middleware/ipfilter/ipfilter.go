package ipfilter

import (
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/clientip"
	"github.com/gofiber/fiber/v3/internal/iprange"
	"github.com/gofiber/fiber/v3/log"
)

// A cause is why a request names no client address to judge. Each one is a bit of
// its own, so it logs its warning once per middleware and a harmless first refusal
// hides no other cause.
type cause uint32

const (
	causeUnixSocket cause = 1 << iota
	causeUnixSocketPeer
	causeNotOneIP
	causeEmptyIP
	causeHeaderNoIP
	causeFellBack
	causeZonedIP
	causeNotOnTCPOrUDP
	causeNoPeerIP
	causeCustomIP
)

// causeText says what each cause is. Some messages also say what to change.
var causeText = map[cause]string{
	causeUnixSocket: "the request came over a Unix socket and names no client address; " +
		"set ProxyHeader and trust the socket with TrustProxyConfig.UnixSocket, or admit such requests with AllowUnixSocket",
	causeUnixSocketPeer: "UseRemoteIP judges the peer, and a peer on a Unix socket has no address; " +
		"admit such requests with AllowUnixSocket",
	causeNotOneIP: "c.IP() is not one IP address; " +
		"when ProxyHeader is a chain such as X-Forwarded-For, set EnableIPValidation so that c.IP() is the client",
	causeEmptyIP:    "c.IP() is empty: the trusted proxy sent no ProxyHeader",
	causeHeaderNoIP: "the ProxyHeader holds 0.0.0.0 or no valid IP address, and the peer, which is on neither TCP nor UDP, has none",
	causeFellBack: "the ProxyHeader holds an entry that is not an IP address, such as IP:port or unknown, " +
		"so c.IP() fell back to a trusted proxy's own address; have every proxy send the bare client address",
	causeZonedIP:       "c.IP() carries an IPv6 zone, which names no client",
	causeNotOnTCPOrUDP: "the peer is on neither TCP nor UDP, so c.IP() is the 0.0.0.0 that stands for its missing address",
	causeNoPeerIP:      "the peer has no IP address: it is on no IP transport, or its address is empty",
	causeCustomIP: "c.IP(), which the context overrides, is not one IP address, or is 0.0.0.0 or ::, " +
		"such as the 0.0.0.0 fasthttp's RemoteIP reports for any peer not on TCP",
}

// String returns what the cause is, for its warning.
func (c cause) String() string { return causeText[c] }

// New creates a middleware that admits or refuses a request by its client address:
// a DeniedIPs entry refuses it, then an AllowedIPs entry admits it, then
// AllowedIPsFunc decides, and a request that none of them admits is refused when
// AllowedIPs is not empty. A request that names no single client address is
// refused, and the first such refusal for each cause logs a warning that names the
// cause and, for some causes, what to change.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	allowed := parseEntries("AllowedIPs", cfg.AllowedIPs)
	denied := parseEntries("DeniedIPs", cfg.DeniedIPs)
	clientAddr := clientIPAddr
	if cfg.UseRemoteIP {
		clientAddr = remoteAddr
	}
	var warned atomic.Uint32 // the causes that have logged their warning

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		addr, why := clientAddr(c)
		if why != 0 {
			// AllowUnixSocket admits a request on a Unix socket that names no client
			// address. One that names something other than one address, a value that
			// may come from the client, is refused like any other.
			if cfg.AllowUnixSocket && namesNoClient(c, why) {
				return c.Next()
			}
			if warned.Or(uint32(why))&uint32(why) == 0 {
				log.Warnf("ipfilter: refusing requests whose client address cannot be judged: %v", why)
			}
			return cfg.ErrorHandler(c, ErrNoClientIP)
		}

		switch {
		case denied.Contains(addr):
			return cfg.ErrorHandler(c, ErrForbiddenIP)
		case allowed.Contains(addr):
			return c.Next()
		case cfg.AllowedIPsFunc != nil:
			if cfg.AllowedIPsFunc(addr) {
				return c.Next()
			}
			return cfg.ErrorHandler(c, ErrForbiddenIP)
		case !allowed.Empty():
			return cfg.ErrorHandler(c, ErrForbiddenIP)
		default:
			return c.Next()
		}
	}
}

// parseEntries reads the entries of the config field named field, panicking on one
// that would match addresses other than the ones it names.
func parseEntries(field string, entries []string) iprange.Set {
	var set iprange.Set
	for _, entry := range entries {
		prefix, err := iprange.ParseStrict(entry)
		if err != nil {
			panic(fmt.Sprintf("ipfilter: %s: %v", field, err))
		}
		set.Add(prefix)
	}
	return set
}

// namesNoClient reports whether a request on a Unix socket names no client address:
// the socket peer has none, or a trusted proxy on the socket sent no ProxyHeader.
func namesNoClient(c fiber.Ctx, why cause) bool {
	return why == causeUnixSocket || why == causeUnixSocketPeer || (why == causeEmptyIP && c.IsFromUnixSocket())
}

// remoteAddr returns the address of the peer that opened the connection, read as
// IPv4 when it is IPv4-mapped, or why the request has none. It reads the address
// from the peer itself: fasthttp's RemoteIP reports any peer not on TCP as 0.0.0.0.
func remoteAddr(c fiber.Ctx) (netip.Addr, cause) {
	var ip net.IP
	switch peer := c.RequestCtx().RemoteAddr().(type) {
	case *net.TCPAddr:
		ip = peer.IP
	case *net.UDPAddr:
		ip = peer.IP
	case *net.UnixAddr:
		return netip.Addr{}, causeUnixSocketPeer
	default:
		return netip.Addr{}, causeNoPeerIP
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, causeNoPeerIP
	}
	return addr.Unmap(), 0
}

// clientIPAddr returns c.IP() as an address, read as IPv4 when it is IPv4-mapped,
// or why it names no client to judge.
func clientIPAddr(c fiber.Ctx) (netip.Addr, cause) {
	ip, source := clientip.Of(c)
	addr, ok := utils.ParseIPv4(ip)
	if !ok {
		if addr, ok = utils.ParseIPv6(ip); !ok {
			switch {
			case source == clientip.Custom:
				return netip.Addr{}, causeCustomIP
			case ip != "":
				return netip.Addr{}, causeNotOneIP
			case source == clientip.NoEntry:
				return netip.Addr{}, causeEmptyIP
			default:
				// c.IP() is the peer's, and its address is empty.
				return netip.Addr{}, causeNoPeerIP
			}
		}
		if addr.Zone() != "" {
			return netip.Addr{}, causeZonedIP
		}
		addr = addr.Unmap()
	}
	if source == clientip.Custom {
		// The context's own IP() chose this address, so it is judged as given, unless it is
		// 0.0.0.0 or ::, as an override that returns fasthttp's RemoteIP gives for a UDP peer.
		if addr.IsUnspecified() {
			return netip.Addr{}, causeCustomIP
		}
		return addr, 0
	}
	// c.IP() reads the address of a peer on TCP or UDP, and 0.0.0.0 stands for the
	// missing address of a peer on any other transport, such as a Unix socket.
	var hasAddr bool
	switch c.RequestCtx().RemoteAddr().(type) {
	case *net.TCPAddr, *net.UDPAddr:
		hasAddr = true
	}
	placeholder := !hasAddr && addr.IsUnspecified()
	switch {
	case placeholder && (source == clientip.Entry || source == clientip.FellBack):
		// The ProxyHeader names 0.0.0.0 or no IP address. The client may have written
		// it, so AllowUnixSocket does not admit the request.
		return netip.Addr{}, causeHeaderNoIP
	case source == clientip.FellBack:
		// c.IP() is a trusted proxy's own address, standing in for a client the
		// header names in a way it cannot read.
		return netip.Addr{}, causeFellBack
	case placeholder && c.IsFromUnixSocket():
		return netip.Addr{}, causeUnixSocket
	case placeholder:
		return netip.Addr{}, causeNotOnTCPOrUDP
	default:
		return addr, 0
	}
}
