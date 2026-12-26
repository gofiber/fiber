package openapi

import (
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
	"github.com/gofiber/utils/v2"
)

const (
	securitySchemeBearer = "bearerAuth"
	securitySchemeBasic  = "basicAuth"
	securitySchemeAPIKey = "apiKeyAuth"
)

const (
	kindKeyAuth middlewareKind = iota
	kindBasicAuth
	kindJWT
	kindCSRF
	kindRequestID
	kindLimiter
	kindETag
	kindCache
	kindTimeout
	kindIdempotency
	kindResponseTime
	kindCORS
	kindCompress
	kindRecover
	kindSession
	kindHealthcheck
	kindEarlyData
	kindIPFilter
	// kindCustom is the kind of the first Config.Middleware entry, the next one of the second, and so on.
	kindCustom
)

// maxCustomMiddleware is how many entries of Config.Middleware a middlewareSet can hold.
const maxCustomMiddleware = 64 - int(kindCustom)

// middlewareNames are the names Config.InferMiddleware receives, by kind.
var middlewareNames = [...]string{
	kindKeyAuth:      MiddlewareKeyAuth,
	kindBasicAuth:    MiddlewareBasicAuth,
	kindJWT:          MiddlewareJWT,
	kindCSRF:         MiddlewareCSRF,
	kindRequestID:    MiddlewareRequestID,
	kindLimiter:      MiddlewareLimiter,
	kindETag:         MiddlewareETag,
	kindCache:        MiddlewareCache,
	kindTimeout:      MiddlewareTimeout,
	kindIdempotency:  MiddlewareIdempotency,
	kindResponseTime: MiddlewareResponseTime,
	kindCORS:         MiddlewareCORS,
	kindCompress:     MiddlewareCompress,
	kindRecover:      MiddlewareRecover,
	kindSession:      MiddlewareSession,
	kindHealthcheck:  MiddlewareHealthcheck,
	kindEarlyData:    MiddlewareEarlyData,
	kindIPFilter:     MiddlewareIPFilter,
}

const authMiddleware middlewareSet = 1<<kindKeyAuth | 1<<kindBasicAuth | 1<<kindJWT

var fiberMiddlewareDirs = [...]struct {
	dir  string
	kind middlewareKind
}{
	{"keyauth", kindKeyAuth},
	{"basicauth", kindBasicAuth},
	{"csrf", kindCSRF},
	{"requestid", kindRequestID},
	{"limiter", kindLimiter},
	{"etag", kindETag},
	{"cache", kindCache},
	{"timeout", kindTimeout},
	{"idempotency", kindIdempotency},
	{"responsetime", kindResponseTime},
	{"cors", kindCORS},
	{"compress", kindCompress},
	{"recover", kindRecover},
	{"session", kindSession},
	{"healthcheck", kindHealthcheck},
	{"earlydata", kindEarlyData},
	{"ipfilter", kindIPFilter},
}

// contribMiddleware matches gofiber/contrib middleware by source path fragment (contrib/v3/jwt; the unversioned jwt is v2).
var contribMiddleware = [...]struct {
	dir  string
	kind middlewareKind
}{
	{"/gofiber/contrib/v3/jwt@", kindJWT},
	{"/gofiber/contrib/v3/jwt/", kindJWT},
}

// fiberRoot is the directory of Fiber's own source, so only its middleware is matched.
var fiberRoot = sync.OnceValue(func() string {
	fn := runtime.FuncForPC(reflect.ValueOf(fiber.New).Pointer())
	if fn == nil {
		return ""
	}
	file, _ := fn.FileLine(fn.Entry())
	file = filepath.ToSlash(file)
	return file[:max(strings.LastIndexByte(file, '/'), 0)]
})

// fiberMiddlewarePrefixes holds the source path prefix of each fiberMiddlewareDirs entry.
var fiberMiddlewarePrefixes = sync.OnceValue(func() []string {
	root := fiberRoot()
	if root == "" {
		return nil
	}
	prefixes := make([]string, len(fiberMiddlewareDirs))
	for i := range fiberMiddlewareDirs {
		prefixes[i] = root + "/middleware/" + fiberMiddlewareDirs[i].dir + "/"
	}
	return prefixes
})

type middlewareKind uint8

type middlewareSet uint64

func (s middlewareSet) has(kind middlewareKind) bool { return s&(1<<kind) != 0 }

func (s *middlewareSet) add(kind middlewareKind) { *s |= 1 << kind }

// middlewareInFile reports which recognized middleware a source file belongs to, by file because an inlined New names its closure after the caller.
func middlewareInFile(file string) middlewareSet {
	var set middlewareSet
	file = filepath.ToSlash(file)
	for i, prefix := range fiberMiddlewarePrefixes() {
		if strings.HasPrefix(file, prefix) {
			set.add(fiberMiddlewareDirs[i].kind)
		}
	}
	for i := range contribMiddleware {
		if strings.Contains(file, contribMiddleware[i].dir) {
			set.add(contribMiddleware[i].kind)
		}
	}
	return set
}

// middlewareChain is the recognized middleware on the way to a route's handler.
type middlewareChain struct {
	groups [][]middlewareChain // for each combine.Any group, the chain of each of its handlers
	set    middlewareSet       // all of the middleware, including that in the groups
	always middlewareSet       // the middleware that every request passes, whichever handler of a group lets it through
}

// join appends next to the chain.
func (c *middlewareChain) join(next *middlewareChain) {
	c.groups = append(c.groups, next.groups...)
	c.set |= next.set
	c.always |= next.always
}

// ways returns the ways to authenticate that get a request through the chain, each as the middleware of auth that the
// request has to pass. There is one way without a combine.Any group, and one for each handler of a group. A handler
// without any middleware of auth is left out, since the document cannot tell which requests it lets through.
func (c *middlewareChain) ways(auth middlewareSet) []middlewareSet {
	ways := []middlewareSet{c.always & auth}
	for _, group := range c.groups {
		var through []middlewareSet
		for i := range group {
			for _, way := range group[i].ways(auth) {
				if way != 0 {
					through = appendWay(through, way)
				}
			}
		}
		if len(through) == 0 {
			continue
		}
		var both []middlewareSet
		for _, way := range ways {
			for _, next := range through {
				both = appendWay(both, way|next)
			}
		}
		ways = both
	}
	return ways
}

// appendWay appends way unless ways has it already. Each further group of a route would multiply the duplicates.
func appendWay(ways []middlewareSet, way middlewareSet) []middlewareSet {
	if slices.Contains(ways, way) {
		return ways
	}
	return append(ways, way)
}

// handlerMiddleware reports the recognized middleware among handlers, including the handlers in a group of
// middleware/combine. It recognizes Fiber's own by the file they were compiled from, and the ones of Config.Middleware
// by the code of their constructor.
func handlerMiddleware(handlers []fiber.Handler, custom map[codeSite]middlewareKind) middlewareChain {
	var chain middlewareChain
	for _, handler := range handlers {
		if handler == nil {
			continue
		}
		fn := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
		if fn == nil {
			continue
		}
		file, line := fn.FileLine(fn.Entry())
		file = filepath.ToSlash(file)
		if group, ok := groupOf(handler, file); ok {
			chain.addGroup(group, custom)
			continue
		}
		var set middlewareSet
		if kind, ok := custom[codeSite{file: file, line: line}]; ok {
			set.add(kind)
		} else if strings.Contains(fn.Name(), ".New") {
			set = middlewareInFile(file)
		}
		chain.set |= set
		chain.always |= set
	}
	return chain
}

// addGroup appends a group of middleware/combine to the chain.
func (c *middlewareChain) addGroup(group *handlergroup.Group, custom map[codeSite]middlewareKind) {
	if !group.Any {
		all := handlerMiddleware(group.Handlers, custom)
		c.join(&all)
		return
	}
	members := make([]middlewareChain, len(group.Handlers))
	always := ^middlewareSet(0)
	for i := range group.Handlers {
		members[i] = handlerMiddleware(group.Handlers[i:i+1], custom)
		c.set |= members[i].set
		always &= members[i].always
	}
	c.always |= always
	c.groups = append(c.groups, members)
}

// groupOf returns the group of middleware/combine that handler is, going by the file it was compiled from. It returns
// false for any other handler.
func groupOf(handler fiber.Handler, file string) (*handlergroup.Group, bool) {
	root := fiberRoot()
	if root == "" || file != root+"/middleware/combine/combine.go" {
		return nil, false
	}
	group := new(handlergroup.Group)
	return group, handler(group) == nil
}

// codeSite is where a function was written. A handler is identified by it rather than by its code pointer,
// as a constructor inlined into its caller gets a copy of its closure for each call site.
type codeSite struct {
	file string
	line int
}

// siteOf returns where the code of a handler was written.
func siteOf(handler fiber.Handler) codeSite {
	fn := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
	if fn == nil {
		return codeSite{}
	}
	file, line := fn.FileLine(fn.Entry())
	return codeSite{file: filepath.ToSlash(file), line: line}
}

type coveringMiddleware struct {
	prefix  string
	domain  string
	learned []bindDoc // the binds LearnBindings learned for the Use route
	chain   middlewareChain
}

// covers reports whether the Use route this entry stands for sits in front of the route on the given host.
func (cover *coveringMiddleware) covers(route *fiber.Route, host string, equal segmentEqual) bool {
	return hostCovers(cover.domain, host) && coversRoute(cover.prefix, route.Path, equal)
}

// coveringBinds returns the binds learned for the Use routes that cover the route, in registration order.
func coveringBinds(covering []coveringMiddleware, route *fiber.Route, equal segmentEqual) []bindDoc {
	host, _ := effectiveHost(route.Domains())
	var learned []bindDoc
	for i := range covering {
		if cover := &covering[i]; len(cover.learned) > 0 && cover.covers(route, host, equal) {
			learned = append(learned, cover.learned...)
		}
	}
	return learned
}

// coversRoute reports whether every request the route can answer passes through a Use route with the given prefix.
// Parameter and optional prefix segments are not claimed where they might not match.
func coversRoute(prefix, path string, equal segmentEqual) bool {
	prefix = utils.TrimRight(prefix, '/')
	if prefix == "" {
		return true
	}
	prefixRest := strings.TrimPrefix(prefix, "/")
	pathRest := strings.TrimPrefix(utils.TrimRight(path, '/'), "/")
	pathDone := false
	for {
		segment, nextPrefix, more := utils.CutByte(prefixRest, '/')
		kind, tokens := classifySegment(segment)
		switch {
		case kind == segmentGreedy && !more:
			// A literal beside the wildcard ("prefix*") must match too, so only a bare wildcard is claimed: "*"
			// matches any remainder, "+" only one the route guarantees is not empty.
			return segment == "*" || (segment == "+" && !pathDone && nonEmptyRest(pathRest))
		case kind == segmentGreedy:
			return !pathDone && greedyCovers(segment, nextPrefix, pathRest, equal)
		case kind == segmentOptional, pathDone:
			return false
		}

		var pathSegment string
		var found bool
		pathSegment, pathRest, found = utils.CutByte(pathRest, '/')
		pathDone = !found
		if strings.HasPrefix(tokens, ":") {
			if !paramSegmentCovers(segment, pathSegment) {
				return false
			}
		} else if routeTokens(pathSegment) != pathSegment || !equal(fiber.RemoveEscapeChar(segment), fiber.RemoveEscapeChar(pathSegment)) {
			return false
		}
		if !more {
			return true
		}
		prefixRest = nextPrefix
	}
}

// nonEmptyRest reports whether every request the rest of a route answers has a non-empty remainder there:
// its first segment is a literal, a required parameter or a "+" wildcard.
func nonEmptyRest(pathRest string) bool {
	segment, _, _ := utils.CutByte(pathRest, '/')
	if segment == "" {
		return false
	}
	switch kind, _ := classifySegment(segment); kind {
	case segmentLiteral, segmentParam:
		return true
	case segmentGreedy:
		return greedyMarker(segment) == plusMarker
	default:
		return false
	}
}

// greedyCovers reports whether a greedy prefix segment followed by more prefix segments covers the rest of a route:
// the segment, a bare "*" or "+", stands for one or more of the route's literal or parameter segments, after which
// the remaining prefix must cover what is left of the route. The router may bind the wildcard so that a parameter
// after it no longer matches, so only a literal rest of the prefix is claimed; a partly literal greedy segment is not.
func greedyCovers(segment, prefixRest, pathRest string, equal segmentEqual) bool {
	if segment != "*" && segment != "+" {
		return false
	}
	for rest := range strings.SplitSeq(prefixRest, "/") {
		if kind, _ := classifySegment(rest); rest == "" || kind != segmentLiteral {
			return false
		}
	}
	for pathRest != "" {
		var pathSegment string
		pathSegment, pathRest, _ = utils.CutByte(pathRest, '/')
		if kind, _ := classifySegment(pathSegment); pathSegment == "" || (kind != segmentLiteral && kind != segmentParam) {
			return false
		}
		if pathRest != "" && coversRoute("/"+prefixRest, "/"+pathRest, equal) {
			return true
		}
	}
	return false
}

// paramSegmentCovers reports whether a parameter prefix segment is passed by every request the route segment answers;
// a constraint is covered only by the same constraint. A compound segment (":name.json", ":a-:b") also needs its
// literal parts, so it covers only the identical route segment.
func paramSegmentCovers(prefixSegment, routeSegment string) bool {
	if routeSegment == "" {
		return false
	}
	if !plainParamSegment(prefixSegment) {
		return prefixSegment == routeSegment
	}
	kind, _ := classifySegment(routeSegment)
	if kind == segmentOptional || kind == segmentGreedy {
		return false
	}
	constraint := func(segment string) string {
		if i := strings.IndexByte(segment, '<'); i >= 0 {
			return segment[i:]
		}
		return ""
	}
	want := constraint(prefixSegment)
	if want == "" {
		return true
	}
	if kind == segmentParam {
		return constraint(routeSegment) == want
	}
	return literalSatisfies(want, routeSegment)
}

// plainParamSegment reports whether a segment is a single ":name" placeholder, optionally constrained, with no
// literal text around it.
func plainParamSegment(segment string) bool {
	// An escaped byte is literal text (":name\.json" needs ".json"), which routeTokens drops with its escape.
	for i := 0; i < len(segment); i++ {
		switch segment[i] {
		case constraintEscapeChar:
			return false
		case constraintSpanStart:
			_, next := scanConstraintSpan(segment, i)
			i = next - 1
		default:
		}
	}
	tokens := routeTokens(segment)
	if len(tokens) < 2 || tokens[0] != ':' {
		return false
	}
	for i := 1; i < len(tokens); i++ {
		if parameterEnd[tokens[i]] || tokens[i] == ':' || tokens[i] == '\\' {
			return false
		}
	}
	return true
}

// literalSatisfies reports whether a literal route segment passes a constraint, judged as the router does.
func literalSatisfies(constraint, literal string) bool {
	if literal == "" {
		return false
	}
	switch constraint {
	case "<int>":
		// As intConstraintType: utils.ParseInt, then the value must fit the platform's int.
		n, err := utils.ParseInt(literal)
		return err == nil && int64(int(n)) == n
	case "<alpha>":
		return strings.Trim(literal, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
	case "<bool>":
		_, err := strconv.ParseBool(literal)
		return err == nil
	default:
		return false
	}
}

func middlewareOn(covering []coveringMiddleware, route *fiber.Route, policy *routePolicy) middlewareChain {
	var chain middlewareChain
	host, _ := effectiveHost(route.Domains())
	for i := range covering {
		if cover := &covering[i]; cover.covers(route, host, policy.equal) {
			chain.join(&cover.chain)
		}
	}
	own := handlerMiddleware(route.InnerHandlers(), policy.custom)
	chain.join(&own)
	if policy.infer != nil && chain.set != 0 {
		for kind := range middlewareKind(64) {
			if !chain.set.has(kind) {
				continue
			}
			if name := policy.middlewareName(kind); name != "" && !policy.infer(route, name) {
				chain.set &^= 1 << kind
			}
		}
	}
	return chain
}

// securitySchemes collects the schemes recognized middleware asked for.
type securitySchemes struct {
	keyLookup *APIKeyLookup // where keyauth reads its key from; nil documents a bearer token
	custom    map[string]any
	docs      []MiddlewareDoc
	bearer    bool
	basic     bool
	apiKey    bool
	jwtOnly   bool
}

func newSecuritySchemes(cfg *Config) *securitySchemes {
	return &securitySchemes{jwtOnly: true, keyLookup: cfg.KeyAuthLookup, docs: cfg.Middleware}
}

// keyAuthIsBearer reports whether the keyauth middleware is documented as a bearer token.
func (s *securitySchemes) keyAuthIsBearer() bool { return s.keyLookup == nil }

// requirements returns the requirement of each way through a route's middleware, without duplicates. It returns nil if
// none of them asks for authentication.
func (s *securitySchemes) requirements(ways []middlewareSet) []map[string][]string {
	var requirements []map[string][]string
	for _, way := range ways {
		requirement := s.requirement(way)
		known := func(other map[string][]string) bool { return maps.EqualFunc(other, requirement, slices.Equal) }
		if requirement != nil && !slices.ContainsFunc(requirements, known) {
			requirements = append(requirements, requirement)
		}
	}
	return requirements
}

func (s *securitySchemes) requirement(set middlewareSet) map[string][]string {
	requirement := map[string][]string{}
	if set.has(kindJWT) || (set.has(kindKeyAuth) && s.keyAuthIsBearer()) {
		requirement[securitySchemeBearer] = []string{}
	}
	if set.has(kindKeyAuth) && !s.keyAuthIsBearer() {
		requirement[securitySchemeAPIKey] = []string{}
	}
	if set.has(kindBasicAuth) {
		requirement[securitySchemeBasic] = []string{}
	}
	for i := range s.docs {
		if set.has(kindCustom + middlewareKind(i)) {
			for name, scopes := range s.docs[i].Security {
				requirement[name] = slices.Clone(scopes)
			}
		}
	}
	if len(requirement) == 0 {
		return nil
	}
	return requirement
}

// use records the schemes an operation that made it into the document refers to.
func (s *securitySchemes) use(set middlewareSet) {
	if set.has(kindJWT) || (set.has(kindKeyAuth) && s.keyAuthIsBearer()) {
		s.bearer = true
		if set.has(kindKeyAuth) && s.keyAuthIsBearer() {
			s.jwtOnly = false
		}
	}
	if set.has(kindKeyAuth) && !s.keyAuthIsBearer() {
		s.apiKey = true
	}
	if set.has(kindBasicAuth) {
		s.basic = true
	}
	for i := range s.docs {
		if !set.has(kindCustom + middlewareKind(i)) {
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

func (s *securitySchemes) declarations() map[string]any {
	if s == nil {
		return nil
	}
	schemes := make(map[string]any, 3+len(s.custom))
	maps.Copy(schemes, s.custom)
	if s.bearer {
		bearer := map[string]any{schemaKeyType: "http", "scheme": "bearer"}
		if s.jwtOnly {
			bearer["bearerFormat"] = "JWT"
		}
		schemes[securitySchemeBearer] = bearer
	}
	if s.apiKey {
		schemes[securitySchemeAPIKey] = map[string]any{schemaKeyType: "apiKey", "in": s.keyLookup.In, keyNameField: s.keyLookup.Name}
	}
	if s.basic {
		schemes[securitySchemeBasic] = map[string]any{schemaKeyType: "http", "scheme": "basic"}
	}
	if len(schemes) == 0 {
		return nil
	}
	return schemes
}

func isSafeMethod(method string) bool {
	switch method {
	case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions, fiber.MethodTrace, fiber.MethodQuery:
		return true
	default:
		return false
	}
}

func headerObject(description, schemaType string) map[string]any {
	header := map[string]any{"schema": map[string]any{schemaKeyType: schemaType}}
	if description != "" {
		header["description"] = description
	}
	return header
}

// addHeader adds an inferred response header unless the response already declares it; header names are
// case-insensitive, so a declared "x-request-id" keeps its own key and schema over an inferred "X-Request-ID".
func addHeader(resp *response, name string, header map[string]any) {
	for declared := range resp.Headers {
		if utils.EqualFold(declared, name) {
			return
		}
	}
	if resp.Headers == nil {
		resp.Headers = make(map[string]any)
	}
	resp.Headers[name] = header
}

func errorResponse(description string, cfg *Config, reg *schemaRegistry) response {
	resp := response{Description: description}
	if cfg.ErrorProduces != "" {
		resp.Content = map[string]map[string]any{
			cfg.ErrorProduces: contentEntry(&RouteMediaType{Schema: cfg.ErrorSchema}, reg),
		}
	}
	return resp
}

// applyErrorSchema gives a declared error response that documents no body the error media type and schema
// of the config, as the responses the app's error handler writes have.
func applyErrorSchema(responses map[string]response, declared map[string]RouteResponse, cfg *Config, reg *schemaRegistry) {
	if cfg.ErrorSchema == nil || cfg.ErrorProduces == "" {
		return
	}
	for code := range declared {
		status, err := strconv.Atoi(code)
		if err != nil || status < 400 {
			continue
		}
		resp := declared[code]
		if resp.Schema != nil || resp.SchemaRef != "" || resp.Example != nil || len(resp.Examples) > 0 ||
			len(resp.Content) > 0 || len(resp.MediaTypes) > 0 {
			continue
		}
		merged := responses[code]
		merged.Content = errorResponse("", cfg, reg).Content
		responses[code] = merged
	}
}

// applyMiddlewareResponses adds the responses and headers recognized middleware writes; declared responses only gain
// missing headers. For a status, the route's own response wins, then one of Config.Middleware, then the built-in one.
// The Config.Middleware entries in authReplaced leave out their 401 and 403, which the route's explicit security replaced.
func applyMiddlewareResponses(responses map[string]response, method string, set, authReplaced middlewareSet, cfg *Config, reg *schemaRegistry) {
	readsOnly := method == fiber.MethodGet || method == fiber.MethodHead
	addError := func(status, description string) {
		if _, ok := responses[status]; !ok {
			responses[status] = errorResponse(description, cfg, reg)
		}
	}
	// Config.Middleware responses come before the built-in ones, so a status both document is the custom one.
	for i := range cfg.Middleware {
		if !set.has(kindCustom + middlewareKind(i)) {
			continue
		}
		replaced := authReplaced.has(kindCustom + middlewareKind(i))
		declared := make(map[string]RouteResponse, len(cfg.Middleware[i].Responses))
		for status, resp := range cfg.Middleware[i].Responses {
			if replaced && (status == fiber.StatusUnauthorized || status == fiber.StatusForbidden) {
				continue
			}
			key := keyDefault
			if status != 0 {
				key = utils.FormatInt(int64(status))
			}
			declared[key] = resp
		}
		for key, resp := range convertRouteResponses(declared, cfg.DefaultProduces, reg) {
			if _, ok := responses[key]; !ok {
				responses[key] = resp
			}
		}
	}
	if set.has(kindKeyAuth) || set.has(kindBasicAuth) || set.has(kindJWT) {
		addError("401", "Unauthorized")
		resp := responses["401"]
		addHeader(&resp, fiber.HeaderWWWAuthenticate, headerObject("The authentication challenge", schemaTypeString))
		responses["401"] = resp
	}
	if set.has(kindCSRF) && !isSafeMethod(method) {
		addError("403", "Forbidden")
	}
	if set.has(kindIPFilter) {
		addError("403", "Forbidden")
	}
	if set.has(kindLimiter) {
		addError("429", "Too Many Requests")
		if !cfg.DisableRateLimitHeaders {
			resp := responses["429"]
			addHeader(&resp, fiber.HeaderRetryAfter, headerObject("Seconds until the limit resets", schemaTypeInteger))
			responses["429"] = resp
		}
	}
	if set.has(kindETag) && readsOnly {
		if _, ok := responses["304"]; !ok {
			responses["304"] = response{Description: "Not Modified"}
		}
	}
	if set.has(kindTimeout) {
		addError("503", "Service Unavailable")
	}
	if set.has(kindRecover) {
		addError("500", "Internal Server Error")
	}
	// An early-data request is let through only for a safe method, and answered with 425 Too Early otherwise.
	if set.has(kindEarlyData) && !isSafeMethod(method) {
		addError("425", "Too Early")
	}

	for status, resp := range responses {
		if set.has(kindRequestID) {
			addHeader(&resp, cfg.RequestIDHeader, headerObject("The request identifier", schemaTypeString))
		}
		success := len(status) == 3 && status[0] == '2'
		// The limiter reports its window only on the responses it lets through.
		if set.has(kindLimiter) && !cfg.DisableRateLimitHeaders && success {
			addHeader(&resp, cfg.RateLimitHeaders.Limit, headerObject("Requests allowed per window", schemaTypeInteger))
			addHeader(&resp, cfg.RateLimitHeaders.Remaining, headerObject("Requests left in the window", schemaTypeInteger))
			addHeader(&resp, cfg.RateLimitHeaders.Reset, headerObject("Seconds until the window resets", schemaTypeInteger))
		}
		if set.has(kindETag) && (status == "200" || (status == "304" && readsOnly)) {
			addHeader(&resp, fiber.HeaderETag, headerObject("The entity tag of the response", schemaTypeString))
		}
		if set.has(kindSession) {
			addHeader(&resp, sessionResponseHeader(cfg), headerObject("The session ID, set when the session is created or changed", schemaTypeString))
		}
		if set.has(kindResponseTime) {
			addHeader(&resp, cfg.ResponseTimeHeader, headerObject("How long the request took to handle", schemaTypeString))
		}
		if set.has(kindCORS) {
			addHeader(&resp, fiber.HeaderAccessControlAllowOrigin, headerObject("The origin the CORS policy allows, set when the request names one", schemaTypeString))
		}
		if set.has(kindCompress) && success && status != "204" && status != "205" {
			addHeader(&resp, fiber.HeaderContentEncoding, headerObject("The encoding the response body was compressed with, when the client accepts one", schemaTypeString))
		}
		for i := range cfg.Middleware {
			if set.has(kindCustom + middlewareKind(i)) {
				for name, header := range cfg.Middleware[i].ResponseHeaders {
					addHeader(&resp, name, headerValue(header))
				}
			}
		}
		// The cache reports its status on every response the handler produced, but not on earlier middleware's.
		if set.has(kindCache) && status != "401" && status != "403" && status != "429" {
			addHeader(&resp, cfg.CacheHeader, headerObject("Whether the response was served from cache", schemaTypeString))
		}
		responses[status] = resp
	}
}

// headerValue is a response header of Config.Middleware as the document carries it: a map is the Header Object
// itself, and a bare string is its description.
func headerValue(header any) map[string]any {
	if object, ok := asMap(header); ok {
		return object
	}
	description, _ := header.(string) //nolint:errcheck // anything else documents a header without a description
	return headerObject(description, schemaTypeString)
}

// sessionLookup is where the session middleware keeps the session ID: a "session_id" cookie unless configured.
func sessionLookup(cfg *Config) APIKeyLookup {
	if cfg.SessionLookup != nil {
		return *cfg.SessionLookup
	}
	return APIKeyLookup{In: locCookie, Name: "session_id"}
}

// sessionResponseHeader is the response header that carries the session ID: Set-Cookie for a cookie.
func sessionResponseHeader(cfg *Config) string {
	if lookup := sessionLookup(cfg); lookup.In == locHeader {
		return lookup.Name
	}
	return fiber.HeaderSetCookie
}

func sessionParameter(cfg *Config) RouteParameter {
	lookup := sessionLookup(cfg)
	return RouteParameter{
		Name:        lookup.Name,
		In:          ParamLocation(lookup.In),
		Description: "The session ID, issued by an earlier response",
		Schema:      map[string]any{schemaKeyType: schemaTypeString},
	}
}

// healthResponses are the responses of a route whose handler is the healthcheck middleware: 200 when the probe
// passes and 503 when it fails, written in the configured format.
func healthResponses(cfg *Config) map[string]response {
	mediaType := cfg.HealthcheckProduces
	schema := map[string]any{schemaKeyType: schemaTypeString}
	if !strings.HasPrefix(mediaType, "text/") {
		schema = map[string]any{
			schemaKeyType:       schemaTypeObject,
			schemaKeyProperties: map[string]any{"status": map[string]any{schemaKeyType: schemaTypeString}},
			schemaKeyRequired:   []any{"status"},
		}
	}
	content := func() map[string]map[string]any {
		return map[string]map[string]any{mediaType: {"schema": maps.Clone(schema)}}
	}
	return map[string]response{
		"200": {Description: "OK", Content: content()},
		"503": {Description: "Service Unavailable", Content: content()},
	}
}

func idempotencyParameter(header string) RouteParameter {
	return RouteParameter{
		Name:        header,
		In:          ParamInHeader,
		Description: "A key that makes a retried request replay the first response instead of running again",
		Schema:      map[string]any{schemaKeyType: schemaTypeString},
	}
}

func csrfParameter(header string) RouteParameter {
	return RouteParameter{
		Name:        header,
		In:          ParamInHeader,
		Required:    true,
		Description: "The CSRF token issued to the client",
		Schema:      map[string]any{schemaKeyType: schemaTypeString},
	}
}
