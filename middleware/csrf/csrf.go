package csrf

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	internalcookie "github.com/gofiber/fiber/v3/internal/cookie"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	originpkg "github.com/gofiber/fiber/v3/internal/origin"
	"github.com/gofiber/fiber/v3/internal/redact"
	"github.com/gofiber/fiber/v3/internal/schemehost"
	"github.com/gofiber/fiber/v3/middleware/logger"
)

// varyCookie is hoisted so the "..." argument list is not a slice the compiler
// has to heap-allocate on every response; see the note on cors.varyOrigin.
// Because it is shared by every response, it only ever reaches Vary through
// vary below.
var varyCookie = []string{fiber.HeaderCookie}

// vary adds fields to the Vary response header. varyCookie is package-level so
// the call does not allocate, which also means a custom Ctx that rewrote its
// variadic argument in place would corrupt it for every later response and
// race with the requests running alongside. DefaultCtx only reads what Vary is
// given, so it gets the shared slice; anything else gets a copy of its own.
func vary(c fiber.Ctx, fields []string) {
	if dc, ok := c.(*fiber.DefaultCtx); ok {
		dc.Vary(fields...)
		return
	}
	c.Vary(slices.Clone(fields)...)
}

// csrfSchemes is the scheme policy for CSRF: only http and https, since a
// non-web scheme has no business authorizing a state-changing request.
const csrfSchemes = originpkg.WebSchemesOnly

var (
	ErrTokenNotFound    = errors.New("csrf: token not found")
	ErrTokenInvalid     = errors.New("csrf: token invalid")
	ErrFetchSiteInvalid = errors.New("csrf: sec-fetch-site header invalid")
	ErrRefererNotFound  = errors.New("csrf: referer header missing")
	ErrRefererInvalid   = errors.New("csrf: referer header invalid")
	ErrRefererNoMatch   = errors.New("csrf: referer does not match host or trusted origins")
	ErrOriginInvalid    = errors.New("csrf: origin header invalid")
	ErrOriginNoMatch    = errors.New("csrf: origin does not match host or trusted origins")
	errOriginNotFound   = errors.New("origin not supplied or is null") // internal error, will not be returned to the user
	dummyValue          = []byte{'+'}                                  // dummyValue is a placeholder value stored in token storage. The actual token validation relies on the key, not this value.

)

var registerLogContextTagsOnce sync.Once

// Handler for CSRF middleware
type Handler struct {
	sessionManager *sessionManager
	storageManager *storageManager
	config         Config
}

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

// The keys for the values in context
const (
	tokenKey contextKey = iota
	handlerKey
)

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	registerLogContextTagsOnce.Do(registerLogContextTags)

	// Set default config
	cfg := configDefault(config...)

	// c.Cookie sends a mode it does not know as Lax, which may be weaker than what was meant.
	if _, valid := internalcookie.ParseSameSite(cfg.CookieSameSite); !valid {
		panic("CSRF: CookieSameSite must be one of Disabled, Lax, Strict, or None")
	}

	redactKeys := !cfg.DisableValueRedaction

	maskValue := redact.Masker(redactKeys)

	// Create manager to simplify storage operations ( see *_manager.go )
	var sessionManager *sessionManager
	var storageManager *storageManager
	if cfg.Session != nil {
		if cfg.Session.Codec != nil {
			// The token is kept under a key that is not a string, which a store with a
			// Codec cannot hold: every request that sets one would fail.
			panic("CSRF: Session is a store with a Codec, which keeps its values under string keys; " +
				"use a session store without a Codec, or Storage")
		}
		sessionManager = newSessionManager(cfg.Session)
	} else {
		storageManager = newStorageManager(cfg.Storage, redactKeys)
	}

	var singleUse *singleUse
	if cfg.SingleUseToken {
		singleUse = newSingleUse()
	}

	trusted := parseTrustedOrigins(cfg.TrustedOrigins, maskValue)

	// Create the handler outside of the returned function
	handler := &Handler{
		config:         cfg,
		sessionManager: sessionManager,
		storageManager: storageManager,
	}

	// Return new handler
	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Store the CSRF handler in the context
		fiber.StoreInContext(c, handlerKey, handler)

		var token string
		consumedToken := false

		// Action depends on the HTTP method
		switch c.Method() {
		case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions, fiber.MethodTrace, fiber.MethodQuery:
			cookieToken := c.Cookies(cfg.CookieName)

			if cookieToken != "" {
				raw, err := getRawFromStorage(c, cookieToken, &cfg, sessionManager, storageManager)
				if err != nil {
					return cfg.ErrorHandler(c, err)
				}

				if raw != nil {
					token = cookieToken // Token is valid, safe to set it
				}
			}
		default:
			// Assume that anything not defined as 'safe' by RFC7231 needs protection

			// Reject a Sec-Fetch-Site the browser would never have sent. It does not
			// decide cross-site on its own — only originMatchesHost knows which
			// origins are trusted.
			if err := validateSecFetchSite(c); err != nil {
				return cfg.ErrorHandler(c, err)
			}

			// Enforce an origin check for unsafe requests.
			err := originMatchesHost(c, trusted)

			// If there's no origin, enforce a referer check for HTTPS connections.
			if errors.Is(err, errOriginNotFound) {
				if c.Scheme() == schemeHTTPS {
					err = refererMatchesHost(c, trusted)
				} else {
					// If it's not HTTPS, clear the error to allow the request to proceed.
					err = nil
				}
			}

			// If there's an error (either from origin check or referer check), handle it.
			if err != nil {
				return cfg.ErrorHandler(c, err)
			}

			// Extract token from client request i.e. header, query, param, form
			extractedToken, err := cfg.Extractor.Extract(c)
			if err != nil {
				if errors.Is(err, extractors.ErrNotFound) {
					return cfg.ErrorHandler(c, ErrTokenNotFound)
				}
				// If there's an error during extraction (other than not found), handle it.
				return cfg.ErrorHandler(c, err)
			}

			if extractedToken == "" {
				return cfg.ErrorHandler(c, ErrTokenNotFound)
			}

			// Double Submit Cookie validation: ensure the extracted token matches the cookie value
			// This prevents CSRF attacks by requiring attackers to know both the cookie AND submit
			// the same token through a different channel (header, form, etc.)
			// WARNING: If using a custom extractor that reads from the same cookie, this provides no protection
			if !compareStrings(extractedToken, c.Cookies(cfg.CookieName)) {
				return cfg.ErrorHandler(c, ErrTokenInvalid)
			}

			var valid bool
			if cfg.SingleUseToken {
				used, err := singleUse.take(c, extractedToken, &cfg, sessionManager, storageManager)
				if err != nil {
					return cfg.ErrorHandler(c, err)
				}
				if valid = used != ""; valid {
					consumedToken = true
					defer singleUse.done(used)
				}
			} else {
				raw, err := getRawFromStorage(c, extractedToken, &cfg, sessionManager, storageManager)
				if err != nil {
					return cfg.ErrorHandler(c, err)
				}
				if valid = raw != nil; valid {
					token = extractedToken // Token is valid, safe to set it
				}
			}

			if !valid {
				// If token is not in storage, expire the cookie
				expireCSRFCookie(c, &cfg)
				// and return an error
				return cfg.ErrorHandler(c, ErrTokenNotFound)
			}
		}

		// A token the session keeps is handed out again: a new one would make a reader of the session its writer.
		if token == "" && cfg.Session != nil {
			token = sessionManager.keptKey(c, dummyValue, cfg.IdleTimeout)
		}
		// Generate CSRF token if not exist
		if token == "" {
			// And generate a new token
			token = cfg.KeyGenerator()
		}

		// A new token would make a request that leaves the token of the session as it is a writer of the session.
		replaceable := cfg.SingleUseToken && (cfg.Session == nil || sessionManager.keptKey(c, dummyValue, cfg.IdleTimeout) != token)

		// Create or extend the token in the storage
		var (
			expires time.Time
			err     error
		)
		if consumedToken {
			expires, err = createOrExtendTokenInStorageDetached(c, token, &cfg, sessionManager, storageManager)
		} else {
			expires, err = createOrExtendTokenInStorage(c, token, &cfg, sessionManager, storageManager)
		}
		if err != nil {
			return cfg.ErrorHandler(c, err)
		}
		if replaceable && singleUse.takenMeanwhile(token) {
			// A session holds one token, which the new one replaces.
			if cfg.Session == nil {
				if err = deleteTokenFromStorage(c, token, &cfg, sessionManager, storageManager); err != nil {
					return cfg.ErrorHandler(c, err)
				}
			}
			token = cfg.KeyGenerator()
			if expires, err = createOrExtendTokenInStorage(c, token, &cfg, sessionManager, storageManager); err != nil {
				return cfg.ErrorHandler(c, err)
			}
		}

		// Update the CSRF cookie
		setCSRFCookie(c, &cfg, token, expires)

		// Tell the browser that a new header value is generated
		vary(c, varyCookie)

		// Store the token in the context
		fiber.StoreInContext(c, tokenKey, token)

		// A single-use replacement write may finish after the request context ended;
		// keep the replacement but do not run the handler after the deadline. Other
		// requests only fail when the storage itself reports the context error.
		if consumedToken {
			if err := c.Context().Err(); err != nil {
				return cfg.ErrorHandler(c, err)
			}
		}

		// Continue stack
		return c.Next()
	}, &handlerinfo.Info{Sources: handlerinfo.SourcesOf(cfg.Extractor), Cookie: cfg.CookieName})
}

func registerLogContextTags() {
	logger.RegisterContextTag("csrf-token", func(ctx any) string {
		// redact.Prefix matches the masking shape used by keyauth and session
		// (4-byte clear prefix + "****"), so log consumers see a uniform
		// redaction format across the framework's security-sensitive tags.
		return redact.Prefix(TokenFromContext(ctx))
	})
}

// TokenFromContext returns the token found in the context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
// It returns an empty string if the token does not exist.
func TokenFromContext(ctx any) string {
	if token, ok := fiber.ValueFromContext[string](ctx, tokenKey); ok {
		return token
	}

	return ""
}

// HandlerFromContext returns the Handler found in the context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
// It returns nil if the handler does not exist.
func HandlerFromContext(ctx any) *Handler {
	if handler, ok := fiber.ValueFromContext[*Handler](ctx, handlerKey); ok {
		return handler
	}

	return nil
}

// requestContext carries the cancellation and deadline of c.Context() and the
// values of c, so a storage sees the same Fiber locals at lookup and write time.
type requestContext struct {
	context.Context //nolint:containedctx // wraps the request context to expose Fiber values to storage
	c               fiber.Ctx
}

func (r requestContext) Value(key any) any {
	// The context package finds its own canceler under a *int key, also from
	// another goroutine, when c must not be read.
	if _, ok := key.(*int); ok {
		if v, ok := r.Context.Value(key).(context.Context); ok {
			return v
		}
	}
	if v := r.c.Value(key); v != nil {
		return v
	}
	return r.Context.Value(key)
}

// storageContext returns the context storage calls use. Locals stay available
// while the request deadline and cancellation still reach the storage driver.
func storageContext(c fiber.Ctx) context.Context {
	return requestContext{Context: c.Context(), c: c}
}

// getRawFromStorage returns the raw value from the storage for the given token
// returns nil if the token does not exist, is expired or is invalid
func getRawFromStorage(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) ([]byte, error) {
	var raw []byte
	var err error
	if cfg.Session != nil {
		raw, err = sessionManager.getRaw(c, token, dummyValue)
	} else {
		raw, err = storageManager.getRaw(storageContext(c), token)
	}
	if err != nil {
		return nil, fmt.Errorf("csrf: failed to fetch token from storage: %w", err)
	}
	return raw, nil
}

// createOrExtendTokenInStorage creates or extends the token in the storage and returns when it expires.
func createOrExtendTokenInStorage(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) (time.Time, error) {
	if cfg.Session != nil {
		expires, err := sessionManager.setRaw(c, token, dummyValue, cfg.IdleTimeout)
		if err != nil {
			return time.Time{}, fmt.Errorf("csrf: failed to store token in storage: %w", err)
		}
		return expires, nil
	}
	if err := storageManager.setRaw(storageContext(c), token, dummyValue, cfg.IdleTimeout); err != nil {
		return time.Time{}, fmt.Errorf("csrf: failed to store token in storage: %w", err)
	}
	return time.Now().Add(cfg.IdleTimeout), nil
}

func deleteTokenFromStorage(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) error {
	var err error
	if cfg.Session != nil {
		err = sessionManager.delRaw(c)
	} else {
		err = storageManager.delRaw(storageContext(c), token)
	}
	if err != nil {
		return fmt.Errorf("csrf: failed to delete token from storage: %w", err)
	}
	return nil
}

// createOrExtendTokenInStorageDetached stores the replacement token after a single-use token was deleted without request cancellation, so an expired request deadline does not consume the old token without leaving a replacement.
func createOrExtendTokenInStorageDetached(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) (time.Time, error) {
	original := c.Context()
	c.SetContext(context.WithoutCancel(original))
	defer c.SetContext(original)
	return createOrExtendTokenInStorage(c, token, cfg, sessionManager, storageManager)
}

// deleteTokenFromStorageDetached runs a handler-triggered DeleteToken cleanup without request cancellation, so an expired request deadline does not leave the stored token behind.
func deleteTokenFromStorageDetached(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) error {
	original := c.Context()
	c.SetContext(context.WithoutCancel(original))
	defer c.SetContext(original)
	return deleteTokenFromStorage(c, token, cfg, sessionManager, storageManager)
}

// expireCSRFCookie has the browser drop the cookie at once.
func expireCSRFCookie(c fiber.Ctx, cfg *Config) {
	setCSRFCookie(c, cfg, "", time.Now().Add(-time.Hour))
}

// setCSRFCookie sends token in the cookie, which expires with the stored token.
func setCSRFCookie(c fiber.Ctx, cfg *Config, token string, expires time.Time) {
	cookie := &fiber.Cookie{
		Name:     cfg.CookieName,
		Value:    token,
		Domain:   cfg.CookieDomain,
		Path:     cfg.CookiePath,
		Secure:   cfg.CookieSecure,
		HTTPOnly: cfg.CookieHTTPOnly,
		SameSite: cfg.CookieSameSite,
		// A session-only cookie carries no Expires, so the one that expires the cookie cannot be one.
		SessionOnly: cfg.CookieSessionOnly && token != "",
		Expires:     expires,
	}

	// Set the CSRF cookie to the response
	c.Cookie(cookie)
}

// DeleteToken removes the token found in the context from the storage or session
// and expires the CSRF cookie. When the token cannot be removed, the cookie is kept
// and the result of the ErrorHandler is returned.
func (handler *Handler) DeleteToken(c fiber.Ctx) error {
	// Extract token from the client request cookie
	cookieToken := c.Cookies(handler.config.CookieName)
	if cookieToken == "" {
		return handler.config.ErrorHandler(c, ErrTokenNotFound)
	}
	// Remove the token from storage
	if err := deleteTokenFromStorageDetached(c, cookieToken, &handler.config, handler.sessionManager, handler.storageManager); err != nil {
		return handler.config.ErrorHandler(c, err)
	}
	// Expire the cookie
	expireCSRFCookie(c, &handler.config)
	return nil
}

// validateSecFetchSite rejects a Sec-Fetch-Site carrying anything but the four
// values the Fetch standard defines. Not "cross-site": a browser sends that for
// a legitimate request to a TrustedOrigins entry. What is left, no browser sends.
func validateSecFetchSite(c fiber.Ctx) error {
	raw, ok := headerlookup.Value(c, fiber.HeaderSecFetchSite)
	if !ok {
		// More than one line: refused rather than read, and refused here rather
		// than skipped as an absent header would be.
		return ErrFetchSiteInvalid
	}
	secFetchSite := utils.Trim(raw, ' ')

	if secFetchSite == "" {
		return nil
	}

	// Compare case-insensitively without lowering: the four valid tokens all
	// have distinct lengths, so at most one EqualFold does a real comparison.
	switch {
	case utils.EqualFold(secFetchSite, "same-origin"),
		utils.EqualFold(secFetchSite, "none"),
		utils.EqualFold(secFetchSite, "cross-site"),
		utils.EqualFold(secFetchSite, "same-site"):
		return nil
	default:
		return ErrFetchSiteInvalid
	}
}

// parseTrustedOrigins panics on an entry that is not a valid origin.
func parseTrustedOrigins(origins []string, mask func(string) string) originpkg.AllowList {
	trusted, invalid, ok := originpkg.ParseAllowList(origins, csrfSchemes)
	if !ok {
		panic("[CSRF] Invalid origin format in configuration:" + mask(invalid))
	}
	return trusted
}

// matchesRequest reports whether u has the scheme, host and port of the request.
// A URI without a host is invalid (RFC 9110 Sections 4.2.1 and 4.2.2) and matches none.
func matchesRequest(c fiber.Ctx, u *url.URL) bool {
	return u.Hostname() != "" && schemehost.Match(u.Scheme, u.Host, c.Scheme(), c.Host())
}

// originMatchesHost checks that the origin header matches the host header
// returns an error if the origin header is not present or is invalid
// returns nil if the origin header is valid
func originMatchesHost(c fiber.Ctx, trusted originpkg.AllowList) error {
	origin, ok := headerlookup.Value(c, fiber.HeaderOrigin)
	if !ok {
		// Not errOriginNotFound: an absent Origin is skipped on a plaintext
		// request, and a malformed message must not buy that.
		return ErrOriginInvalid
	}
	// "null" is set by some browsers when the origin is a secure context https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Origin#description
	if origin == "" || utils.EqualFold(origin, "null") {
		return errOriginNotFound
	}

	originURL, err := url.Parse(origin)
	if err != nil {
		return ErrOriginInvalid
	}

	// Match compares case-insensitively, so the dominant same-origin case
	// needs no lowered copy of the header.
	if matchesRequest(c, originURL) {
		return nil
	}

	// The trusted-origin fallbacks compare against pre-lowered config values.
	if trusted.Contains(utilsstrings.ToLower(origin)) {
		return nil
	}

	return ErrOriginNoMatch
}

// refererMatchesHost checks that the referer header matches the host header
// returns an error if the referer header is not present or is invalid
// returns nil if the referer header is valid
func refererMatchesHost(c fiber.Ctx, trusted originpkg.AllowList) error {
	referer, ok := headerlookup.Value(c, fiber.HeaderReferer)
	if !ok {
		return ErrRefererInvalid
	}
	if referer == "" {
		return ErrRefererNotFound
	}

	refererURL, err := url.Parse(referer)
	if err != nil {
		return ErrRefererInvalid
	}

	// Match compares case-insensitively, so the dominant same-origin case
	// needs no lowered copy of the header (which would copy the whole URL,
	// path and query included).
	if matchesRequest(c, refererURL) {
		return nil
	}

	// The trusted-origin fallbacks compare against pre-lowered config values.
	// The Referer is a full URL; only its scheme and host are its origin.
	if trusted.Contains(originpkg.FromURL(refererURL)) {
		return nil
	}

	return ErrRefererNoMatch
}
