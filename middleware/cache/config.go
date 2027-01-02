package cache

import (
	"slices"
	"sort"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// Config defines the config for middleware.
type Config struct {
	// Storage is used to store the state of the middleware. Its errors are logged and the handler answers the
	// request instead, except that a lookup or a body read that fails once the request's context has ended
	// returns the error.
	//
	// Default: an in-memory store for this process only
	Storage fiber.Storage

	// Next defines a function to skip this middleware when returned true. It is asked before the lookup and
	// again before storing; one that decides by the response or route must return false the first time.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// CacheInvalidator defines a function to invalidate the cache when returned true
	//
	// Optional. Default: nil
	CacheInvalidator func(fiber.Ctx) bool

	// KeyGenerator allows you to generate custom keys.
	//
	// When nil, the middleware uses a structured key based on:
	//   - Request scheme and host, as c.Scheme() and c.Host() report them
	//     (bounded; two hosts never share an entry)
	//   - Request path (bounded to 192 bytes, hashed if longer)
	//   - Query string as sent (bounded, hashed if longer)
	//   - Rest of the request target as sent, such as a fragment (bounded)
	//   - Selected request headers (from KeyHeaders)
	//   - Selected cookies (from KeyCookies, their values hashed)
	//
	// The resulting cache key is always partitioned by request method internally.
	// A custom key is stored with '\', '|' and ':' escaped as \\, \p and \c.
	//
	// Default: nil
	KeyGenerator func(fiber.Ctx) string

	// ExpirationGenerator allows you to generate a custom expiration per request.
	// If nil, the Expiration value is used.
	//
	// Default: nil
	ExpirationGenerator func(fiber.Ctx, *Config) time.Duration

	// clock overrides the time source used for freshness decisions. It is
	// unexported so it never becomes part of the public API and exists solely to
	// make time-dependent tests deterministic. When nil, time.Now is used.
	clock func() time.Time

	accounting func(storedBytes uint, heapLen int)

	purges *purgeTable

	// CacheHeader header on response header, indicate cache status, with the following possible return value
	//
	// hit, miss, unreachable
	//
	// Optional. Default: X-Cache
	CacheHeader string

	// KeyHeaders is the set of request headers that can change the selected representation and
	// therefore should partition cache entries. Set this to an empty slice to disable
	// header-based partitioning.
	//
	// Header names are normalized to lowercase for case-insensitive matching.
	//
	// Optional. Default: []string{"Accept", "Accept-Encoding", "Accept-Language"}
	KeyHeaders []string

	// KeyCookies is an explicit allow-list of request cookies that should partition cache entries.
	// Cookies are excluded by default to avoid accidental per-user cache fragmentation, so a
	// response built from a cookie that is not named here is served to every client whose
	// request matches the key, unless it is sent with Cache-Control: private or no-store, or with
	// Vary: Cookie while DisableVaryHeaders is false.
	//
	// Values are hashed in the key, every occurrence of a name in any letter case.
	// A missing and an empty cookie share a key.
	//
	// Optional. Default: nil
	KeyCookies []string

	// KeyCredentialHeaders names request headers that carry a client's credential, such as a
	// token in a header of your own. They partition entries like KeyHeaders, with hashed values;
	// hits on them are private and not served stale (see AllowStaleCredentialResponses), and a
	// refusal (401, 403 or 407) ends the entry and the credential's other variants.
	//
	// Authorization, and Cookie, Proxy-Authorization, X-API-Key, X-Auth-Token and X-Access-Token
	// when KeyHeaders names them, always count. A custom KeyGenerator's key is opaque: name every
	// credential header it holds. They take no part in the key then, but a hit for a request that
	// sends one is still private and not served stale.
	//
	// Optional. Default: nil
	KeyCredentialHeaders []string

	// Methods specifies which HTTP methods are eligible for caching.
	// Requests with other methods bypass the cache, though an unsafe one that succeeds ends its path's entries,
	// and one that sends only-if-cached is answered 504 (RFC 9111 §5.2.1.7).
	// Method names are normalized to uppercase automatically.
	// Set to nil to use the default; set to an empty slice to disable caching for all methods, which passes
	// every request on, only-if-cached included.
	//
	// Default: []string{fiber.MethodGet, fiber.MethodHead}
	Methods []string

	// credentialKeyHeaders is the part of KeyHeaders that carries a credential.
	credentialKeyHeaders []string

	// refusalRecordLimit overrides the limit in tests; zero derives it from MaxBytes.
	refusalRecordLimit int

	// Expiration is the time that a cached response will live
	//
	// Optional. Default: 5 * time.Minute
	Expiration time.Duration

	// Max number of bytes simultaneously stored in cache, counting each entry's body, key and stored
	// headers. When limit is reached, expired entries are deleted first, then those due soonest, to make room.
	// The number of entries is limited along with it, to MaxBytes/256 but no fewer than 1024,
	// since an entry also takes memory for bookkeeping that is not counted.
	// 0 means the default; set DisableMaxBytes to store without a limit.
	//
	// Optional. Default: 1 * 1024 * 1024
	MaxBytes uint

	// keyHeadersNameCredential: KeyHeaders names a credential header, so every entry is one client's,
	// whatever the KeyGenerator.
	keyHeadersNameCredential bool

	// DisableMaxBytes removes the MaxBytes limit; set it only where something else bounds the cache.
	//
	// Optional. Default: false
	DisableMaxBytes bool

	// DisableQueryKeys disables query-string partitioning in cache keys.
	//
	// Optional. Default: false
	DisableQueryKeys bool

	// DisableVaryHeaders disables response Vary-based lookup partitioning.
	//
	// Optional. Default: false
	DisableVaryHeaders bool

	// DisableValueRedaction turns off masking cache keys in logs and error messages when set to true.
	//
	// Optional. Default: false
	DisableValueRedaction bool

	// DisableCacheControl disables client side caching if set to true.
	//
	// When false, a hit whose entry carries no Cache-Control of its own is sent
	// with "public, max-age=<remaining>", or "private, max-age=<remaining>" when
	// the entry holds one user's response: the response's Vary lists a credential
	// header, KeyCookies or KeyCredentialHeaders is set, or KeyHeaders names a
	// credential header (see KeyCredentialHeaders). So is the hit of a request that
	// carries a body, a QUERY's aside, as no Vary can name the body, and one that
	// middleware in front of this one set a cookie on.
	//
	// Optional. Default: false
	DisableCacheControl bool

	// AllowStaleCredentialResponses lets Cache-Control: max-stale reach an expired entry that
	// holds one client's response: one keyed or varied by a cookie or credential header, or
	// looked up with Authorization. By default it is not served stale, as the app may have
	// ended the credential by then. An invalidated entry is never served stale.
	//
	// Optional. Default: false
	AllowStaleCredentialResponses bool

	// StoreResponseHeaders allows you to store additional headers generated by
	// next middlewares and handlers. Ones that restrict the body, such as Content-Disposition, are always stored.
	// A header middleware before the cache wrote is left out unless something behind it changed it: that
	// middleware runs on a hit too.
	//
	// Default: false
	StoreResponseHeaders bool

	// usesDefaultKeyGenerator records that KeyGenerator above is the one this
	// package installed, which lets the handler build that key straight into the
	// buffer holding the rest of the cache key. Set only by configDefault, so a
	// KeyGenerator the user supplied is always called through the field.
	usesDefaultKeyGenerator bool
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Next:                          nil,
	Expiration:                    5 * time.Minute,
	CacheHeader:                   "X-Cache",
	DisableCacheControl:           false,
	AllowStaleCredentialResponses: false,
	CacheInvalidator:              nil,
	DisableValueRedaction:         false,
	KeyGenerator:                  nil,
	DisableQueryKeys:              false,
	KeyHeaders:                    []string{fiber.HeaderAccept, fiber.HeaderAcceptEncoding, fiber.HeaderAcceptLanguage},
	KeyCookies:                    nil,
	KeyCredentialHeaders:          nil,
	Methods:                       []string{fiber.MethodGet, fiber.MethodHead},
	DisableVaryHeaders:            false,
	ExpirationGenerator:           nil,
	StoreResponseHeaders:          false,
	Storage:                       nil,
	MaxBytes:                      1 * 1024 * 1024,
	DisableMaxBytes:               false,
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		cfg := ConfigDefault
		cfg.normalizeMaxBytes()
		cfg.normalizeKeys()
		if cfg.KeyGenerator == nil {
			cfg.usesDefaultKeyGenerator = true
			cfg.KeyGenerator = func(c fiber.Ctx) string {
				return defaultKeyGenerator(c, &cfg)
			}
		}
		return cfg
	}

	// Override default config
	cfg := config[0]

	// Set default values
	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}
	if int(cfg.Expiration.Seconds()) == 0 {
		cfg.Expiration = ConfigDefault.Expiration
	}
	if cfg.CacheHeader == "" {
		cfg.CacheHeader = ConfigDefault.CacheHeader
	}
	cfg.normalizeMaxBytes()
	cfg.normalizeKeys()
	// nil = use default methods; explicit empty slice = cache no methods
	if cfg.Methods == nil {
		cfg.Methods = ConfigDefault.Methods
	} else {
		// Match a method as the router registers it: as written when RequestMethods
		// lists it (a custom "Purge"), otherwise in uppercase ("get" is GET).
		// Copy first to avoid mutating the caller's slice.
		normalized := make([]string, 0, 2*len(cfg.Methods))
		for _, m := range cfg.Methods {
			normalized = append(normalized, m)
			if upper := utilsstrings.ToUpper(m); upper != m {
				normalized = append(normalized, upper)
			}
		}
		cfg.Methods = normalized
	}
	if cfg.KeyGenerator == nil {
		cfg.usesDefaultKeyGenerator = true
		cfg.KeyGenerator = func(c fiber.Ctx) string {
			return defaultKeyGenerator(c, &cfg)
		}
	} else {
		// A Config the caller built may carry the flag from a copy of one this
		// package filled in, while naming a generator of its own.
		cfg.usesDefaultKeyGenerator = false
	}
	return cfg
}

// normalizeMaxBytes gives a zero MaxBytes the default limit; from then on zero means DisableMaxBytes.
func (cfg *Config) normalizeMaxBytes() {
	switch {
	case cfg.DisableMaxBytes:
		cfg.MaxBytes = 0
	case cfg.MaxBytes == 0:
		cfg.MaxBytes = ConfigDefault.MaxBytes
	}
}

// normalizeKeys normalizes the key's dimensions and works out which headers carry a credential.
func (cfg *Config) normalizeKeys() {
	cfg.KeyCredentialHeaders = normalizeHeaderDimensions(cfg.KeyCredentialHeaders, nil)
	named := normalizeHeaderDimensions(cfg.KeyHeaders, ConfigDefault.KeyHeaders)
	cfg.keyHeadersNameCredential = len(cfg.appendCredentials(nil, named)) > 0
	cfg.KeyHeaders = normalizeHeaderDimensions(slices.Concat(named, cfg.KeyCredentialHeaders), nil)
	cfg.credentialKeyHeaders = cfg.appendCredentials(nil, cfg.KeyHeaders)
	cfg.KeyCookies = normalizeCookieDimensions(cfg.KeyCookies, nil)
}

// now returns the current time used for freshness decisions. Production uses
// time.Now; tests can inject a deterministic clock via the unexported clock
// field.
func (cfg *Config) now() time.Time {
	if cfg.clock != nil {
		return cfg.clock()
	}
	return time.Now()
}

func normalizeHeaderDimensions(values, defaults []string) []string {
	return normalizeKeyDimensions(values, defaults, utilsstrings.ToLower)
}

func normalizeCookieDimensions(values, defaults []string) []string {
	return normalizeKeyDimensions(values, defaults, nil)
}

func normalizeKeyDimensions(values, defaults []string, normalize func(string) string) []string {
	if values == nil {
		if len(defaults) == 0 {
			return nil
		}
		values = defaults
	}

	if len(values) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := utils.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		normalized := trimmed
		if normalize != nil {
			normalized = normalize(trimmed)
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}

	sort.Strings(out)
	return out
}
