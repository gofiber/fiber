package ipfilter

import (
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/iprange"
	"github.com/gofiber/fiber/v3/log"
)

// Why a request has no client address to judge, and the setting that gives it one.
var (
	errUnixSocket = errors.New("the request came over a Unix socket and names no client address; " +
		"set ProxyHeader and trust the socket with TrustProxyConfig.UnixSocket, or admit such requests with AllowUnixSocket")
	errNotOneIP = errors.New("c.IP() is not one IP address; " +
		"when ProxyHeader is a chain such as X-Forwarded-For, set EnableIPValidation so that c.IP() is the client")
	errEmptyIP    = errors.New("c.IP() is empty: the trusted proxy sent no ProxyHeader")
	errHeaderNoIP = errors.New("the ProxyHeader on a Unix socket holds 0.0.0.0 or no valid IP address")
	errZonedIP    = errors.New("c.IP() carries an IPv6 zone, which names no client")
	errNoPeerIP   = errors.New("the peer has no IP address")
)

// New creates a middleware that admits or refuses a request by its client address:
// a DeniedIPs entry refuses it, then an AllowedIPs entry admits it, then
// AllowedIPsFunc decides, and a request that none of them admits is refused when
// AllowedIPs is not empty. A request that names no single client address is
// refused, and the first such refusal logs a warning that names the setting to fix.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	allowed := parseEntries("AllowedIPs", cfg.AllowedIPs)
	denied := parseEntries("DeniedIPs", cfg.DeniedIPs)
	clientAddr := clientIPAddr
	if cfg.UseRemoteIP {
		clientAddr = remoteAddr
	}
	var warned atomic.Bool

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
			if warned.CompareAndSwap(false, true) {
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
	return errors.Is(err, errUnixSocket) || (errors.Is(err, errEmptyIP) && c.IsFromUnixSocket())
}

// remoteAddr returns the address of the peer that opened the connection, read as
// IPv4 when it is IPv4-mapped, or why the request has none.
func remoteAddr(c fiber.Ctx) (netip.Addr, error) {
	if c.IsFromUnixSocket() {
		return netip.Addr{}, errUnixSocket
	}
	addr, ok := netip.AddrFromSlice(c.RequestCtx().RemoteIP())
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
			if ip == "" {
				return netip.Addr{}, errEmptyIP
			}
			return netip.Addr{}, errNotOneIP
		}
		if addr.Zone() != "" {
			return netip.Addr{}, errZonedIP
		}
		addr = addr.Unmap()
	}
	// fasthttp reports a peer that is not on TCP, a Unix socket, as 0.0.0.0. An
	// unspecified c.IP() on a socket whose trusted proxy sent a ProxyHeader came from
	// that header, written as 0.0.0.0 or holding no valid address (EnableIPValidation
	// then falls back to the peer): the client may have written it, so it names no
	// address rather than no client.
	if addr.IsUnspecified() && c.IsFromUnixSocket() {
		if proxyHeaderSent(c) {
			return netip.Addr{}, errHeaderNoIP
		}
		return netip.Addr{}, errUnixSocket
	}
	return addr, nil
}

// proxyHeaderSent reports whether c.IP() read the app's ProxyHeader and the request
// carries an element of it.
func proxyHeaderSent(c fiber.Ctx) bool {
	header := c.App().Config().ProxyHeader
	if header == "" || !c.IsProxyTrusted() {
		return false
	}
	for range headerlist.AllLines(c.Request().Header.PeekAll(header)) {
		return true
	}
	return false
}
