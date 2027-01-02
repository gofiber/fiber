package proxy

import (
	"net/url"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/crosshost"
	"github.com/gofiber/fiber/v3/internal/escapedpath"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/redirectbody"
	"github.com/gofiber/fiber/v3/internal/schemehost"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// followRedirects implements a redirect loop that re-validates each
// target against policy before issuing the next request. It replaces
// fasthttp.Client.DoRedirects so we can reject HTTPS→HTTP downgrades and
// reapply SSRF checks to caller-controlled Location headers.
//
// initialURL is the validated *url.URL produced by doActionWithPolicy's
// validateUpstream call; doActionWithPolicy has already set it on req. Passing
// it in lets the loop skip a redundant re-validation (one url.Parse + one DNS
// lookup) on entry while still guaranteeing every SetRequestURI is fed a string
// from a validateUpstream output — the property CodeQL's go/request-forgery
// query needs to see.
//
// A hop that needs another method or no credentials goes out as a copy, so req keeps its method,
// body and credentials. A redirect that keeps a streamed body (StreamRequestBody) is followed only
// if the first hop left all of it in memory; otherwise it fails with fasthttp.ErrRedirectBodyStream.
// carried collects the caching of every redirect followed, for the caller to apply.
func followRedirects(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, maxRedirects int, initialURL *url.URL, policy SecurityPolicy, carried *hopCaching) error { //nolint:revive // argument-limit: carried is filled for DoRedirects
	if maxRedirects < 0 {
		maxRedirects = 0
	}
	hop := req
	// Asked before the first hop: sending the request consumes the stream.
	streamed, declared, ahead := req.IsBodyStream(), req.Header.ContentLength(), bodystream.ReadAhead(req)
	lookups := lookupsFor(cli)
	currentURL := initialURL
	currentURLStr := "" // rendered when a redirect needs it as the base of Location
	for redirects := 0; ; redirects++ {
		if err := cli.Do(hop, resp); err != nil {
			return err
		}
		status := resp.Header.StatusCode()
		if !fasthttp.StatusCodeIsRedirect(status) {
			return nil
		}
		if redirects >= maxRedirects {
			return fasthttp.ErrTooManyRedirects
		}
		location := fieldname.First(&resp.Header, fiber.HeaderLocation, !resp.Header.NormalizingDisabled())
		if len(location) == 0 {
			return fasthttp.ErrMissingLocation
		}
		// mailto:, tel: or an app callback has nothing to fetch: the redirect goes back as it is.
		if fasthttp.HasNonHTTPSchemeWithoutAuthority(location) {
			if utils.IndexControl(location) != -1 {
				return fasthttp.ErrorInvalidURI
			}
			return nil
		}
		if currentURLStr == "" {
			currentURLStr = currentURL.String()
		}
		nextURL, err := resolveRedirect(currentURLStr, location, policy, lookups)
		if err != nil {
			return err
		}
		// Strip credentials when the redirect crosses to another origin so
		// secrets bound to the original origin are not leaked to a third
		// party (RFC 9110 §15.4 advisory; matches browser behavior).
		crossOrigin := !schemehost.Match(currentURL.Scheme, currentURL.Host, nextURL.Scheme, nextURL.Host)
		changesMethod := redirectChangesMethod(hop, status)
		if streamed {
			if changesMethod {
				// The body is gone for the rest of the chain.
				streamed = false
			} else {
				putBack(hop, ahead)
				if !holdsBody(hop, declared) {
					return fasthttp.ErrRedirectBodyStream
				}
			}
		}
		if crossOrigin || changesMethod {
			if hop == req {
				hop = copyRequest(req)
				if !changesMethod {
					carryFormBody(hop, req)
				}
			}
			if changesMethod && !redirectRequest(hop) {
				return fiber.ErrRequestHeaderFieldsTooLarge
			}
			if crossOrigin && !crosshost.StripWithin(&hop.Header, crosshost.NewHeaderNames(policy.RedirectSensitiveHeaders), maxConnectionOptions) {
				return fiber.ErrRequestHeaderFieldsTooLarge
			}
			if !keepForwardingOrder(hop) {
				return fiber.ErrRequestHeaderFieldsTooLarge
			}
		}
		carried.collect(&resp.Header)
		currentURL = nextURL
		// Rendered once per hop: SetRequestURI copies it and the next resolveRedirect uses it as base.
		currentURLStr = nextURL.String()
		hop.SetRequestURI(currentURLStr)
		// Re-apply the scheme each hop: SetRequestURI keeps the previous
		// scheme when req.isTLS is set, so a redirect that changes scheme
		// (HTTP→HTTPS upgrade, or HTTPS→HTTP when AllowHTTPSDowngrade is
		// enabled) would otherwise be dispatched with the wrong scheme.
		// See https://github.com/gofiber/fiber/issues/1762.
		hop.URI().SetScheme(currentURL.Scheme)
	}
}

// hopCaching keeps the restrictive caching of the followed redirects, their bare no-store, private and
// no-cache and their Vary names, for the response a chain ends with, which depends on them. So does whether a page of
// another origin may read it with the user's credentials: a browser asks that of every redirect it follows.
type hopCaching struct {
	credentialsFor string // the origin every redirect so far allowed credentials for, or ""
	directives     []string
	vary           []string
	followed       bool
}

// maxCarriedVary bounds the Vary names of a chain: one that names more varies on "*", which stands for any field.
const maxCarriedVary = 64

const noStore = "no-store"

// restrictiveDirectives are carried only bare: a field-qualified one names a field of the hop itself.
var restrictiveDirectives = [...]string{noStore, "private", "no-cache"}

func (k *hopCaching) collect(h *fasthttp.ResponseHeader) {
	canonical := fieldname.Canonical(h)
	if origin := credentialsFor(h, canonical); !k.followed {
		k.followed, k.credentialsFor = true, origin
	} else if origin != k.credentialsFor {
		k.credentialsFor = ""
	}
	for _, field := range append(targetedNames(h), fiber.HeaderCacheControl) {
		value := utils.UnsafeString(headerlist.Join(fieldname.Lines(h, field, canonical)))
		holds := restricts
		if field == fiber.HeaderCacheControl {
			holds = holdsDirective
		}
		for _, name := range restrictiveDirectives {
			if holds(value, name) && !slices.Contains(k.directives, name) {
				k.directives = append(k.directives, name)
			}
		}
	}
	if slices.Contains(k.vary, "*") {
		return
	}
	for name := range headerlist.AllLines(fieldname.Lines(h, fiber.HeaderVary, canonical)) {
		switch {
		case fieldname.ContainsFold(k.vary, name):
		case len(k.vary) < maxCarriedVary:
			k.vary = append(k.vary, strings.Clone(name))
		default:
			k.vary = []string{"*"}
			return
		}
	}
}

func (k *hopCaching) apply(h *fasthttp.ResponseHeader) {
	if !k.followed {
		return
	}
	canonical := fieldname.Canonical(h)
	if origin := credentialsFor(h, canonical); origin != "" && origin != k.credentialsFor {
		fieldname.Del(h, fiber.HeaderAccessControlAllowCredentials, canonical)
	}
	cacheControl := string(headerlist.Join(fieldname.Lines(h, fiber.HeaderCacheControl, canonical)))
	updated := cacheControl
	for _, name := range k.directives {
		switch {
		case holdsDirective(cacheControl, name):
		case updated == "":
			updated = name
		default:
			updated += ", " + name
		}
	}
	if len(k.directives) > 0 {
		dropTargeted(h, canonical)
	}
	if updated != cacheControl {
		fieldname.Del(h, fiber.HeaderCacheControl, canonical)
		h.Set(fiber.HeaderCacheControl, updated)
	}
	if vary := headerlist.AppendUniqueFold(string(headerlist.Join(fieldname.Lines(h, fiber.HeaderVary, canonical))), k.vary); vary != "" {
		if headerlist.Contains(vary, "*") { // "*" stays alone (RFC 9110 §12.5.5)
			vary = "*"
		}
		fieldname.Del(h, fiber.HeaderVary, canonical)
		h.Set(fiber.HeaderVary, vary)
	}
}

// credentialsFor returns the origin h lets read the response to a request with credentials, or "" without one.
func credentialsFor(h *fasthttp.ResponseHeader, canonical bool) string { //nolint:revive // flag-parameter: canonical is a property of the header store
	if string(headerlist.Join(fieldname.Lines(h, fiber.HeaderAccessControlAllowCredentials, canonical))) != "true" {
		return ""
	}
	return string(headerlist.Join(fieldname.Lines(h, fiber.HeaderAccessControlAllowOrigin, canonical)))
}

// targetedNames returns the names of the fields of h that caches read in place of Cache-Control, each once.
func targetedNames(h *fasthttp.ResponseHeader) []string {
	var names []string
	for field := range h.All() {
		if name := utils.UnsafeString(field); freshness.IsTargeted(name) && !fieldname.ContainsFold(names, name) {
			names = append(names, strings.Clone(name))
		}
	}
	return names
}

// dropTargeted removes the fields that caches read in place of Cache-Control, and so of the directives carried there.
// One that restricts storing is left with that directive alone, spelled as every cache reads it, and a
// Surrogate-Control with no-store and what it says besides, such as how to process the body.
func dropTargeted(h *fasthttp.ResponseHeader, canonical bool) { //nolint:revive // flag-parameter: canonical is a property of the header store
	for _, name := range targetedNames(h) {
		value := utils.UnsafeString(headerlist.Join(fieldname.Lines(h, name, canonical)))
		if freshness.IsZeroAccelExpires(name, value) {
			continue
		}
		kept := ""
		switch {
		case restricts(value, noStore):
			kept = noStore
		case restricts(value, "private"):
			kept = "private"
		default:
		}
		if utils.EqualFold(name, "Surrogate-Control") && !endsInQuotes(value) {
			if others := withoutStorage(value); others != "" {
				kept = others + ", " + noStore
			}
		}
		fieldname.Del(h, name, canonical)
		if kept != "" {
			h.Set(name, kept)
		}
	}
}

// withoutStorage returns a copy of list without no-store and the directives on how long a response is fresh or stale.
func withoutStorage(list string) string {
	var kept []string
	for directive := range headerlist.AllQuotedPairs(list) {
		key := utilsstrings.ToLower(directiveKey(directive))
		if key != noStore && key != "max-age" && key != "s-maxage" && !strings.HasPrefix(key, "stale-") {
			kept = append(kept, directive)
		}
	}
	return strings.Join(kept, ", ")
}

// directiveKey returns the name of directive, which ends before its value, its parameters or a blank.
func directiveKey(directive string) string {
	if end := strings.IndexAny(directive, "=; \t"); end >= 0 {
		return directive[:end]
	}
	return directive
}

// restricts reports whether a cache may take list, of a targeted field, to hold the directive name. Such a field is a
// dictionary of Structured Fields (RFC 9213 Section 2.1), but not every cache reads it as one: only a plain "=?0" is no
// directive, while a value that is no boolean, a key given twice and a name behind an open quote count.
func restricts(list, name string) bool {
	directives := headerlist.AllQuotedPairs(list)
	if endsInQuotes(list) {
		directives = headerlist.All(list)
	}
	for directive := range directives {
		key := directiveKey(directive)
		if !utils.EqualFold(key, name) {
			continue
		}
		value, _, _ := strings.Cut(directive[len(key):], ";")
		if strings.TrimRight(value, " \t") != "=?0" {
			return true
		}
	}
	return false
}

// endsInQuotes reports whether list leaves a quoted string open.
func endsInQuotes(list string) bool {
	open := false
	for i := 0; i < len(list); i++ {
		switch {
		case list[i] == '"':
			open = !open
		case open && list[i] == '\\':
			i++
		default:
		}
	}
	return open
}

// holdsDirective reports whether cacheControl, the value of Cache-Control itself, holds name as a bare directive. A comma or a directive inside a
// quoted argument, as in ext="a, no-store", separates or names nothing.
func holdsDirective(cacheControl, name string) bool {
	for directive := range headerlist.AllQuotedPairs(cacheControl) {
		if utils.EqualFold(directive, name) {
			return true
		}
	}
	return false
}

// redirectChangesMethod reports whether a redirect with this status makes req a GET (RFC 9110
// §15.4): a 303 for every method but GET and HEAD, a 301 or 302 for POST, a 307 or 308 never.
func redirectChangesMethod(req *fasthttp.Request, status int) bool {
	switch status {
	case fasthttp.StatusSeeOther:
		return !req.Header.IsGet() && !req.Header.IsHead()
	case fasthttp.StatusMovedPermanently, fasthttp.StatusFound:
		return req.Header.IsPost()
	default:
		return false
	}
}

// copyRequest returns a copy of req for a hop that is to differ from it, with the user values
// CopyTo leaves out. It is not pooled: releasing it would Close the values it shares with req.
func copyRequest(req *fasthttp.Request) *fasthttp.Request {
	hop := new(fasthttp.Request)
	req.CopyTo(hop)
	req.VisitUserValuesAll(hop.SetUserValue)
	return hop
}

// putBack gives req, which was sent, the body that bodystream.ReadAhead returned for it before.
func putBack(req *fasthttp.Request, ahead []byte) {
	if len(ahead) > 0 && !req.IsBodyStream() && len(req.Body()) == 0 {
		req.SetBodyRaw(ahead)
	}
}

// holdsBody reports whether req still has all declared bytes of a body it was sent as a stream.
// Sending leaves only what the server read ahead: all of a body of known length that fits, none of a
// chunked one (declared as -1). A stream no transport read is not held: Body would buffer it.
func holdsBody(req *fasthttp.Request, declared int) bool {
	return !req.IsBodyStream() && len(req.Body()) == declared
}

// carryFormBody gives hop the body CopyTo leaves out: a multipart form the server parsed ahead of
// the handler is held as a form, and Body marshals it again. Only a hop that keeps the body needs it.
func carryFormBody(hop, req *fasthttp.Request) {
	if len(hop.Body()) > 0 {
		return
	}
	if body := req.Body(); len(body) > 0 {
		hop.SetBody(body)
	}
}

// contentFields describe or expect content, which a request without any must not carry (RFC 9110
// §10.1.1); redirectRequest drops them in every spelling, once redirectbody.Drop took the body and
// the fields framing it.
var contentFields = []string{
	fasthttp.HeaderContentEncoding,
	fasthttp.HeaderContentLanguage,
	fasthttp.HeaderContentLocation,
	fasthttp.HeaderContentRange,
	fasthttp.HeaderExpect,
	fasthttp.HeaderLastModified,
	// fasthttp has no constants for these.
	"Digest",
	"Content-Digest",
	"Repr-Digest",
	"Content-MD5",
}

// redirectRequest rewrites req, a hop's private copy, as a GET without the body and the fields that
// framed or described it. It reports false when those are spelled in more than maxConnectionOptions
// further ways, as fieldname.DelSetWithin counts them, or when the trailer section announces more
// names than fieldname.MaxTrailers.
func redirectRequest(req *fasthttp.Request) bool {
	req.Header.SetMethod(fasthttp.MethodGet)
	return redirectbody.Drop(req) && fieldname.DelSetWithin(&req.Header, contentFields, maxConnectionOptions)
}

// resolveRedirect parses a redirect target relative to the current URL
// and applies the SecurityPolicy. CRLF and other control bytes are
// rejected to prevent header injection via Location. The returned value
// is the validated *url.URL produced by validateUpstream, so callers
// pass it straight into network sinks without re-parsing user-controlled
// strings.
func resolveRedirect(currentURL string, location []byte, policy SecurityPolicy, lookups *lookupCache) (*url.URL, error) {
	// Control bytes (< 0x20, DEL) are rejected; bytes >= 0x80 are left to URI parsing.
	if utils.IndexControl(location) != -1 {
		return nil, fasthttp.ErrorInvalidURI
	}
	var (
		target *url.URL
		err    error
	)
	if plainAbsoluteURL(location) {
		// There is nothing to resolve: resolveLocation would write the Location back as it is.
		target, err = validateUpstream(string(location), policy, lookups)
	} else {
		target, err = resolveLocation(currentURL, location, policy, lookups)
	}
	if err != nil {
		return nil, err
	}
	if !policy.AllowHTTPSDowngrade && target.Scheme == schemeHTTP && strings.EqualFold(schemeOf(currentURL), schemeHTTPS) {
		return nil, ErrRedirectDowngrade
	}
	// The address of the first hop is judged in doActionBy, and this is the same for the ones the upstream names: a
	// dot segment such as "..;", or an escaped ".." after an empty segment, is what a servlet container resolves into
	// another path, as it would one the handler wrote; resolving the Location took out the raw "..". The Location is
	// the upstream's, so it is a 502, not the client's 400.
	if ambiguousDotSegment(target) {
		return nil, fiber.ErrBadGateway
	}
	return target, nil
}

// resolveLocation resolves location against currentURL and validates the URL it names under policy.
func resolveLocation(currentURL string, location []byte, policy SecurityPolicy, lookups *lookupCache) (*url.URL, error) {
	next, err := escapedpath.Resolve(currentURL, location)
	if err != nil {
		return nil, err
	}
	return validateUpstream(next.String(), policy, lookups)
}

// plainAbsoluteURL reports whether location is an absolute http or https URL that resolveLocation writes back as it
// is: a lowercase scheme, a host with at most a port and no user info, a path of unreserved bytes, sub-delimiters
// and complete escapes with no dot segment, and a query, but no fragment. A Location that is anything else goes the
// long way, through net/url, which costs about twice the allocations.
func plainAbsoluteURL(location []byte) bool {
	s := utils.UnsafeString(location)
	rest, ok := strings.CutPrefix(s, "http://")
	if !ok {
		if rest, ok = strings.CutPrefix(s, "https://"); !ok {
			return false
		}
	}
	authority := rest
	rest = ""
	if i := utils.IndexAny2(authority, '/', '?'); i >= 0 {
		authority, rest = authority[:i], authority[i:]
	}
	host, port, hasPort := strings.Cut(authority, ":")
	if host == "" || hasPort && (port == "" || strings.Trim(port, "0123456789") != "") {
		return false
	}
	for i := range len(host) {
		if c := host[i]; !isAlnum(c) && c != '-' && c != '.' {
			return false
		}
	}
	path, query, _ := strings.Cut(rest, "?")
	segment := 0
	for i := 0; i <= len(path); i++ {
		if i < len(path) && path[i] != '/' {
			switch c := path[i]; {
			case isAlnum(c), strings.IndexByte("-._~!$&'()*+,;=:@", c) >= 0:
			case c == '%' && i+2 < len(path) && isHexDigit(path[i+1]) && isHexDigit(path[i+2]):
				i += 2
			default:
				return false
			}
			continue
		}
		if seg := path[segment:i]; seg == "." || seg == ".." {
			return false
		}
		segment = i + 1
	}
	for i := range len(query) {
		if c := query[i]; c <= ' ' || c > '~' || c == '#' {
			return false
		}
	}
	return true
}

// isAlnum reports whether c is an ASCII letter or digit.
func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// schemeOf returns the scheme ref opens with, as written, or "" when it opens with none.
func schemeOf(ref string) string {
	if end := escapedpath.SchemeEnd(ref); end > 0 {
		return ref[:end-1]
	}
	return ""
}
