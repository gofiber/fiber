package ipfilter

import (
	"errors"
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

// Why a request has no client address to judge. Some messages also say what to change.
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
// cause and, for some causes, what to change.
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
// or why it names no client to judge.
func clientIPAddr(c fiber.Ctx) (netip.Addr, error) {
	ip, source := clientip.Of(c)
	addr, ok := utils.ParseIPv4(ip)
	if !ok {
		if addr, ok = utils.ParseIPv6(ip); !ok {
			switch {
			case ip != "":
				return netip.Addr{}, errNotOneIP
			case source == clientip.NoEntry:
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
	// fasthttp reports a peer that is not on TCP, such as a Unix socket, as 0.0.0.0.
	_, onTCP := c.RequestCtx().RemoteAddr().(*net.TCPAddr)
	placeholder := !onTCP && addr.IsUnspecified()
	switch {
	case placeholder && (source == clientip.Entry || source == clientip.FellBack):
		// The ProxyHeader names 0.0.0.0 or no IP address. The client may have written
		// it, so AllowUnixSocket does not admit the request.
		return netip.Addr{}, errHeaderNoIP
	case source == clientip.FellBack:
		// c.IP() is a trusted proxy's own address, standing in for a client the
		// header names in a way it cannot read.
		return netip.Addr{}, errFellBack
	case placeholder && c.IsFromUnixSocket():
		return netip.Addr{}, errUnixSocket
	case placeholder:
		return netip.Addr{}, errNotOnTCP
	default:
		return addr, nil
	}
}
