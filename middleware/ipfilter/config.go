package ipfilter

import (
	"errors"
	"net/netip"

	"github.com/gofiber/fiber/v3"
)

// ErrForbiddenIP is passed to ErrorHandler when the client address is denied, or is not allowed.
var ErrForbiddenIP = errors.New("ipfilter: forbidden ip")

// ErrNoClientIP is passed to ErrorHandler when the request names no single client address to judge.
var ErrNoClientIP = errors.New("ipfilter: no usable client ip")

// Config defines the config for the IP filter middleware.
type Config struct {
	// Next defines a function to skip this middleware when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// AllowedIPsFunc decides for an address that no AllowedIPs or DeniedIPs entry
	// matches: true admits the request, false refuses it. It receives the client
	// address with an IPv4-mapped IPv6 address read as IPv4, and is called by many
	// requests at once.
	//
	// Optional. Default: nil
	AllowedIPsFunc func(ip netip.Addr) bool

	// ErrorHandler answers a refused request. It receives ErrForbiddenIP when the
	// address is denied or not allowed, and ErrNoClientIP when the request names no
	// single client address.
	//
	// Optional. Default: returns fiber.ErrForbidden, which the app's ErrorHandler answers.
	ErrorHandler fiber.ErrorHandler

	// AllowedIPs lists the IP addresses ("203.0.113.7", "2001:db8::1") and CIDR
	// prefixes ("10.0.0.0/8", "2001:db8::/32") that are admitted. When it is not
	// empty, an address that matches no entry, and that AllowedIPsFunc does not
	// admit, is refused. An IPv4-mapped entry is read as the IPv4 address or prefix
	// it carries. New panics on an entry that does not parse, a prefix with host bits
	// set ("10.0.0.5/8"), a zoned address and an IPv4-mapped prefix shorter than /96.
	//
	// Optional. Default: nil
	AllowedIPs []string

	// DeniedIPs lists the IP addresses and CIDR prefixes that are refused, written as
	// in AllowedIPs. A denied address is refused even when AllowedIPs or
	// AllowedIPsFunc would admit it.
	//
	// Optional. Default: nil
	DeniedIPs []string

	// UseRemoteIP judges the address of the peer that opened the connection instead
	// of c.IP(), so the ProxyHeader is ignored. Behind a proxy that peer is the proxy.
	// A peer on a Unix socket has no address, so only AllowUnixSocket admits it, and
	// a peer on any other transport but TCP or UDP is refused.
	//
	// Optional. Default: false
	UseRemoteIP bool

	// AllowUnixSocket admits a request that arrived over a Unix domain socket and
	// names no client address. fasthttp reports such a peer as 0.0.0.0, which is
	// refused otherwise; trust the socket with TrustProxyConfig.UnixSocket and set
	// ProxyHeader to judge the client that a proxy on the socket names.
	//
	// Optional. Default: false
	AllowUnixSocket bool
}

// ConfigDefault is the default config. It has no rules, so New needs AllowedIPs,
// DeniedIPs or AllowedIPsFunc set on top of it.
var ConfigDefault = Config{}

// configDefault returns config with its defaults applied. It panics when the config
// has no rule to filter by.
func configDefault(config ...Config) Config {
	cfg := ConfigDefault
	if len(config) > 0 {
		cfg = config[0]
	}

	if len(cfg.AllowedIPs) == 0 && len(cfg.DeniedIPs) == 0 && cfg.AllowedIPsFunc == nil {
		panic("ipfilter: AllowedIPs, DeniedIPs or AllowedIPsFunc is required")
	}

	if cfg.ErrorHandler == nil {
		cfg.ErrorHandler = func(_ fiber.Ctx, _ error) error {
			return fiber.ErrForbidden
		}
	}

	return cfg
}
