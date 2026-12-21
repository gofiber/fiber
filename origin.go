package fiber

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	originpkg "github.com/gofiber/fiber/v3/internal/origin"
	"github.com/gofiber/fiber/v3/internal/schemehost"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// ErrInvalidOrigin is the error NewOriginList returns for an entry that is no origin.
var ErrInvalidOrigin = errors.New("fiber: invalid origin")

// IsSameOrigin reports whether origin, the value of an Origin header, names the
// origin the request of c was sent to: its scheme, its host and its port, where
// a port left out is the scheme's own. It is how the CSRF middleware tells a
// request a page of the app itself sent from one a page of another site sent.
// The scheme and the host are those c.Scheme and c.Host report, so behind a
// proxy the app has to trust it (Config.TrustProxy) for them to be the ones the
// browser used. No origin, "null" and a value that is no URL are not the same
// origin. It is no defense against DNS rebinding, where the attacker's host
// name is in both headers: check the host as well, as hostauthorization does.
func IsSameOrigin(c Ctx, origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	// "null", the origin of a page that has none to name, has no scheme, which no request was sent over.
	return schemehost.Match(u.Scheme, u.Host, c.Scheme(), c.Host())
}

// OriginList is a list of origins, such as those whose pages a handler takes
// requests from. NewOriginList reads one; the zero value is an empty list.
type OriginList struct {
	allowed originpkg.AllowList
	all     bool
}

// NewOriginList reads a list of origins as the CORS middleware reads its
// AllowOrigins. An entry is an origin as a browser sends it, a scheme and a
// host without the port of the scheme, such as "https://app.example.com"; it
// may name the subdomains of a host, as "https://*.example.com", and "*"
// names every origin. The scheme may be any, so that the origin of an app's
// own pages, as "tauri://localhost", can be listed. The space around an entry
// is ignored. An entry that is none of these is refused with an error that is
// ErrInvalidOrigin, and so is one without a scheme, or with a port that a
// browser leaves out or writes otherwise, as "https://app.example.com:443" or
// "https://app.example.com:08443", which no request would match: a mistake in
// a list would refuse the pages it was meant to allow, or allow others.
func NewOriginList(entries ...string) (OriginList, error) {
	var list OriginList
	origins := make([]string, 0, len(entries))
	for _, entry := range entries {
		trimmed := utils.TrimSpace(entry)
		if trimmed == "*" {
			list.all = true
			continue
		}
		// An entry without a scheme, as "//app.example.com", would be listed as an origin no browser sends.
		scheme, _, found := strings.Cut(trimmed, "://")
		if !found || scheme == "" {
			return OriginList{}, invalidOrigin(entry)
		}
		// So would one with a port that a browser writes otherwise, or not at all.
		if u, err := url.Parse(trimmed); err == nil && !portAsSent(scheme, u) {
			return OriginList{}, invalidOrigin(entry)
		}
		origins = append(origins, entry)
	}
	allowed, invalid, ok := originpkg.ParseAllowList(origins, originpkg.AnyScheme)
	if !ok {
		return OriginList{}, invalidOrigin(invalid)
	}
	list.allowed = allowed
	return list, nil
}

// portAsSent reports whether u, an entry of scheme, has its port as a browser writes the port of an origin: not at
// all when it is the port of the scheme, as in "https://app.example.com:443", or empty, and otherwise as a number
// up to 65535 without leading zeros.
func portAsSent(scheme string, u *url.URL) bool {
	port := u.Port()
	if port == "" {
		return !strings.HasSuffix(u.Host, ":")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && strconv.FormatUint(n, 10) == port && port != schemehost.DefaultPort(scheme)
}

// invalidOrigin returns the error for entry, an entry of a list that is no origin.
func invalidOrigin(entry string) error {
	return fmt.Errorf("%w: %q is no origin such as \"https://app.example.com\"", ErrInvalidOrigin, entry)
}

// Allows reports whether origin, the value of an Origin header, is on the list:
// one of its origins, in whatever letter case, a subdomain of a host it names
// the subdomains of, or any origin when the list names every one. No origin is
// on no list.
func (l OriginList) Allows(origin string) bool {
	if origin == "" {
		return false
	}
	return l.all || l.allowed.Contains(utilsstrings.ToLower(origin))
}
