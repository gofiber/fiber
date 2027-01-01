package limiter

import (
	"math"
	"net/netip"
	"reflect"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

const defaultLimiterMax = 5

// clientNetworkBits is the length of the IPv6 network that the default key takes for one client.
const clientNetworkBits = 64

// nat64Prefix is the well-known prefix a translator puts before an IPv4 address to write it as an IPv6 one (RFC 6052
// §2.1).
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// Config defines the config for middleware.
type Config struct {
	// Storage is used to store the state of the middleware
	//
	// Default: an in memory store for this process only
	Storage fiber.Storage

	// LimiterMiddleware is the struct that implements a limiter middleware.
	//
	// Default: a new Fixed Window Rate Limiter
	LimiterMiddleware Handler
	// Next defines a function to skip this middleware when returned true. It runs before MaxFunc.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// A function to dynamically calculate the max requests supported by the rate limiter middleware.
	// Returning 0 skips the limiter for the request; a negative value rejects every request.
	//
	// Default: func(c fiber.Ctx) int {
	//   return cfg.Max
	// }
	MaxFunc func(c fiber.Ctx) int

	// A function to dynamically calculate the expiration time for rate limiter entries.
	// Window accounting is whole-second, so a positive value below one second is floored to
	// one second. A zero or negative value falls back to the configured Expiration.
	//
	// A key's window keeps the length given by the request that opened it.
	//
	// Default: A function that returns the static `Expiration` value from the config.
	ExpirationFunc func(c fiber.Ctx) time.Duration

	// clock overrides the timestamp source used for window accounting. It is
	// unexported so it never becomes part of the public API and exists solely to
	// make time-dependent tests deterministic. When nil, the cached
	// utils.Timestamp() is used on the hot path.
	clock func() time.Time

	// KeyGenerator allows you to generate custom keys, by default c.IP() is used, and the
	// /64 network of an IPv6 address: one customer can send from every address of it, so
	// a key per address would not limit them. An IPv4-mapped address, or one behind the
	// NAT64 prefix 64:ff9b::/96, is keyed by the IPv4 address it holds. Return c.IP() from
	// a KeyGenerator of your own to limit every IPv6 address by itself.
	//
	// Behind a reverse proxy, c.IP() only identifies a client when TrustProxy,
	// TrustProxyConfig and ProxyHeader are configured, plus EnableIPValidation when
	// the header is a chain the proxy appends to (X-Forwarded-For); otherwise it is
	// the proxy's address or the raw, client-influenced forwarded header.
	//
	// Default: the network of c.IP(), as above
	KeyGenerator func(fiber.Ctx) string

	// LimitReached is called when a request hits the limit, with the status already set to 429
	//
	// Default: func(c fiber.Ctx) error {
	//   return c.SendStatus(fiber.StatusTooManyRequests)
	// }
	LimitReached fiber.Handler

	// Max number of recent connections during `Expiration` seconds before sending a 429 response
	//
	// Default: 5
	Max int

	// Expiration is the time on how long to keep records of requests in memory
	//
	// Default: 1 * time.Minute
	Expiration time.Duration

	// RequireClientIP refuses a request whose default key, c.IP(), is not one IP address, with
	// ErrNoClientIP (403 Forbidden) and before it is counted. That key is the raw ProxyHeader when
	// TrustProxy and ProxyHeader are set without EnableIPValidation: a chain such as X-Forwarded-For,
	// which a client can vary to get a new bucket with every request, or nothing at all when the
	// trusted proxy sent no header. A c.IP() that names no address is refused under any settings,
	// as for a peer that has no address or a malformed one, or a peer on a Unix socket, for which
	// c.IP() is 0.0.0.0 unless a trusted proxy names the client, and a c.IP() that falls back to a trusted proxy
	// because the ProxyHeader names the client in a way that is not an IP address, such as with a port, as
	// ipfilter refuses it. What a custom context's IP() returns
	// is checked as well. A key from a KeyGenerator of your own is never checked.
	//
	// Default: false
	RequireClientIP bool

	// When set to true, requests with StatusCode >= 400 won't be counted once they have ended. Until then they are, so
	// within a window Max also limits how many of them a client can run at once.
	// A handler error that is not a *fiber.Error counts as a 500 unless it set an error status. So does a panic.
	// A refusal counts by the status LimitReached answers with, except that a 429 never counts
	// when either Skip option is set.
	//
	// Default: false
	SkipFailedRequests bool

	// When set to true, requests with StatusCode < 400 won't be counted once they have ended. Until then they are, so
	// within a window Max also limits how many of them a client can run at once.
	// A handler error that is not a *fiber.Error counts as a 500 unless it set an error status. So does a panic.
	// A refusal counts by the status LimitReached answers with, except that a 429 never counts
	// when either Skip option is set.
	//
	// Default: false
	SkipSuccessfulRequests bool

	// When set to true, the middleware will not include the rate limit headers (X-RateLimit-* and Retry-After) in the response.
	//
	// Default: false
	DisableHeaders bool

	// DisableValueRedaction turns off masking limiter keys in logs and error messages when set to true.
	// A key longer than 192 bytes is shown as its SHA-256 digest.
	//
	// Default: false
	DisableValueRedaction bool

	// customLimitReached is true when LimitReached is not the built-in one, so the refusal may not answer 429.
	customLimitReached bool

	// defaultKey is true when KeyGenerator is the built-in one, so the key is the networkKey of c.IP().
	defaultKey bool
}

// defaultLimitReached is the built-in LimitReached: it answers 429.
func defaultLimitReached(c fiber.Ctx) error {
	return c.SendStatus(fiber.StatusTooManyRequests)
}

// defaultKeyGenerator is the built-in KeyGenerator: it keys a request by the network of c.IP().
func defaultKeyGenerator(c fiber.Ctx) string {
	return networkKey(c.IP())
}

// networkKey returns the key of the client that ip, a c.IP(), names: the /64 of an IPv6 address, and any other ip as
// it is. A /64 is the least an IPv6 customer is given, and they send from any address of it, so a key per address
// would hand them a new bucket whenever they ask for one. An address that stands for an IPv4 client is keyed as that
// client: the /64 of the IPv4-mapped addresses, as that of the NAT64 prefix, holds all of IPv4, so every client would
// share its bucket.
func networkKey(ip string) string {
	if strings.IndexByte(ip, ':') < 0 {
		return ip
	}
	addr, ok := utils.ParseIPv6(ip)
	if !ok {
		return ip
	}
	if addr.Is4In6() || nat64Prefix.Contains(addr) {
		octets := addr.As16()
		return netip.AddrFrom4([4]byte(octets[12:])).String()
	}
	return netip.PrefixFrom(addr, clientNetworkBits).Masked().String()
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Max:        defaultLimiterMax,
	Expiration: 1 * time.Minute,
	// Note: MaxFunc and ExpirationFunc are intentionally nil here so that configDefault()
	// can create closures over the configured Max and Expiration values.
	KeyGenerator:           defaultKeyGenerator,
	LimitReached:           defaultLimitReached,
	SkipFailedRequests:     false,
	SkipSuccessfulRequests: false,
	DisableHeaders:         false,
	DisableValueRedaction:  false,
	RequireClientIP:        false,
	LimiterMiddleware:      FixedWindow{},
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Use default config if nothing provided
	var cfg Config
	if len(config) < 1 {
		cfg = ConfigDefault
	} else {
		cfg = config[0]
	}

	// Set default values
	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}
	if cfg.Max <= 0 {
		cfg.Max = ConfigDefault.Max
	}
	if cfg.Expiration <= 0 {
		cfg.Expiration = ConfigDefault.Expiration
	}
	if cfg.KeyGenerator == nil {
		cfg.KeyGenerator = ConfigDefault.KeyGenerator
	}
	cfg.defaultKey = reflect.ValueOf(cfg.KeyGenerator).Pointer() == reflect.ValueOf(defaultKeyGenerator).Pointer()
	if cfg.LimitReached == nil {
		cfg.LimitReached = ConfigDefault.LimitReached
	}
	cfg.customLimitReached = reflect.ValueOf(cfg.LimitReached).Pointer() != reflect.ValueOf(defaultLimitReached).Pointer()
	if cfg.LimiterMiddleware == nil {
		cfg.LimiterMiddleware = ConfigDefault.LimiterMiddleware
	}
	if cfg.MaxFunc == nil {
		cfg.MaxFunc = func(_ fiber.Ctx) int {
			return cfg.Max
		}
	}
	if cfg.ExpirationFunc == nil {
		cfg.ExpirationFunc = func(_ fiber.Ctx) time.Duration {
			return cfg.Expiration
		}
	}
	return cfg
}

// windowSeconds turns a per-request expiration into the whole-second window used
// for accounting. A zero or negative value falls back to configured, the
// Expiration the limiter was set up with. A positive sub-second value floors
// to 1s instead of truncating to a 0-second window (NaN rate in sliding, no
// limiting at all in fixed).
func windowSeconds(d, configured time.Duration) uint64 {
	if d <= 0 {
		d = configured
	}
	if d <= 0 {
		// A Config that did not go through configDefault carries no Expiration.
		d = ConfigDefault.Expiration
	}
	if sec := uint64(d.Seconds()); sec > 0 {
		return sec
	}
	return 1
}

// currentSecond returns the current Unix time in whole seconds used for window
// accounting. Production reads the cached utils.Timestamp() (refreshed by a 1s
// ticker) to keep the hot path allocation- and syscall-free; tests can inject a
// deterministic clock via the unexported clock field.
func (cfg *Config) currentSecond() uint64 {
	if cfg.clock != nil {
		// Guard against pre-epoch (negative) timestamps so the int64 -> uint64
		// conversion never wraps to a huge value and corrupts window math.
		sec := cfg.clock().Unix()
		if sec < 0 {
			return 0
		}
		return uint64(sec)
	}
	return uint64(utils.Timestamp())
}

// now is the clock for sub-second deadlines: the injected test clock, or time.Now.
func (cfg *Config) now() time.Time {
	if cfg.clock != nil {
		return cfg.clock()
	}
	return time.Now()
}

func secondsToDuration(seconds uint64) (time.Duration, bool) {
	const maxSeconds = math.MaxInt64 / int64(time.Second)

	if seconds > uint64(maxSeconds) {
		return time.Duration(math.MaxInt64), false
	}

	return time.Duration(seconds) * time.Second, true
}

func ttlDuration(resetSec, windowSec uint64) time.Duration {
	resetDuration, ok := secondsToDuration(resetSec)
	if !ok {
		return time.Duration(math.MaxInt64)
	}

	windowDuration, ok := secondsToDuration(windowSec)
	if !ok {
		return time.Duration(math.MaxInt64)
	}

	if resetDuration > time.Duration(math.MaxInt64)-windowDuration {
		return time.Duration(math.MaxInt64)
	}

	return resetDuration + windowDuration
}
