package openapi

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// The default headers of the csrf and cache middleware. Fiber has no constants for them.
const (
	headerCSRFToken   = "X-Csrf-Token" //nolint:gosec // G101: the name of a header, not a credential
	headerCacheStatus = "X-Cache"
)

// chainLink is a recognized middleware that a request to a route passes through, with the settings that its constructor
// recorded, or nil if it recorded none. A combine.Any group is a link too, of kindGroup. It has the links of each of its
// handlers, and a request only has to get past those of one handler.
type chainLink struct {
	info *handlerinfo.Info
	ways [][]chainLink
	kind middlewareKind
}

// flat returns links, with the links in each combine.Any group behind that of the group.
func flat(links []chainLink) []chainLink {
	var all []chainLink
	for _, link := range links {
		all = append(all, link)
		for _, way := range link.ways {
			all = append(all, flat(way)...)
		}
	}
	return all
}

// onEveryWay reports whether every request passes a middleware of a kind with the settings info, whichever handler of a
// combine.Any group lets it through.
func onEveryWay(links []chainLink, kind middlewareKind, info *handlerinfo.Info) bool {
	return slices.ContainsFunc(links, func(link chainLink) bool {
		if link.kind == kindGroup {
			return !slices.ContainsFunc(link.ways, func(way []chainLink) bool { return !onEveryWay(way, kind, info) })
		}
		return link.kind == kind && reflect.DeepEqual(link.info, info)
	})
}

// setOf returns the kinds of links.
func setOf(links []chainLink) middlewareSet {
	var set middlewareSet
	for i := range links {
		set.add(links[i].kind)
	}
	return set
}

// settings returns the settings of each middleware of a kind in front of the route, outermost first. A middleware that
// recorded nothing has zero settings. If the kind is not documented for the route, there are none.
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

// anySetting reports whether the settings of any middleware of a kind in front of the route satisfy is.
func (f *routeFacts) anySetting(kind middlewareKind, is func(info *handlerinfo.Info) bool) bool {
	return slices.ContainsFunc(f.settings(kind), is)
}

// headerNames returns the headers that the middleware of a kind uses. That is the header that Config names, or else the
// one each middleware is configured with, or else the default.
func (f *routeFacts) headerNames(kind middlewareKind, configured, fallback string) []string {
	var names []string
	for _, info := range f.settings(kind) {
		if name := cmp.Or(configured, info.Header, fallback); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// refusalStatus is the status with which each middleware refuses requests, for the middleware that can write its
// refusals itself. The app's error handler never sees those.
var refusalStatus = map[middlewareKind]string{
	kindKeyAuth: "401", kindBasicAuth: "401", kindJWT: "401", kindLimiter: "429", kindTimeout: "503",
}

// refusals returns the media types of the refusals with a status that middleware in front of the route writes itself,
// and whether any middleware leaves that to the app. The JWT middleware of gofiber/contrib records nothing, so its
// default is assumed, which is text. A timeout writes text when it gives up on the handler, and leaves a timeout error
// that the handler returns in time to the app.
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

// sourceLocations are the parameter locations of the sources that have one. A form value and the value of a custom
// extractor are not parameters, and a path parameter is documented by the pattern of the route.
var sourceLocations = map[extractors.Source]ParamLocation{
	extractors.SourceHeader: ParamInHeader,
	extractors.SourceQuery:  ParamInQuery,
	extractors.SourceCookie: ParamInCookie,
}

// middlewareParameters returns the parameters that the recognized middleware on a route reads.
func middlewareParameters(method string, facts *routeFacts, cfg *Config) []RouteParameter {
	var parameters []RouteParameter
	add := func(parameter RouteParameter) {
		for i := range parameters {
			if known := &parameters[i]; parameterIdentity(known.In, known.Name) == parameterIdentity(parameter.In, parameter.Name) {
				known.Required = known.Required || parameter.Required // two instances read it
				return
			}
		}
		parameters = append(parameters, parameter)
	}
	// Any of the sources can hold the value, so a source is only required if it is the only one.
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
			addSources(csrfSources(cfg, info), onEveryWay(facts.grouped, kindCSRF, info), "The CSRF token issued to the client")
		}
		for _, info := range facts.settings(kindIdempotency) {
			add(RouteParameter{
				Name:        cmp.Or(cfg.IdempotencyKeyHeader, info.Header, fiber.HeaderIdempotencyKey),
				In:          ParamInHeader,
				Required:    info.RequireKey && onEveryWay(facts.grouped, kindIdempotency, info),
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

// documents reports whether parameters has one with a location and name. With object, a name with a key in brackets
// also matches the parameter in front of the bracket.
func documents(parameters []RouteParameter, in ParamLocation, name string, object bool) bool { //nolint:revive // flag-parameter: object is a property of the location
	identity := parameterIdentity(in, name)
	base, _, nested := strings.Cut(name, "[")
	return slices.ContainsFunc(parameters, func(p RouteParameter) bool {
		known := parameterIdentity(effectiveLocation(p.In), p.Name)
		return known == identity || (object && nested && known == parameterIdentity(in, base))
	})
}

// retirement returns what the deprecation middleware in front of the route announces. For each date, the instance
// closest to the route counts, because an inner instance overwrites the header of an outer one. The links of all
// instances add up.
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

// csrfSources returns where a csrf middleware reads its token from. That is the header that Config names, or else what
// the middleware is configured with, or else its default. A middleware that checks the origin of a request needs no
// token.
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

// sessionSources returns where a session middleware keeps the session ID. That is where Config.SessionLookup says, or
// else where the middleware reads it from, or else a "session_id" cookie.
func sessionSources(cfg *Config, info *handlerinfo.Info) []handlerinfo.Source {
	switch {
	case cfg.SessionLookup != nil && cfg.SessionLookup.In == locHeader:
		return []handlerinfo.Source{{Kind: extractors.SourceHeader, Key: cfg.SessionLookup.Name}}
	case cfg.SessionLookup != nil:
		return []handlerinfo.Source{{Kind: extractors.SourceCookie, Key: cfg.SessionLookup.Name}}
	case info.SessionSources != nil:
		return info.SessionSources()
	default:
		return []handlerinfo.Source{{Kind: extractors.SourceCookie, Key: "session_id"}}
	}
}

// sessionHeaders returns the response headers that carry the session ID: Set-Cookie for a cookie, and the header itself
// for a header. A session ID from another source is not sent back.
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

// The schemes of the Authorization header that have a fixed security scheme, and the types of the Security Scheme
// Objects that recognized middleware uses.
const (
	schemeBearer     = "bearer"
	schemeBasic      = "basic"
	schemeTypeHTTP   = "http"
	schemeTypeAPIKey = "apiKey"
)

// credential is one way to present the key that a keyauth middleware asks for: with a scheme of the Authorization
// header, which is stored in lower case, or as an API key in a header, a query parameter or a cookie.
type credential struct {
	scheme string // "" for an API key
	in     string
	name   string
}

// id returns the credential in the form that tells it apart from others. Header names are case-insensitive.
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

// describedBy reports whether a Security Scheme Object that the config declares describes the credential.
func (c credential) describedBy(object map[string]any) bool {
	field := func(key string) string {
		if v := reflect.ValueOf(object[key]); v.Kind() == reflect.String { // this includes a ParamLocation
			return v.String()
		}
		return ""
	}
	if c.scheme != "" {
		return field(schemaKeyType) == schemeTypeHTTP && utils.EqualFold(field("scheme"), c.scheme)
	}
	return field(schemaKeyType) == schemeTypeAPIKey && credential{in: field("in"), name: field(keyNameField)}.id() == c.id()
}

// credentialsOf lists the credentials that a keyauth middleware accepts. Any one of them is enough. OpenAPI has no
// scheme for other sources, so the list is empty for a key that is only read from those.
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
	keys      map[credential]securityScheme // the schemes of the keys that keyauth middleware reads, by credential id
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

// keyCredentials lists the credentials of a keyauth middleware, or the one of Config.KeyAuthLookup if it is set.
func (s *securitySchemes) keyCredentials(info *handlerinfo.Info) []credential {
	if s.keyLookup != nil {
		return []credential{{in: s.keyLookup.In, name: s.keyLookup.Name}}
	}
	return credentialsOf(info)
}

// nameKeys names the schemes of the keys that the keyauth middleware among links reads. links are those of all routes,
// so a name depends on the keys of the app and not on the order of its routes, and no key can take the name of another.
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

// name returns the scheme of a key under a unique name. If the config declares a scheme for the key, that one is used.
// Otherwise a key is named after its scheme of the Authorization header. The only API key of an app is called
// apiKeyAuth, and with several API keys each is named after its header, parameter or cookie. Names that the config uses
// for something else are skipped.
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

// givenScheme returns the scheme that the config declares for a credential, or a zero one.
func (s *securitySchemes) givenScheme(c credential) securityScheme {
	for _, name := range sortedKeys(s.given) {
		if object, ok := asMap(s.given[name]); ok && c.describedBy(object) {
			return securityScheme{name: name, object: object}
		}
	}
	return securityScheme{}
}

// presents reports whether one of the requirements of a route names the scheme of a credential, so that a request that
// meets it presents the credential.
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

// requirements returns the security requirements of the authentication middleware on a route. Meeting any one of them
// lets a request in, and each has a scheme for every such middleware. It is nil if there is none. In a combine.Any
// group, a handler without a requirement is left out, since the document cannot tell which requests it lets through.
func (s *securitySchemes) requirements(chain middlewareSet, links []chainLink) []map[string][]string {
	every := map[string][]string{}
	direct := chain & setOf(links) // what is on the route itself, and not in a group
	if direct.has(kindJWT) {
		every[securitySchemeBearer] = []string{}
	}
	if direct.has(kindBasicAuth) {
		every[securitySchemeBasic] = []string{}
	}
	for i := range s.docs {
		if direct.has(kindCustom + middlewareKind(i)) {
			for name, scopes := range s.docs[i].Security {
				every[name] = slices.Clone(scopes)
			}
		}
	}
	alternatives := []map[string][]string{every}
	for _, link := range links {
		var choices []map[string][]string // any one of them gets a request past link
		for _, way := range link.ways {
			choices = append(choices, s.requirements(chain, way)...)
		}
		if link.kind == kindKeyAuth && chain.has(kindKeyAuth) {
			for _, c := range s.keyCredentials(link.info) {
				choices = append(choices, map[string][]string{s.schemeOf(c).name: {}})
			}
		}
		if len(choices) == 0 {
			continue
		}
		var next []map[string][]string
		for _, alternative := range alternatives {
			for _, choice := range choices {
				requirement := maps.Clone(alternative)
				maps.Copy(requirement, choice)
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

// use records the schemes that an operation of the document refers to.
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

// declarations returns the schemes in use by name, or nil if there are none.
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
