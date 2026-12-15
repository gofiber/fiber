package ipfilter

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/iprange"
	"github.com/gofiber/fiber/v3/internal/proxytrust"
	"github.com/gofiber/fiber/v3/log"
)

// Why a request has no client address to judge, and the setting that gives it one
// when a setting can.
var (
	errUnixSocket = errors.New("the request came over a Unix socket and names no client address; " +
		"set ProxyHeader and trust the socket with TrustProxyConfig.UnixSocket, or admit such requests with AllowUnixSocket")
	errUnixSocketPeer = errors.New("UseRemoteIP judges the peer, and a peer on a Unix socket has no address; " +
		"admit such requests with AllowUnixSocket")
	errNotOneIP = errors.New("c.IP() is not one IP address; " +
		"when ProxyHeader is a chain such as X-Forwarded-For, set EnableIPValidation so that c.IP() is the client")
	errEmptyIP    = errors.New("c.IP() is empty: the trusted proxy sent no ProxyHeader")
	errHeaderNoIP = errors.New("the ProxyHeader holds 0.0.0.0 or no valid IP address, and the peer, which is not on TCP, has none")
	errFellBack   = errors.New("the ProxyHeader holds an entry that is not an IP address, such as IP:port or unknown, " +
		"so c.IP() fell back to a trusted proxy's own address; have every proxy send the bare client address")
	errZonedIP  = errors.New("c.IP() carries an IPv6 zone, which names no client")
	errNotOnTCP = errors.New("the peer is not on TCP, so c.IP() is the 0.0.0.0 fasthttp reports for it; " +
		"with UseRemoteIP, a UDP peer's own address is judged")
	errNoPeerIP = errors.New("the peer has no IP address: it is on no IP transport, or its address is empty")
)

// causes are the reasons a request has no client address to judge. Each one logs
// its warning once per middleware, so a harmless first refusal hides no other cause.
var causes = [...]error{
	errUnixSocket, errUnixSocketPeer, errNotOneIP, errEmptyIP, errHeaderNoIP,
	errFellBack, errZonedIP, errNotOnTCP, errNoPeerIP,
}

// New creates a middleware that admits or refuses a request by its client address:
// a DeniedIPs entry refuses it, then an AllowedIPs entry admits it, then
// AllowedIPsFunc decides, and a request that none of them admits is refused when
// AllowedIPs is not empty. A request that names no single client address is
// refused, and the first such refusal for each cause logs a warning that names the
// cause and, where a setting is the fix, that setting.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	allowed := parseEntries("AllowedIPs", cfg.AllowedIPs)
	denied := parseEntries("DeniedIPs", cfg.DeniedIPs)
	clientAddr := clientIPAddr
	if cfg.UseRemoteIP {
		clientAddr = remoteAddr
	}
	var warned atomic.Uint32 // a bit per cause that has logged its warning

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		addr, err := clientAddr(c)
		if err != nil {
			// AllowUnixSocket admits a request on a Unix socket that names no client
			// address. One that names something other than one address, a value that
			// may come from the client, is refused like any other.
			if cfg.AllowUnixSocket && namesNoClient(c, err) {
				return c.Next()
			}
			if firstOfCause(&warned, err) {
				log.Warnf("ipfilter: refusing requests whose client address cannot be judged: %v", err)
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

// firstOfCause records the cause of err in warned and reports whether it is the first
// refusal for that cause. An error outside causes shares one more bit.
func firstOfCause(warned *atomic.Uint32, err error) bool {
	bit := uint32(1) << len(causes)
	for i, cause := range causes {
		if errors.Is(err, cause) {
			bit = 1 << i
			break
		}
	}
	return warned.Or(bit)&bit == 0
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
func namesNoClient(c fiber.Ctx, err error) bool {
	return errors.Is(err, errUnixSocket) || errors.Is(err, errUnixSocketPeer) ||
		(errors.Is(err, errEmptyIP) && c.IsFromUnixSocket())
}

// remoteAddr returns the address of the peer that opened the connection, read as
// IPv4 when it is IPv4-mapped, or why the request has none. It reads the address
// from the peer itself: fasthttp's RemoteIP reports any peer not on TCP as 0.0.0.0.
func remoteAddr(c fiber.Ctx) (netip.Addr, error) {
	var ip net.IP
	switch peer := c.RequestCtx().RemoteAddr().(type) {
	case *net.TCPAddr:
		ip = peer.IP
	case *net.UDPAddr:
		ip = peer.IP
	case *net.UnixAddr:
		return netip.Addr{}, errUnixSocketPeer
	default:
		return netip.Addr{}, errNoPeerIP
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, errNoPeerIP
	}
	return addr.Unmap(), nil
}

// clientIPAddr returns c.IP() as an address, read as IPv4 when it is IPv4-mapped,
// or why it is not one.
func clientIPAddr(c fiber.Ctx) (netip.Addr, error) {
	ip := c.IP()
	addr, ok := utils.ParseIPv4(ip)
	if !ok {
		if addr, ok = utils.ParseIPv6(ip); !ok {
			switch {
			case ip != "":
				return netip.Addr{}, errNotOneIP
			case proxyHeader(c) != "":
				return netip.Addr{}, errEmptyIP
			default:
				// c.IP() is the peer's, and its address is empty.
				return netip.Addr{}, errNoPeerIP
			}
		}
		if addr.Zone() != "" {
			return netip.Addr{}, errZonedIP
		}
		addr = addr.Unmap()
	}
	if _, onTCP := c.RequestCtx().RemoteAddr().(*net.TCPAddr); !onTCP && addr.IsUnspecified() {
		// fasthttp reports a peer that is not on TCP, such as a Unix socket, as
		// 0.0.0.0. An unspecified c.IP() came from that placeholder, or from a trusted
		// proxy's ProxyHeader, written as 0.0.0.0 or holding no valid address
		// (EnableIPValidation then falls back to the peer). The client may have written
		// such a header, so a request that carries one is refused whatever
		// AllowUnixSocket says: only a request without one names no client.
		if proxyHeaderHas(c, anyEntry) {
			return netip.Addr{}, errHeaderNoIP
		}
		if c.IsFromUnixSocket() {
			return netip.Addr{}, errUnixSocket
		}
		return netip.Addr{}, errNotOnTCP
	}
	// With EnableIPValidation, c.IP() walks the ProxyHeader from the right and skips the
	// trusted proxies. An entry that is not an IP address ends the walk, and c.IP() is
	// then the last trusted proxy it passed, or the peer: an address the app trusts,
	// standing in for a client the header names in a way it cannot read. The walk stops
	// earlier only at an address that is not a trusted proxy's, so when c.IP() is a
	// trusted proxy's address and the header holds such an entry, the walk ended on that
	// entry. When the header holds only addresses, or none, a trusted proxy's address is
	// judged, as for a request the proxy makes itself.
	if proxytrust.Trusts(c.App(), addr) && proxyHeaderHas(c, notAnIP) {
		return netip.Addr{}, errFellBack
	}
	return addr, nil
}

// proxyHeader returns the name of the header c.IP() reads the client from, or "" when
// it reads the peer: c.IP() reads the app's ProxyHeader for a request from a trusted
// proxy only.
func proxyHeader(c fiber.Ctx) string {
	if !c.IsProxyTrusted() {
		return ""
	}
	return c.App().Config().ProxyHeader
}

// proxyHeaderHas reports whether the ProxyHeader c.IP() read carries an entry that
// match accepts. A line is matched by its name case-insensitively, as c.IP() matches
// it: under DisableHeaderNormalizing a name keeps the case it was sent in, which
// PeekAll, comparing names byte for byte there, would miss. Every line counts,
// whatever order the store keeps them in.
func proxyHeaderHas(c fiber.Ctx, match func(entry string) bool) bool {
	header := proxyHeader(c)
	if header == "" {
		return false
	}
	for name, value := range c.Request().Header.All() {
		if !utils.EqualFold(utils.UnsafeString(name), header) {
			continue
		}
		for entry := range headerlist.All(utils.UnsafeString(value)) {
			if match(entry) {
				return true
			}
		}
	}
	return false
}

// anyEntry accepts every entry of the ProxyHeader: an empty one is no entry.
func anyEntry(string) bool { return true }

// notAnIP accepts an entry c.IP() does not read as an IP address, which ends its
// walk of the ProxyHeader: an address with a port or a zone, or a word such as unknown.
func notAnIP(entry string) bool { return !utils.IsIPv4(entry) && !utils.IsIPv6(entry) }
