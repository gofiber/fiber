package openapi

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strconv"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// The default headers of the csrf and cache middleware, which no constant of Fiber names.
const (
	headerCSRFToken   = "X-Csrf-Token" //nolint:gosec // G101: the name of a header, not a credential
	headerCacheStatus = "X-Cache"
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

// settings returns the settings of each middleware of a kind in front of the route, outermost first: zero ones for a
// middleware that recorded none, and none at all when the kind is not documented for the route.
func (f *routeFacts) settings(kind middlewareKind) []*handlerinfo.Info {
	if !f.chain.has(kind) {
		return nil
	}
	var found []*handlerinfo.Info
	for i := range f.links {
		if f.links[i].kind == kind {
			found = append(found, cmp.Or(f.links[i].info, &handlerinfo.Info{}))
		}
	}
	return found
}

// anySetting reports whether one of the middleware of a kind in front of the route is set up so.
func (f *routeFacts) anySetting(kind middlewareKind, is func(info *handlerinfo.Info) bool) bool {
	return slices.ContainsFunc(f.settings(kind), is)
}

// headerNames are the headers that the middleware of a kind set: the one that Config names, else the one each is
// configured with, else its default.
func (f *routeFacts) headerNames(kind middlewareKind, configured, fallback string) []string {
	var names []string
	for _, info := range f.settings(kind) {
		if name := cmp.Or(configured, info.Header, fallback); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// refusalStatus is the status of the middleware that can refuse a request themselves, so that the app's error handler
// does not see the refusal.
var refusalStatus = map[middlewareKind]string{
	kindKeyAuth: "401", kindBasicAuth: "401", kindJWT: "401", kindLimiter: "429", kindTimeout: "503",
}

// refusals returns the media types that middleware in front of the route refuse a request with themselves, with a
// status, and whether one leaves that to the app. The JWT middleware of gofiber/contrib records nothing, so its default
// is taken: text. A timeout answers with text when it gives up on the handler, and leaves an error that the handler
// returns in time to the app.
func (f *routeFacts) refusals(status string) (own []string, byApp bool) { //nolint:nonamedreturns // two results read better named
	for i := range f.links {
		link := &f.links[i]
		if refusalStatus[link.kind] != status || !f.chain.has(link.kind) {
			continue
		}
		mediaType := ""
		if link.kind == kindJWT {
			mediaType = fiber.MIMETextPlainCharsetUTF8
		} else if link.info != nil {
			mediaType = link.info.MediaType
		}
		if mediaType == "" || link.kind == kindTimeout {
			byApp = true
		}
		if mediaType != "" && !slices.Contains(own, mediaType) {
			own = append(own, mediaType)
		}
	}
	return own, byApp
}

// sourceLocations are the parameter locations of the sources that name one. The value of a form or of a custom
// extractor is not a parameter, and the path parameter of a route is documented by its pattern.
var sourceLocations = map[extractors.Source]ParamLocation{
	extractors.SourceHeader: ParamInHeader,
	extractors.SourceQuery:  ParamInQuery,
	extractors.SourceCookie: ParamInCookie,
}

// middlewareParameters are the parameters the recognized middleware on a route reads.
func middlewareParameters(method string, facts *routeFacts, cfg *Config) []RouteParameter {
	var parameters []RouteParameter
	add := func(parameter RouteParameter) {
		for i := range parameters {
			if known := &parameters[i]; known.In == parameter.In && known.Name == parameter.Name {
				known.Required = known.Required || parameter.Required // two instances read it
				return
			}
		}
		parameters = append(parameters, parameter)
	}
	// Any of the sources can hold the value, so one is required only when there is no other.
	addSources := func(sources []handlerinfo.Source, required bool, description string) {
		for _, source := range sources {
			if in, ok := sourceLocations[source.Kind]; ok && source.Key != "" {
				add(RouteParameter{
					Name: source.Key, In: in, Required: required && len(sources) == 1, Description: description,
					Schema: map[string]any{schemaKeyType: schemaTypeString},
				})
			}
		}
	}
	if !isSafeMethod(method) {
		for _, info := range facts.settings(kindCSRF) {
			addSources(csrfSources(cfg, info), true, "The CSRF token issued to the client")
		}
		for _, info := range facts.settings(kindIdempotency) {
			add(RouteParameter{
				Name:        cmp.Or(cfg.IdempotencyKeyHeader, info.Header, fiber.HeaderIdempotencyKey),
				In:          ParamInHeader,
				Required:    info.RequireKey,
				Description: "A key that makes a retried request replay the first response instead of running again",
				Schema:      map[string]any{schemaKeyType: schemaTypeString},
			})
		}
	}
	for _, info := range facts.settings(kindSession) {
		addSources(sessionSources(cfg, info), false, "The session ID, issued by an earlier response")
	}
	for _, info := range facts.settings(kindPaginate) {
		for _, parameter := range info.Parameters {
			add(RouteParameter{Name: parameter.Name, In: ParamInQuery, Description: parameter.Description, Schema: maps.Clone(parameter.Schema)})
		}
	}
	return parameters
}

// retirement is what the deprecation middleware in front of the route announce together: the date of each that is
// closest to the route, as an inner instance replaces the one of an outer, and the links of all.
func (f *routeFacts) retirement() handlerinfo.Info {
	var announced handlerinfo.Info
	for _, info := range f.settings(kindDeprecation) {
		if !info.Deprecation.IsZero() {
			announced.Deprecation = info.Deprecation
		}
		if !info.Sunset.IsZero() {
			announced.Sunset = info.Sunset
		}
		announced.Links = announced.Links || info.Links
	}
	return announced
}

// csrfSources are where a csrf middleware reads its token from: the header that Config names, else what it is configured
// with, else its default. One that checks where a request comes from needs no token.
func csrfSources(cfg *Config, info *handlerinfo.Info) []handlerinfo.Source {
	switch {
	case info.NoToken:
		return nil
	case cfg.CSRFHeader == "" && len(info.Sources) > 0:
		return info.Sources
	default:
		return []handlerinfo.Source{{Kind: extractors.SourceHeader, Key: cmp.Or(cfg.CSRFHeader, headerCSRFToken)}}
	}
}

// sessionSources are where a session middleware keeps the session ID: where Config.SessionLookup says, else where the
// middleware reads it from, else a "session_id" cookie.
func sessionSources(cfg *Config, info *handlerinfo.Info) []handlerinfo.Source {
	switch {
	case cfg.SessionLookup != nil && cfg.SessionLookup.In == locHeader:
		return []handlerinfo.Source{{Kind: extractors.SourceHeader, Key: cfg.SessionLookup.Name}}
	case cfg.SessionLookup != nil:
		return []handlerinfo.Source{{Kind: extractors.SourceCookie, Key: cfg.SessionLookup.Name}}
	case len(info.Sources) > 0:
		return info.Sources
	default:
		return []handlerinfo.Source{{Kind: extractors.SourceCookie, Key: "session_id"}}
	}
}

// sessionHeaders are the response headers that carry the session ID: Set-Cookie for a cookie and the header itself for
// a header. A session read from another source is not written back.
func sessionHeaders(cfg *Config, facts *routeFacts) []string {
	var headers []string
	for _, info := range facts.settings(kindSession) {
		for _, source := range sessionSources(cfg, info) {
			switch source.Kind {
			case extractors.SourceCookie:
				headers = append(headers, fiber.HeaderSetCookie)
			case extractors.SourceHeader:
				headers = append(headers, source.Key)
			default:
			}
		}
	}
	return headers
}

// The schemes of the Authorization header that have a security scheme of their own, and the types of a Security Scheme
// Object that recognized middleware uses.
const (
	schemeBearer     = "bearer"
	schemeBasic      = "basic"
	schemeTypeHTTP   = "http"
	schemeTypeAPIKey = "apiKey"
)

// credential is one way to present the key a keyauth middleware asks for: with a scheme of the Authorization header,
// in lower case, or as an API key in a header, a query parameter or a cookie.
type credential struct {
	scheme string // "" for an API key
	in     string
	name   string
}

// id tells credentials apart: the name of a header has no case.
func (c credential) id() credential {
	if c.in == locHeader {
		c.name = utilsstrings.ToLower(c.name)
	}
	return c
}

// object is the Security Scheme Object of a credential.
func (c credential) object() map[string]any {
	if c.scheme == "" {
		return map[string]any{schemaKeyType: schemeTypeAPIKey, "in": c.in, keyNameField: c.name}
	}
	return map[string]any{schemaKeyType: schemeTypeHTTP, "scheme": c.scheme}
}

// describedBy reports whether a Security Scheme Object that the config declares is that of the credential.
func (c credential) describedBy(object map[string]any) bool {
	field := func(key string) string {
		if v := reflect.ValueOf(object[key]); v.Kind() == reflect.String { // a ParamLocation is one too
			return v.String()
		}
		return ""
	}
	if c.scheme != "" {
		return field(schemaKeyType) == schemeTypeHTTP && utils.EqualFold(field("scheme"), c.scheme)
	}
	return field(schemaKeyType) == schemeTypeAPIKey && credential{in: field("in"), name: field(keyNameField)}.id() == c.id()
}

// credentialsOf lists the credentials a keyauth middleware takes, any of which lets a request in. OpenAPI has no scheme
// for the other sources, so for a key read only from those there is none.
func credentialsOf(info *handlerinfo.Info) []credential {
	if info == nil {
		return []credential{{scheme: schemeBearer}}
	}
	var credentials []credential
	for _, source := range info.Sources {
		found := credential{in: string(sourceLocations[source.Kind]), name: source.Key}
		if source.Kind == extractors.SourceAuthHeader {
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

// securityScheme is a Security Scheme Object under its name in the document.
type securityScheme struct {
	object map[string]any
	name   string
}

// securitySchemes collects the schemes recognized middleware asked for.
type securitySchemes struct {
	keyLookup *APIKeyLookup                 // Config.KeyAuthLookup, which describes every keyauth middleware
	given     map[string]any                // the schemes the config declares anywhere
	custom    map[string]any                // the schemes of the Config.Middleware entries in use
	declared  map[string]map[string]any     // the schemes of Fiber's own middleware in use, by name
	keys      map[credential]securityScheme // the schemes of the keys the keyauth middleware read, by the ID of each
	docs      []MiddlewareDoc
	keyBearer bool // a keyauth middleware takes the bearer token, so it need not be a JWT
}

func newSecuritySchemes(cfg *Config) *securitySchemes {
	given := make(map[string]any)
	for i := range slices.Backward(cfg.Middleware) { // the first entry to declare a name wins
		maps.Copy(given, cfg.Middleware[i].SecuritySchemes)
	}
	maps.Copy(given, stringKeyedEntries(cfg.Components["securitySchemes"]))
	maps.Copy(given, cfg.SecuritySchemes)
	return &securitySchemes{
		keyLookup: cfg.KeyAuthLookup, docs: cfg.Middleware, given: given,
		declared: make(map[string]map[string]any), keys: make(map[credential]securityScheme),
	}
}

// keyCredentials lists the credentials of a keyauth middleware, those of Config.KeyAuthLookup when it is set.
func (s *securitySchemes) keyCredentials(info *handlerinfo.Info) []credential {
	if s.keyLookup != nil {
		return []credential{{in: s.keyLookup.In, name: s.keyLookup.Name}}
	}
	return credentialsOf(info)
}

// nameKeys names the schemes of the keys that the keyauth middleware among links, those of all routes, read. A name
// then depends on the keys of the app and not on the order of its routes, so that no key takes the name of another.
func (s *securitySchemes) nameKeys(links []chainLink) {
	var found []credential
	apiKeys := make(map[credential]struct{})
	for i := range links {
		if links[i].kind != kindKeyAuth {
			continue
		}
		found = append(found, s.keyCredentials(links[i].info)...)
	}
	for _, c := range found {
		if c.scheme == "" {
			apiKeys[c.id()] = struct{}{}
		}
	}
	slices.SortFunc(found, func(a, b credential) int {
		return cmp.Or(cmp.Compare(a.scheme, b.scheme), cmp.Compare(a.name, b.name), cmp.Compare(a.in, b.in))
	})
	for _, c := range found {
		if _, named := s.keys[c.id()]; !named && c.scheme != schemeBearer && c.scheme != schemeBasic {
			s.keys[c.id()] = s.name(c, len(apiKeys) == 1)
		}
	}
}

// schemeOf returns the scheme of a credential.
func (s *securitySchemes) schemeOf(c credential) securityScheme {
	switch c.scheme {
	case schemeBearer:
		return securityScheme{name: securitySchemeBearer, object: c.object()}
	case schemeBasic:
		return securityScheme{name: securitySchemeBasic, object: c.object()}
	default:
		return s.keys[c.id()]
	}
}

// name returns the scheme of a key under a name of its own: as the config declares it, else after its scheme, or
// apiKeyAuth for the only API key of the app and after its header, parameter or cookie for one of several. A name that
// the config gives to something else is not taken.
func (s *securitySchemes) name(c credential, alone bool) securityScheme { //nolint:revive // flag-parameter: alone is a property of the key
	named := s.givenScheme(c)
	if named.name == "" {
		base := componentName(c.scheme) + "Auth"
		if c.scheme == "" {
			base = securitySchemeAPIKey
			if !alone || s.taken(base) {
				base += "_" + componentName(c.name)
			}
		}
		named = securityScheme{name: base, object: c.object()}
		for n := 2; s.taken(named.name); n++ {
			named.name = base + "_" + strconv.Itoa(n)
		}
	}
	return named
}

// givenScheme returns the scheme the config declares for a credential, or the zero one.
func (s *securitySchemes) givenScheme(c credential) securityScheme {
	for _, name := range sortedKeys(s.given) {
		if object, ok := asMap(s.given[name]); ok && c.describedBy(object) {
			return securityScheme{name: name, object: object}
		}
	}
	return securityScheme{}
}

// presents reports whether a request that meets one of the requirements of a route presents a key: one of the schemes
// they name is that of the key.
func (s *securitySchemes) presents(c credential, requirements []map[string][]string) bool {
	if known, ok := s.keys[c.id()]; ok && requires(requirements, known.name) {
		return true
	}
	for name := range s.given {
		if object, ok := asMap(s.given[name]); ok && c.describedBy(object) && requires(requirements, name) {
			return true
		}
	}
	return false
}

func requires(requirements []map[string][]string, scheme string) bool {
	return slices.ContainsFunc(requirements, func(requirement map[string][]string) bool {
		_, ok := requirement[scheme]
		return ok
	})
}

// taken reports whether a scheme of the config or of another key has the name.
func (s *securitySchemes) taken(name string) bool {
	if _, ok := s.given[name]; ok {
		return true
	}
	for _, known := range s.keys {
		if known.name == name {
			return true
		}
	}
	return false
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
				requirement[s.schemeOf(c).name] = []string{}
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
	scheme := s.schemeOf(c)
	s.declared[scheme.name] = scheme.object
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
