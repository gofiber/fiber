package ipfilter

import (
	"fmt"
	"net/netip"
	"sync/atomic"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/clientip"
	"github.com/gofiber/fiber/v3/internal/freshness"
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

		addr, why, socket := clientAddr(c)
		if why != 0 {
			// AllowUnixSocket admits a request on a Unix socket that names no client
			// address. One that names something other than one address, a value that
			// may come from the client, is refused like any other.
			if cfg.AllowUnixSocket && socket {
				return c.Next()
			}
			if warned.Or(uint32(why))&uint32(why) == 0 {
				log.Warnf("ipfilter: refusing requests whose client address cannot be judged: %v", why)
			}
			return cfg.refuse(c, ErrNoClientIP)
		}

		switch {
		case denied.Contains(addr):
			return cfg.refuse(c, ErrForbiddenIP)
		case allowed.Contains(addr):
			return c.Next()
		case cfg.AllowedIPsFunc != nil:
			if cfg.AllowedIPsFunc(addr) {
				return c.Next()
			}
			return cfg.refuse(c, ErrForbiddenIP)
		case !allowed.Empty():
			return cfg.refuse(c, ErrForbiddenIP)
		default:
			return c.Next()
		}
	}
}

// refuse answers with the ErrorHandler. No cache keys on the address of a client.
func (cfg *Config) refuse(c fiber.Ctx, err error) error {
	freshness.Mark(c.RequestCtx())
	return cfg.ErrorHandler(c, err)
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

// remoteAddr returns the address of the peer that opened the connection, read as
// IPv4 when it is IPv4-mapped. When the peer has no address, it returns why instead,
// and reports whether the peer is on a Unix socket, which AllowUnixSocket admits.
// It reads the peer as core does, not through fasthttp's RemoteIP, which reports
// every peer that is not on TCP as 0.0.0.0.
func remoteAddr(c fiber.Ctx) (netip.Addr, cause, bool) {
	peer := clientip.ReadPeer(clientip.RemoteAddr(c.RequestCtx()))
	switch {
	case peer.Addr.IsValid():
		return peer.Addr, 0, false
	case peer.Transport == clientip.OnUnixSocket:
		return netip.Addr{}, causeUnixSocketPeer, true
	default:
		return netip.Addr{}, causeNoPeerIP, false
	}
}

// clientIPAddr returns c.IP() as an address, read as IPv4 when it is IPv4-mapped.
// When c.IP() names no client to judge, it returns why instead, and reports whether
// the request came over a Unix socket without naming any client address, which
// AllowUnixSocket admits: the peer on the socket has no address, or a trusted proxy
// on the socket sent no ProxyHeader.
func clientIPAddr(c fiber.Ctx) (netip.Addr, cause, bool) {
	client := clientip.Of(c)
	addr, ok := utils.ParseIPv4(client.IP)
	if !ok {
		if addr, ok = utils.ParseIPv6(client.IP); !ok {
			switch {
			case client.Source == clientip.Custom:
				return netip.Addr{}, causeCustomIP, false
			case client.IP != "":
				return netip.Addr{}, causeNotOneIP, false
			case client.Source == clientip.NoEntry:
				return netip.Addr{}, causeEmptyIP, client.UnixSocket
			default:
				// c.IP() is the peer's, and its address is empty.
				return netip.Addr{}, causeNoPeerIP, false
			}
		}
		if addr.Zone() != "" {
			return netip.Addr{}, causeZonedIP, false
		}
		addr = addr.Unmap()
	}
	if client.Source == clientip.Custom {
		// The context's own IP() chose this address, so it is judged as given, unless it is
		// 0.0.0.0 or ::, as an override that returns fasthttp's RemoteIP gives for a UDP peer.
		if addr.IsUnspecified() {
			return netip.Addr{}, causeCustomIP, false
		}
		return addr, 0, false
	}
	// c.IP() reads the address of a peer on TCP or UDP, and 0.0.0.0 stands for the
	// missing address of a peer on any other transport, such as a Unix socket.
	placeholder := client.Peer != clientip.OnIP && addr.IsUnspecified()
	// c.IP() came from the ProxyHeader: one of its entries, its whole value, or the
	// fallback from an entry that is not an IP address.
	fromHeader := client.Source == clientip.ClientEntry || client.Source == clientip.LeftmostProxy ||
		client.Source == clientip.RawValue || client.Source == clientip.FellBack
	switch {
	case placeholder && fromHeader:
		// The ProxyHeader names 0.0.0.0 or no IP address. The client may have written
		// it, so AllowUnixSocket does not admit the request.
		return netip.Addr{}, causeHeaderNoIP, false
	case client.Source == clientip.FellBack:
		// c.IP() is a trusted proxy's own address, standing in for a client the
		// header names in a way it cannot read.
		return netip.Addr{}, causeFellBack, false
	case placeholder && client.UnixSocket:
		return netip.Addr{}, causeUnixSocket, true
	case placeholder:
		return netip.Addr{}, causeNotOnTCPOrUDP, false
	default:
		return addr, 0, false
	}
}
