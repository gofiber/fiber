package openapi

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// chainLink is a recognized middleware among the handlers a request to a route passes, with what its constructor
// recorded of its settings; nil when it recorded nothing.
type chainLink struct {
	info *handlerinfo.Info
	kind middlewareKind
}

// setOf returns the kinds of links.
func setOf(links []chainLink) middlewareSet {
	var set middlewareSet
	for i := range links {
		set.add(links[i].kind)
	}
	return set
}

// info returns the settings of the middleware of a kind closest to the route, which are zero when none were recorded.
func (f *routeFacts) info(kind middlewareKind) *handlerinfo.Info {
	for _, link := range slices.Backward(f.links) {
		if link.kind == kind && link.info != nil {
			return link.info
		}
	}
	return &handlerinfo.Info{}
}

// refusal returns the media type that the middleware of a kind refuses a request with itself, or "" when a handler of the
// application refuses it. The JWT middleware of gofiber/contrib records nothing, so its default is taken: text.
func (f *routeFacts) refusal(kind middlewareKind) string {
	if kind == kindJWT {
		return fiber.MIMETextPlainCharsetUTF8
	}
	return f.info(kind).MediaType
}

// setting picks a name to document a middleware with: the one Config sets, unless it is the default it is filled in
// with, else the middleware's own, else the default.
func setting(configured, fallback, own string) string {
	if configured != fallback {
		return configured
	}
	return cmp.Or(own, fallback)
}

// sourcesOf lists the sources an extractor reads, any of which can hold the value; those a chain nests are among them.
func sourcesOf(extractor extractors.Extractor) []extractors.Extractor {
	var sources []extractors.Extractor
	extractor.Walk(func(source extractors.Extractor) bool {
		if len(source.Chain) == 0 {
			sources = append(sources, source)
		}
		return true
	})
	return sources
}

// sourceLocations are the parameter locations of the sources that name one. The value of a form or of a custom
// extractor is not a parameter, and the path parameter of a route is documented by its pattern.
var sourceLocations = map[extractors.Source]ParamLocation{
	extractors.SourceHeader: ParamInHeader,
	extractors.SourceQuery:  ParamInQuery,
	extractors.SourceCookie: ParamInCookie,
}

// extractedParameters documents what an extractor reads as parameters. One is required when it is the only source and
// the middleware refuses a request without it.
func extractedParameters(extractor extractors.Extractor, required bool, description string) []RouteParameter { //nolint:revive // flag-parameter: required is a property of the parameter
	sources := sourcesOf(extractor)
	var parameters []RouteParameter
	for i := range sources {
		in, ok := sourceLocations[sources[i].Source]
		if !ok || sources[i].Key == "" {
			continue
		}
		parameters = append(parameters, RouteParameter{
			Name: sources[i].Key, In: in, Required: required && len(sources) == 1, Description: description,
			Schema: map[string]any{schemaKeyType: schemaTypeString},
		})
	}
	return parameters
}

// middlewareParameters are the parameters the recognized middleware on a route reads.
func middlewareParameters(method string, facts *routeFacts, cfg *Config) []RouteParameter {
	var parameters []RouteParameter
	if facts.chain.has(kindCSRF) && !isSafeMethod(method) {
		parameters = append(parameters, csrfParameters(cfg, facts.info(kindCSRF))...)
	}
	if facts.chain.has(kindIdempotency) && !isSafeMethod(method) {
		info := facts.info(kindIdempotency)
		header := setting(cfg.IdempotencyKeyHeader, ConfigDefault.IdempotencyKeyHeader, info.Header)
		parameters = append(parameters, RouteParameter{
			Name:        header,
			In:          ParamInHeader,
			Required:    info.RequireKey,
			Description: "A key that makes a retried request replay the first response instead of running again",
			Schema:      map[string]any{schemaKeyType: schemaTypeString},
		})
	}
	if facts.chain.has(kindSession) {
		parameters = append(parameters, sessionParameters(cfg, facts.info(kindSession))...)
	}
	if facts.chain.has(kindPaginate) {
		for _, parameter := range facts.info(kindPaginate).Parameters {
			parameters = append(parameters, RouteParameter{
				Name: parameter.Name, In: ParamInQuery, Description: parameter.Description, Schema: maps.Clone(parameter.Schema),
			})
		}
	}
	return parameters
}

// deprecated reports whether a deprecation middleware on the route says that it is deprecated by now.
func (f *routeFacts) deprecated() bool {
	since := f.info(kindDeprecation).Deprecation
	return f.chain.has(kindDeprecation) && !since.IsZero() && !since.After(time.Now())
}

const csrfDescription = "The CSRF token issued to the client"

func csrfParameters(cfg *Config, info *handlerinfo.Info) []RouteParameter {
	switch {
	case cfg.CSRFHeader != ConfigDefault.CSRFHeader || (info.Extractor.Extract == nil && !info.NoToken):
		return extractedParameters(extractors.Extractor{Source: extractors.SourceHeader, Key: cfg.CSRFHeader}, true, csrfDescription)
	case info.NoToken:
		return nil
	default:
		return extractedParameters(info.Extractor, true, csrfDescription)
	}
}

// sessionExtractor is where the session middleware keeps the session ID: where Config.SessionLookup says, else where
// the middleware reads it from, else a "session_id" cookie.
func sessionExtractor(cfg *Config, info *handlerinfo.Info) extractors.Extractor {
	switch {
	case cfg.SessionLookup != nil && cfg.SessionLookup.In == locHeader:
		return extractors.Extractor{Source: extractors.SourceHeader, Key: cfg.SessionLookup.Name}
	case cfg.SessionLookup != nil:
		return extractors.Extractor{Source: extractors.SourceCookie, Key: cfg.SessionLookup.Name}
	case info.Extractor.Extract != nil:
		return info.Extractor
	default:
		return extractors.Extractor{Source: extractors.SourceCookie, Key: "session_id"}
	}
}

func sessionParameters(cfg *Config, info *handlerinfo.Info) []RouteParameter {
	return extractedParameters(sessionExtractor(cfg, info), false, "The session ID, issued by an earlier response")
}

// sessionHeaders are the response headers that carry the session ID: Set-Cookie for a cookie and the header itself for
// a header. A session read from another source is not written back.
func sessionHeaders(cfg *Config, info *handlerinfo.Info) []string {
	var headers []string
	sources := sourcesOf(sessionExtractor(cfg, info))
	for i := range sources {
		switch sources[i].Source {
		case extractors.SourceCookie:
			headers = append(headers, fiber.HeaderSetCookie)
		case extractors.SourceHeader:
			headers = append(headers, sources[i].Key)
		default:
		}
	}
	return headers
}

// The schemes of the Authorization header that have a security scheme of their own.
const (
	schemeBearer = "bearer"
	schemeBasic  = "basic"
)

// credential is one way to present the key a keyauth middleware asks for: with a scheme of the Authorization header,
// in lower case, or as an API key in a header, a query parameter or a cookie.
type credential struct {
	scheme string // "" for an API key
	in     string
	name   string
}

// credentialsOf lists the credentials a keyauth middleware takes, any of which lets a request in. OpenAPI has no scheme
// for the other sources, so for a key read only from those there is none.
func credentialsOf(info *handlerinfo.Info) []credential {
	if info == nil {
		return []credential{{scheme: schemeBearer}}
	}
	var credentials []credential
	sources := sourcesOf(info.Extractor)
	for i := range sources {
		source := &sources[i]
		found := credential{in: string(sourceLocations[source.Source]), name: source.Key}
		if source.Source == extractors.SourceAuthHeader {
			if found = (credential{scheme: utilsstrings.ToLower(source.AuthScheme)}); found.scheme == "" {
				found = credential{in: locHeader, name: fiber.HeaderAuthorization}
			}
		} else if found.in == "" || found.name == "" {
			continue
		}
		if !slices.Contains(credentials, found) {
			credentials = append(credentials, found)
		}
	}
	return credentials
}

// securitySchemes collects the schemes recognized middleware asked for.
type securitySchemes struct {
	keyLookup *APIKeyLookup             // Config.KeyAuthLookup, which describes every keyauth middleware
	custom    map[string]any            // the schemes of the Config.Middleware entries in use
	declared  map[string]map[string]any // the schemes of Fiber's own middleware in use, by name
	keys      map[credential]string     // the name of the scheme of each API key
	docs      []MiddlewareDoc
	keyBearer bool // a keyauth middleware takes the bearer token, so it need not be a JWT
}

func newSecuritySchemes(cfg *Config) *securitySchemes {
	return &securitySchemes{
		keyLookup: cfg.KeyAuthLookup, docs: cfg.Middleware,
		declared: make(map[string]map[string]any), keys: make(map[credential]string),
	}
}

// keyCredentials lists the credentials of a keyauth middleware, those of Config.KeyAuthLookup when it is set.
func (s *securitySchemes) keyCredentials(info *handlerinfo.Info) []credential {
	if s.keyLookup != nil {
		return []credential{{in: s.keyLookup.In, name: s.keyLookup.Name}}
	}
	return credentialsOf(info)
}

// nameOf names the scheme of a credential. The first API key of the document is apiKeyAuth, and another one has the name
// of its header, parameter or cookie added.
func (s *securitySchemes) nameOf(c credential) string {
	switch c.scheme {
	case "":
	case schemeBearer:
		return securitySchemeBearer
	case schemeBasic:
		return securitySchemeBasic
	default:
		return componentName(c.scheme) + "Auth"
	}
	if name, ok := s.keys[c]; ok {
		return name
	}
	name := securitySchemeAPIKey
	if len(s.keys) > 0 {
		base := name + "_" + componentName(c.name)
		name = base
		for n := 2; slices.Contains(slices.Collect(maps.Values(s.keys)), name); n++ {
			name = base + "_" + strconv.Itoa(n)
		}
	}
	s.keys[c] = name
	return name
}

// requirements returns what the authentication middleware on a route asks for, any one of which lets a request in: each
// has a scheme of every middleware on the chain. It is nil without one.
func (s *securitySchemes) requirements(chain middlewareSet, links []chainLink) []map[string][]string {
	every := map[string][]string{}
	if chain.has(kindJWT) {
		every[securitySchemeBearer] = []string{}
	}
	if chain.has(kindBasicAuth) {
		every[securitySchemeBasic] = []string{}
	}
	for i := range s.docs {
		if chain.has(kindCustom + middlewareKind(i)) {
			for name, scopes := range s.docs[i].Security {
				every[name] = slices.Clone(scopes)
			}
		}
	}
	alternatives := []map[string][]string{every}
	for i := range links {
		if links[i].kind != kindKeyAuth || !chain.has(kindKeyAuth) {
			continue
		}
		credentials := s.keyCredentials(links[i].info)
		if len(credentials) == 0 {
			continue
		}
		var next []map[string][]string
		for _, alternative := range alternatives {
			for _, c := range credentials {
				requirement := maps.Clone(alternative)
				requirement[s.nameOf(c)] = []string{}
				if !slices.ContainsFunc(next, func(other map[string][]string) bool {
					return maps.EqualFunc(other, requirement, slices.Equal[[]string])
				}) {
					next = append(next, requirement)
				}
			}
		}
		alternatives = next
	}
	if len(alternatives) == 1 && len(alternatives[0]) == 0 {
		return nil
	}
	return alternatives
}

// use records the schemes an operation that made it into the document refers to.
func (s *securitySchemes) use(chain middlewareSet, links []chainLink) {
	if chain.has(kindJWT) {
		s.declare(credential{scheme: schemeBearer})
	}
	if chain.has(kindBasicAuth) {
		s.declare(credential{scheme: schemeBasic})
	}
	for i := range links {
		if links[i].kind != kindKeyAuth || !chain.has(kindKeyAuth) {
			continue
		}
		for _, c := range s.keyCredentials(links[i].info) {
			s.declare(c)
			s.keyBearer = s.keyBearer || c.scheme == schemeBearer
		}
	}
	for i := range s.docs {
		if !chain.has(kindCustom + middlewareKind(i)) {
			continue
		}
		for name, scheme := range s.docs[i].SecuritySchemes {
			if s.custom == nil {
				s.custom = make(map[string]any)
			}
			if _, taken := s.custom[name]; !taken {
				s.custom[name] = scheme
			}
		}
	}
}

func (s *securitySchemes) declare(c credential) {
	scheme := map[string]any{schemaKeyType: "http", "scheme": c.scheme}
	if c.scheme == "" {
		scheme = map[string]any{schemaKeyType: "apiKey", "in": c.in, keyNameField: c.name}
	}
	s.declared[s.nameOf(c)] = scheme
}

// declarations returns the schemes in use by name, nil when there are none.
func (s *securitySchemes) declarations() map[string]any {
	if s == nil || len(s.declared)+len(s.custom) == 0 {
		return nil
	}
	schemes := make(map[string]any, len(s.declared)+len(s.custom))
	maps.Copy(schemes, s.custom)
	for name, scheme := range s.declared {
		if name == securitySchemeBearer && !s.keyBearer {
			scheme = maps.Clone(scheme)
			scheme["bearerFormat"] = "JWT"
		}
		schemes[name] = scheme
	}
	return schemes
}
