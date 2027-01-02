package keyauth

import (
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/quotedstring"
	"github.com/gofiber/fiber/v3/internal/redact"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/utils/v2"
)

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

// The keys for the values in context
const (
	tokenKey contextKey = iota
)

// ErrMissingOrMalformedAPIKey is returned when the API key is missing or invalid.
var ErrMissingOrMalformedAPIKey = errors.New("missing or invalid API Key")

var registerLogContextTagsOnce sync.Once

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	registerLogContextTagsOnce.Do(registerLogContextTags)

	// Init config
	cfg := configDefault(config...)

	refusal := "" // unknown if the application writes the refusal itself
	if reflect.ValueOf(cfg.ErrorHandler).Pointer() == reflect.ValueOf(defaultErrorHandler).Pointer() {
		refusal = fiber.MIMETextPlainCharsetUTF8
	}

	// Determine the auth schemes from the extractor chain.
	authSchemes := getAuthSchemes(cfg.Extractor)

	// Built once from config; bareChallenge leaves out the error parameters (RFC 6750 section 3).
	challengeValue := buildChallenge(&cfg, authSchemes, bearerErrorParams(&cfg))
	bareChallenge := buildChallenge(&cfg, authSchemes, "")
	errorStatus := bearerErrorStatus(&cfg, authSchemes)
	if len(authSchemes) == 0 {
		authSchemes = challengedSchemes(challengeValue)
	}

	// Return middleware handler
	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Filter request to skip middleware
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Extract and verify key
		key, extractErr := cfg.Extractor.Extract(c)
		if extractErr == nil && key == "" {
			extractErr = extractors.ErrNotFound // a custom Extract may report nothing found this way
		}
		err := extractErr
		if errors.Is(err, extractors.ErrNotFound) {
			// Replace shared extractor not found error with a keyauth specific error
			err = ErrMissingOrMalformedAPIKey
		}
		// If there was no error extracting the key, validate it
		if err == nil {
			var valid bool
			valid, err = cfg.Validator(c, key)
			if err == nil && valid {
				fiber.StoreInContext(c, tokenKey, key)
				return cfg.SuccessHandler(c)
			}
		}

		freshness.Mark(c.RequestCtx()) // whatever status the ErrorHandler answers with, and before it may send the response
		// Execute the error handler first
		before := answer.Before(c.RequestCtx())
		handlerErr := cfg.ErrorHandler(c, err)
		if before.After(c.IsAbandoned()).Unfinished() {
			return handlerErr // it went on to a handler that was given up on, which may still write the response
		}

		status := c.Res().StatusCode()
		// The ErrorHandler may return the error for the app to write; honor its status code too.
		var fiberErr *fiber.Error
		if errors.As(handlerErr, &fiberErr) && fiberErr != nil {
			status = fiberErr.Code
		}
		// A resource server must include WWW-Authenticate when a request carries no
		// token, or none that gives access (RFC 6750 section 3), and the error that
		// says why does not always go with a 401: section 3.1 pairs
		// insufficient_scope with 403 and invalid_request with 400. An ErrorHandler
		// that answers the status of the configured error keeps the challenge, as
		// one that answers 401 does.
		if status == fiber.StatusUnauthorized || status == fiber.StatusProxyAuthRequired || status == errorStatus {
			header := fiber.HeaderWWWAuthenticate
			if status == fiber.StatusProxyAuthRequired {
				header = fiber.HeaderProxyAuthenticate
			}
			challenge := challengeValue
			if omitsBearerErrors(c.Get(fiber.HeaderAuthorization), extractErr) {
				challenge = bareChallenge
			}
			if challenge != "" {
				addChallenge(c, header, challenge, authSchemes)
			}
		}

		return handlerErr
	}, &handlerinfo.Info{Sources: handlerinfo.SourcesOf(cfg.Extractor), MediaType: refusal})
}

// addChallenge puts challenge, which is for schemes, on the response. A challenge that is there already, from the ErrorHandler or a
// handler it went on to, stays, as a 401 names every scheme that opens the resource (RFC 9110 Section 11.6.1). If it names those of
// challenge too, that is left out.
func addChallenge(c fiber.Ctx, header, challenge string, schemes []string) {
	h := &c.Response().Header
	if !fieldname.Has(h, header) {
		c.Set(header, challenge)
		return
	}
	lines := fieldname.Lines(h, header, false)
	if slices.ContainsFunc(schemes, func(scheme string) bool { return !names(lines, scheme) }) {
		h.Add(header, challenge) // on a line of its own, since some clients read one challenge per line
	}
}

// names reports whether one of the challenges in lines is for scheme.
func names(lines [][]byte, scheme string) bool {
	for _, line := range lines {
		for element := range headerlist.AllQuotedPairs(utils.UnsafeString(line)) {
			if utils.EqualFold(schemeOf(element), scheme) {
				return true
			}
		}
	}
	return false
}

// challengedSchemes returns the scheme of each challenge in challenges, a list of them.
func challengedSchemes(challenges string) []string {
	var schemes []string
	for element := range headerlist.AllQuotedPairs(challenges) {
		if scheme := schemeOf(element); scheme != "" {
			schemes = append(schemes, scheme)
		}
	}
	return schemes
}

// schemeOf returns the scheme that a challenge starts with, where element is one of a list of challenges. It is empty for the second
// parameter of a challenge and those after it, which are elements of the list too.
func schemeOf(element string) string {
	scheme, params, _ := strings.Cut(element, " ")
	if strings.Contains(scheme, "=") || strings.HasPrefix(strings.TrimLeft(params, " \t"), "=") {
		return ""
	}
	return scheme
}

// omitsBearerErrors reports whether a refused request made no Bearer attempt: it sent
// no credentials, the Bearer scheme with no token after it, or credentials in another
// Authorization scheme, well formed or not (RFC 6750 section 3.1). An extractor that
// fails with an error other than extractors.ErrNotFound is taken at its word that it
// found credentials to refuse, whatever the header holds.
func omitsBearerErrors(auth string, extractErr error) bool {
	if usesBearerScheme(auth) {
		if strings.TrimSpace(auth[len("Bearer"):]) != "" {
			return false
		}
		auth = "" // the scheme alone carries no credentials
	}
	return errors.Is(extractErr, extractors.ErrNotFound) || (extractErr == nil && auth != "")
}

// usesBearerScheme reports whether an Authorization header value names the
// Bearer scheme, whether or not the credential after it is well formed.
func usesBearerScheme(header string) bool {
	const scheme = "Bearer"
	return len(header) >= len(scheme) && utils.EqualFold(header[:len(scheme)], scheme) &&
		(len(header) == len(scheme) || header[len(scheme)] == ' ')
}

// bearerErrorStatus returns the status RFC 6750 section 3.1 pairs with the
// error of the Bearer challenge: 403 for insufficient_scope, 400 for
// invalid_request and 401 for invalid_token. Without a Bearer challenge there is
// no such error, and the status is the 401 every scheme is challenged with.
func bearerErrorStatus(cfg *Config, authSchemes []string) int {
	if !slices.ContainsFunc(authSchemes, isBearer) {
		return fiber.StatusUnauthorized
	}
	switch cfg.Error {
	case ErrorInsufficientScope:
		return fiber.StatusForbidden
	case ErrorInvalidRequest:
		return fiber.StatusBadRequest
	default:
		return fiber.StatusUnauthorized
	}
}

// isBearer reports whether scheme names the Bearer scheme, which is
// case-insensitive as every auth-scheme is.
func isBearer(scheme string) bool {
	return utils.EqualFold(scheme, "Bearer")
}

// bearerErrorParams formats the RFC 6750 error parameters of a Bearer
// challenge, starting with a separator. Without a configured Error the code is
// invalid_token: a request that included a token and failed authentication
// should be told why (RFC 6750 section 3), and that is the code of a token that
// is "expired, revoked, malformed, or invalid for other reasons" (section 3.1).
func bearerErrorParams(cfg *Config) string {
	code := cfg.Error
	if code == "" {
		code = ErrorInvalidToken
	}
	b := make([]byte, 0, 64)
	b = append(b, `, error="`...)
	b = append(b, quotedstring.Escape(code)...)
	b = append(b, '"')
	if cfg.ErrorDescription != "" {
		b = append(b, `, error_description="`...)
		b = append(b, percentEncode(cfg.ErrorDescription, isErrorTextByte)...)
		b = append(b, '"')
	}
	if cfg.ErrorURI != "" {
		b = append(b, `, error_uri="`...)
		b = append(b, percentEncode(cfg.ErrorURI, isErrorURIByte)...)
		b = append(b, '"')
	}
	if cfg.Error == ErrorInsufficientScope {
		b = append(b, `, scope="`...)
		b = append(b, quotedstring.Escape(cfg.Scope)...)
		b = append(b, '"')
	}
	return string(b)
}

// percentEncode encodes every byte of s that allowed refuses.
func percentEncode(s string, allowed func(s string, i int) bool) string {
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if allowed(s, i) {
			b = append(b, s[i])
			continue
		}
		b = append(b, '%', hex[s[i]>>4], hex[s[i]&0x0f])
	}
	return string(b)
}

// isErrorTextByte reports whether an error_description may hold s[i]: %x20-21 /
// %x23-5B / %x5D-7E, so no quote or backslash, escaped or not (RFC 6750 section 3).
func isErrorTextByte(s string, i int) bool {
	return s[i] >= ' ' && s[i] <= '~' && s[i] != '"' && s[i] != '\\'
}

// isErrorURIByte reports whether an error_uri may hold s[i]: it must conform to the
// URI-reference syntax (RFC 6750 section 3), where a "%" only starts an escape.
func isErrorURIByte(s string, i int) bool {
	if s[i] == '%' {
		_, err := url.PathUnescape(s[i:min(i+3, len(s))])
		return err == nil
	}
	return isErrorTextByte(s, i) && strings.IndexByte(" <>^`{|}", s[i]) < 0
}

// buildChallenge formats the WWW-Authenticate value for the configured auth
// schemes, appending errorParams to the Bearer challenge.
func buildChallenge(cfg *Config, authSchemes []string, errorParams string) string {
	if len(authSchemes) == 0 {
		return cfg.Challenge
	}
	challenges := make([]string, 0, len(authSchemes))
	for _, scheme := range authSchemes {
		b := make([]byte, 0, len(scheme)+len(cfg.Realm)+len(errorParams)+16)
		b = append(b, scheme...)
		b = append(b, ` realm="`...)
		b = append(b, quotedstring.Escape(cfg.Realm)...)
		b = append(b, '"')
		if isBearer(scheme) {
			b = append(b, errorParams...)
		}
		challenges = append(challenges, string(b))
	}
	return strings.Join(challenges, ", ")
}

func registerLogContextTags() {
	logger.RegisterContextTag("api-key", func(ctx any) string {
		return redact.Prefix(TokenFromContext(ctx))
	})
}

// TokenFromContext returns the bearer token from the request context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
// It returns an empty string if the token does not exist.
func TokenFromContext(ctx any) string {
	if token, ok := fiber.ValueFromContext[string](ctx, tokenKey); ok {
		return token
	}

	return ""
}

// getAuthSchemes inspects an extractor and its chain to find all auth schemes
// used by FromAuthHeader. It returns a slice of schemes, or an empty slice if
// none are found.
func getAuthSchemes(e extractors.Extractor) []string {
	// Walked through the extractors package so the traversal, and its cycle
	// guard, live in one place.
	var schemes []string
	e.Walk(func(candidate extractors.Extractor) bool {
		if candidate.Source == extractors.SourceAuthHeader && candidate.AuthScheme != "" {
			schemes = append(schemes, candidate.AuthScheme)
		}
		return true
	})
	return schemes
}
