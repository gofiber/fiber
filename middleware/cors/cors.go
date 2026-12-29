package cors

import (
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3/internal/redact"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	originpkg "github.com/gofiber/fiber/v3/internal/origin"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// corsSchemes is the scheme policy for Access-Control-Allow-Origin: any
// scheme, since the browser is the party enforcing the check and CORS is
// used beyond http(s).
const corsSchemes = originpkg.AnyScheme

// headerLists holds the comma-joined forms of the list-valued CORS response
// headers. Their sources are fixed when New returns, so each is built once
// there instead of being re-joined on every request that emits it.
type headerLists struct {
	allowMethods  string
	allowHeaders  string
	exposeHeaders string

	// Whether each list was configured at all, which is not the same question
	// as whether its joined form is empty: AllowHeaders: []string{""} is a
	// configured list that joins to "". For Access-Control-Allow-Headers the
	// difference decides the response — an empty value authorizes no headers,
	// while an absent list falls back to echoing whatever the request asked
	// for in Access-Control-Request-Headers.
	hasAllowMethods  bool
	hasAllowHeaders  bool
	hasExposeHeaders bool
}

// Vary takes its field names variadically, and a fresh "..." argument list is
// a slice the compiler has to heap-allocate: Vary's result reaches the header
// store, so escape analysis marks the elements as leaking even though fasthttp
// copies the bytes. Passing a package-level slice with "..." hands the callee
// the existing backing array instead, which removed the only allocation on the
// simple-request path and three of the four on preflight. They are only ever
// passed through vary below, which keeps the shared arrays away from a Ctx
// that might write to them.
var (
	varyOrigin           = []string{fiber.HeaderOrigin}
	varyOptions          = []string{fiber.HeaderOrigin, fiber.HeaderAccessControlRequestMethod}
	varyPreflight        = []string{fiber.HeaderAccessControlRequestMethod, fiber.HeaderAccessControlRequestHeaders, fiber.HeaderOrigin}
	varyPreflightPrivate = []string{
		fiber.HeaderAccessControlRequestMethod,
		fiber.HeaderAccessControlRequestHeaders,
		fiber.HeaderAccessControlRequestPrivateNetwork,
		fiber.HeaderOrigin,
	}
)

// vary adds fields to the Vary response header.
//
// The lists above are shared by every request this middleware serves, so they
// must not reach an implementation that could write to them: a custom Ctx is
// free to sort or otherwise rewrite its variadic argument, and doing that to a
// package-level array would corrupt the field names of later responses and
// race with the requests running alongside. DefaultCtx only reads what Vary is
// given, so it gets the shared slice; anything else gets a copy of its own.
func vary(c fiber.Ctx, fields []string) {
	if dc, ok := c.(*fiber.DefaultCtx); ok {
		dc.Vary(fields...)
		return
	}
	c.Vary(slices.Clone(fields)...)
}

// isOriginSerializedOrNull checks if the origin is a serialized origin or the literal "null".
// It returns two booleans: (isSerialized, isNull).
func isOriginSerializedOrNull(originHeaderRaw string) (isSerialized, isNull bool) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming serialization and null status results
	if originHeaderRaw == "null" {
		return false, true
	}

	// Normalize also accepts spellings of an origin that are not its serialization, such as one with
	// a trailing slash or a host outside ASCII. The value is echoed as sent, so only its case may differ,
	// and it must be ASCII: a host that IDNA rejects comes back from Normalize as it was.
	normalized, ok := originpkg.Normalize(originHeaderRaw, corsSchemes)
	return ok && utils.IsASCII(originHeaderRaw) && utils.EqualFold(normalized, originHeaderRaw), false
}

// tokenList returns list without its empty elements, which a sender must not generate (RFC 9110
// Section 5.6.1.1), and without those that are no token, which neither a field name nor a method can
// be. A list that has none of them, as every browser sends, is returned as is, without allocating.
func tokenList(list string) string {
	for start := 0; start <= len(list); {
		var element string
		element, start = headerlist.Next(list, start)
		if fieldname.IsToken(utils.UnsafeBytes(headerlist.TrimOWS(element))) {
			continue
		}

		var tokens []string
		for element := range headerlist.All(list) {
			if fieldname.IsToken(utils.UnsafeBytes(element)) {
				tokens = append(tokens, element)
			}
		}
		return strings.Join(tokens, ", ")
	}
	return list
}

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := ConfigDefault

	// Override config if provided
	if len(config) > 0 {
		cfg = config[0]

		// Set default values
		if len(cfg.AllowMethods) == 0 {
			cfg.AllowMethods = ConfigDefault.AllowMethods
		}
	}

	maskValue := redact.Masker(!cfg.DisableValueRedaction)

	// Warning logs if both AllowOrigins and AllowOriginsFunc are set
	if len(cfg.AllowOrigins) > 0 && cfg.AllowOriginsFunc != nil {
		log.Warn("[CORS] Both 'AllowOrigins' and 'AllowOriginsFunc' have been defined.")
	}

	// Validate and normalize static AllowOrigins. A bare "*" allows every
	// origin and ends the list: entries after it are never parsed, so they
	// cannot fail the configuration either.
	allowAllOrigins := len(cfg.AllowOrigins) == 0 && cfg.AllowOriginsFunc == nil
	configured := cfg.AllowOrigins
	if i := slices.Index(configured, "*"); i >= 0 {
		allowAllOrigins = true
		configured = configured[:i]
	}
	allowOrigins, invalidOrigin, ok := originpkg.ParseAllowList(configured, corsSchemes)
	if !ok {
		panic("[CORS] Invalid origin format in configuration: " + maskValue(utils.TrimSpace(invalidOrigin)))
	}

	// Validate CORS credentials configuration
	if cfg.AllowCredentials && allowAllOrigins {
		panic("[CORS] Configuration error: When 'AllowCredentials' is set to true, 'AllowOrigins' cannot contain a wildcard origin '*'. Please specify allowed origins explicitly or adjust 'AllowCredentials' setting.")
	}

	// Warn if allowAllOrigins is set to true and AllowOriginsFunc is defined
	if allowAllOrigins && cfg.AllowOriginsFunc != nil {
		log.Warn("[CORS] 'AllowOrigins' is set to allow all origins, 'AllowOriginsFunc' will not be used.")
	}

	// Convert int to string
	maxAge := strconv.Itoa(cfg.MaxAge)

	// The list-valued response headers are built from configuration that
	// cannot change once New returns, so they are joined here rather than on
	// every request. strings.Join was the only remaining allocation on the
	// preflight path.
	lists := headerLists{
		hasAllowMethods:  len(cfg.AllowMethods) > 0,
		hasAllowHeaders:  len(cfg.AllowHeaders) > 0,
		hasExposeHeaders: len(cfg.ExposeHeaders) > 0,
	}
	if lists.hasAllowMethods {
		lists.allowMethods = tokenList(strings.Join(cfg.AllowMethods, ", "))
	}
	if lists.hasAllowHeaders {
		lists.allowHeaders = tokenList(strings.Join(cfg.AllowHeaders, ", "))
	}
	if lists.hasExposeHeaders {
		lists.exposeHeaders = tokenList(strings.Join(cfg.ExposeHeaders, ", "))
	}

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Every request header here is read case-insensitively, as csrf already
		// does: Ctx.Get is byte-exact, so under DisableHeaderNormalizing the
		// lower-case names HTTP/2 sends read as absent and CORS never applied.
		// Origin, with the original case kept for the response.
		originHeaderRaw, _ := headerlookup.Value(c, fiber.HeaderOrigin)
		originHeader := utilsstrings.ToLower(originHeaderRaw)

		// If the request does not have Origin header, the request is outside the scope of CORS
		if originHeader == "" {
			// See https://fetch.spec.whatwg.org/#cors-protocol-and-http-caches
			// The wildcard headers are static, so they go on every response and need no
			// Vary. OPTIONS is the exception: with Origin it may be a preflight.
			if allowAllOrigins && c.Method() != fiber.MethodOptions {
				setSimpleHeaders(c, "*", &cfg, &lists)
			} else {
				vary(c, varyOrigin)
			}

			return c.Next()
		}

		// Only an OPTIONS request with Access-Control-Request-Method is a preflight.
		// An OPTIONS request without it is an actual CORS request, handled like a
		// simple one below. The header is read only for OPTIONS, so plain
		// cross-origin requests skip the lookup.
		isOptions := c.Method() == fiber.MethodOptions
		isPreflight := false
		if isOptions {
			requestMethod, ok := headerlookup.Value(c, fiber.HeaderAccessControlRequestMethod)
			if !ok {
				// Sent more than once, so the request is malformed: neither a
				// preflight nor a request whose response is shared.
				vary(c, varyOptions)
				return c.Next()
			}
			isPreflight = requestMethod != ""
		}

		// Set default allowOrigin to empty string
		allowOrigin := ""

		// Check allowed origins: all of them, or the exact AllowOrigins entries
		// and then the subdomain wildcards
		if allowAllOrigins {
			allowOrigin = "*"
		} else if allowOrigins.Contains(originHeader) {
			allowOrigin = originHeaderRaw
		}

		// Run AllowOriginsFunc if the logic for
		// handling the value in 'AllowOrigins' does
		// not result in allowOrigin being set.
		if allowOrigin == "" && cfg.AllowOriginsFunc != nil && cfg.AllowOriginsFunc(originHeaderRaw) {
			originIsSerialized, originIsNull := isOriginSerializedOrNull(originHeaderRaw)
			if originIsSerialized || originIsNull {
				allowOrigin = originHeaderRaw
			}
		}

		// Simple request
		// Omit allowMethods and allowHeaders, only used for pre-flight requests
		if !isPreflight {
			// See https://fetch.spec.whatwg.org/#cors-protocol-and-http-caches
			// An OPTIONS without Origin gets no wildcard, and one with
			// Access-Control-Request-Method gets the preflight answer.
			if isOptions {
				vary(c, varyOptions)
			} else if !allowAllOrigins {
				vary(c, varyOrigin)
			}
			// An OPTIONS request from a disallowed origin keeps getting no
			// CORS headers at all, as before it was recognized as a CORS request.
			if !isOptions || allowOrigin != "" {
				setSimpleHeaders(c, allowOrigin, &cfg, &lists)
			}
			return c.Next()
		}

		// Pre-flight request

		// Response to OPTIONS request should not be cached but,
		// some caching can be configured to cache such responses.
		// To avoid poisoning the cache, we include the Vary header
		// of preflight responses, set in a single variadic Vary call
		// per branch since every Vary call scans all response headers.
		if cfg.AllowPrivateNetwork {
			// Include Access-Control-Request-Private-Network in Vary whenever the
			// feature is on, since a cached preflight without the allow header must
			// not be reused for a private-network request (RFC 9110 Section 12.5.5).
			vary(c, varyPreflightPrivate)
			// Read only when the feature is on: with the default config the
			// header's value is discarded, so the lookup would be pure cost.
			privateNetwork, _ := headerlookup.Value(c, fiber.HeaderAccessControlRequestPrivateNetwork)
			if privateNetwork == "true" {
				c.Set(fiber.HeaderAccessControlAllowPrivateNetwork, "true")
			}
		} else {
			vary(c, varyPreflight)
		}

		setPreflightHeaders(c, allowOrigin, maxAge, &cfg, &lists)

		// Set Preflight headers
		if lists.hasAllowMethods {
			c.Set(fiber.HeaderAccessControlAllowMethods, lists.allowMethods)
		}
		if lists.hasAllowHeaders {
			c.Set(fiber.HeaderAccessControlAllowHeaders, lists.allowHeaders)
		} else {
			// Combined, not Value: this one is a list field, so a peer may
			// legally split it over two lines and both name headers to allow.
			h := tokenList(headerlookup.Combined(c, fiber.HeaderAccessControlRequestHeaders))
			if h != "" {
				c.Set(fiber.HeaderAccessControlAllowHeaders, h)
			}
		}

		// Send 204 No Content
		return c.SendStatus(fiber.StatusNoContent)
	}
}

// Function to set Simple CORS headers
func setSimpleHeaders(c fiber.Ctx, allowOrigin string, cfg *Config, lists *headerLists) {
	if cfg == nil {
		return
	}

	if cfg.AllowCredentials {
		// When AllowCredentials is true, set the Access-Control-Allow-Origin to the specific origin instead of '*'
		if allowOrigin == "*" {
			c.Set(fiber.HeaderAccessControlAllowOrigin, allowOrigin)
			log.Warn("[CORS] 'AllowCredentials' is true, but 'AllowOrigins' cannot be set to '*'.")
		} else if allowOrigin != "" {
			c.Set(fiber.HeaderAccessControlAllowOrigin, allowOrigin)
			c.Set(fiber.HeaderAccessControlAllowCredentials, "true")
		}
	} else if allowOrigin != "" {
		// For non-credential requests, it's safe to set to '*' or specific origins
		c.Set(fiber.HeaderAccessControlAllowOrigin, allowOrigin)
	}

	// Set Expose-Headers if not empty. lists is nil-tolerant for the same
	// reason cfg is: the helper is called directly by tests.
	if lists != nil && lists.hasExposeHeaders {
		c.Set(fiber.HeaderAccessControlExposeHeaders, lists.exposeHeaders)
	}
}

// Function to set Preflight CORS headers
func setPreflightHeaders(c fiber.Ctx, allowOrigin, maxAge string, cfg *Config, lists *headerLists) {
	setSimpleHeaders(c, allowOrigin, cfg, lists)

	// Set MaxAge if set
	if cfg != nil && cfg.MaxAge > 0 {
		c.Set(fiber.HeaderAccessControlMaxAge, maxAge)
	} else if cfg != nil && cfg.MaxAge < 0 {
		c.Set(fiber.HeaderAccessControlMaxAge, "0")
	}
}
