package openapi

import (
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// groupTag derives a tag from the route's group: its name's last segment, else the last static prefix segment.
func groupTag(route *fiber.Route, policy *routePolicy) string {
	name := utils.TrimRight(route.GroupName(), '.')
	for name != "" {
		segment := name
		if before, after, found := utils.LastCutByte(name, '.'); found {
			segment, name = after, before
		} else {
			name = ""
		}
		if segment != "" && !isVersionSegment(segment) {
			return segment
		}
	}

	prefix := route.GroupPrefix()
	for prefix != "" {
		segment := prefix
		if before, after, found := utils.LastCutByte(prefix, '/'); found {
			segment, prefix = after, before
		} else {
			prefix = ""
		}
		isWildcard := policy.registered != nil && strings.HasPrefix(segment, "{") // of http.ServeMux; Fiber's router takes it for text
		if segment == "" || isWildcard || isParamSegment(segment) || isVersionSegment(segment) {
			continue
		}
		return segment
	}
	return ""
}

// pathTag returns the tag that the path of a route suggests: its first segment that is not a parameter, "api", a
// version such as v1beta1 or a date.
func pathTag(path string) string {
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || digit(segment[0]) || (segment[0]|0x20 == 'v' && len(segment) > 1 && digit(segment[1])) || utils.EqualFold(segment, "api") {
			continue
		}
		if kind, _ := classifySegment(segment); kind == segmentLiteral {
			return fiber.RemoveEscapeChar(segment)
		}
	}
	return ""
}

// inferredTag returns the tag of a route that declares none. That is the tag of its group, or else the one its path
// suggests, provided that another operation shares it or Config.Tags describes it. Otherwise every path would get a
// section of its own.
func inferredTag(route *fiber.Route, policy *routePolicy) string {
	if tag := groupTag(route, policy); tag != "" {
		return tag
	}
	if tag := pathTag(route.Path); policy.pathTags && policy.tagUses[tag] > 1 {
		return tag
	}
	return ""
}

func isParamSegment(segment string) bool {
	switch segment[0] {
	case ':', '*', '+':
		return true
	default:
		return false
	}
}

func isVersionSegment(segment string) bool {
	if len(segment) < 2 || (segment[0] != 'v' && segment[0] != 'V') {
		return false
	}
	for i := 1; i < len(segment); i++ {
		if c := segment[i]; (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return true
}

// lastHandlerName is the runtime name of the last of handlers, the one a route is documented from; "" for none.
func lastHandlerName(handlers []fiber.Handler) string {
	if len(handlers) == 0 {
		return ""
	}
	return funcName(handlers[len(handlers)-1])
}

// funcName is the runtime name of a function value, or "" for nil.
func funcName(fn any) string {
	v := reflect.ValueOf(fn)
	if !v.IsValid() || v.Kind() != reflect.Func || v.IsNil() {
		return ""
	}
	return runtime.FuncForPC(v.Pointer()).Name() // "" for a nil *Func
}

// routeHandlerName is the runtime name of the handler a route is documented from: the one Typed was given, or the
// route's last handler.
func routeHandlerName(r *fiber.Route, doc *Operation) string {
	if doc.handlerName != "" {
		return doc.handlerName
	}
	return lastHandlerName(r.InnerHandlers())
}

// stripTypeArguments removes bracketed type-argument lists from a runtime function name.
func stripTypeArguments(name string) string {
	if !strings.Contains(name, "[") {
		return name
	}
	var b strings.Builder
	b.Grow(len(name))
	depth := 0
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c == '[':
			depth++
		case c == ']' && depth > 0:
			depth--
		case depth == 0:
			_ = b.WriteByte(c) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		}
	}
	return b.String()
}

// summaryFromFuncName turns a runtime function name into a sentence; anonymous functions yield "".
func summaryFromFuncName(name string) string {
	name = stripTypeArguments(name)
	name = strings.TrimSuffix(name, "-fm")
	if _, after, found := utils.LastCutByte(name, '.'); found {
		name = after
	}
	if name == "" || isAnonymousFuncName(name) {
		return ""
	}

	words := splitIdentifier(name)
	if len(words) == 0 {
		return ""
	}

	var b strings.Builder
	b.Grow(len(name) + len(words))
	for i, word := range words {
		if i > 0 {
			_ = b.WriteByte(' ') //nolint:errcheck // strings.Builder.WriteByte never returns an error
		}
		switch {
		case isAcronym(word):
			_, _ = b.WriteString(word) //nolint:errcheck // strings.Builder.WriteString never returns an error
		case i == 0:
			first, size := utf8.DecodeRuneInString(word)
			_, _ = b.WriteRune(unicode.ToUpper(first))              //nolint:errcheck // strings.Builder.WriteRune never returns an error
			_, _ = b.WriteString(utilsstrings.ToLower(word[size:])) //nolint:errcheck // strings.Builder.WriteString never returns an error
		default:
			_, _ = b.WriteString(utilsstrings.ToLower(word)) //nolint:errcheck // strings.Builder.WriteString never returns an error
		}
	}
	return b.String()
}

func isAnonymousFuncName(name string) bool {
	if name[0] >= '0' && name[0] <= '9' {
		return true
	}
	for _, prefix := range [...]string{"func", "deferwrap", "gowrap"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			return true
		}
	}
	return false
}

func splitIdentifier(name string) []string {
	var words []string
	start := 0
	for i := range len(name) {
		c := name[i]
		if c == '_' {
			if i > start {
				words = append(words, name[start:i])
			}
			start = i + 1
			continue
		}
		if i == start || !isUpper(c) {
			continue
		}
		prev := name[i-1]
		// A word starts after a lower-case letter or digit, or ends an acronym; plural acronyms ("IDs") stay whole.
		if !isUpper(prev) || (i+1 < len(name) && isLower(name[i+1]) && !isPluralAcronymEnd(name, i)) {
			words = append(words, name[start:i])
			start = i
		}
	}
	if start < len(name) {
		words = append(words, name[start:])
	}
	return words
}

func isPluralAcronymEnd(name string, i int) bool {
	return name[i+1] == 's' && (i+2 == len(name) || isUpper(name[i+2]) || name[i+2] == '_')
}

func isAcronym(word string) bool {
	word = strings.TrimSuffix(word, "s")
	if len(word) < 2 {
		return false
	}
	for i := range len(word) {
		if !isUpper(word[i]) && !isASCIIDigit(word[i]) {
			return false
		}
	}
	return true
}

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }
func isLower(c byte) bool { return c >= 'a' && c <= 'z' }

func statusHasNoBody(code string) bool {
	switch code {
	case "204", "205", "304":
		return true
	default:
		return len(code) == 3 && code[0] == '1'
	}
}

// routePolicy is every setting that changes what a route is documented as, apart from the route itself.
type routePolicy struct {
	equal               segmentEqual
	custom              map[codeSite]middlewareKind // by where the constructor of each Config.Middleware handler was written
	learned             map[learnedKey]learnedDocs  // what Learn learned for the routes; nil for Generate
	registered          map[*fiber.Route]string     // specEnv.registered
	infer               func(route *fiber.Route, name string) bool
	tagUses             map[string]int // the number of operations with each tag, set or suggested by the path, plus one if Config.Tags has it
	defaultProduces     string
	defaultConsumes     string
	names               []string // the names of the Config.Middleware entries, by kind from kindCustom
	defaults            []Defaults
	customAuth          middlewareSet // the Config.Middleware entries that add a security requirement
	handlerSummaries    bool
	groupTags           bool
	pathTags            bool
	middlewareInference bool
	validates           bool
}

// customKinds maps the constructor of each Config.Middleware handler to the kind it is recognized as.
func customKinds(docs []MiddlewareDoc) map[codeSite]middlewareKind {
	if len(docs) == 0 {
		return nil
	}
	kinds := make(map[codeSite]middlewareKind, len(docs))
	for i := range docs {
		kinds[siteOf(docs[i].Handler)] = kindCustom + middlewareKind(i) // the config rejects two entries for one constructor
	}
	return kinds
}

// middlewareName is the name Config.InferMiddleware receives for a kind, or "" for one without a name.
func (p *routePolicy) middlewareName(kind middlewareKind) string {
	if int(kind) < len(middlewareNames) {
		return middlewareNames[kind]
	}
	if i := int(kind - kindCustom); i < len(p.names) {
		return p.names[i]
	}
	return ""
}

// asRegistered returns route with the path it was registered with, as the callbacks of the config get it.
func (p *routePolicy) asRegistered(route *fiber.Route) *fiber.Route {
	path, isRespelled := p.registered[route]
	if !isRespelled {
		return route
	}
	own := *route
	own.Path = path
	return &own
}

// selects reports whether a Defaults entry with the PathPrefix prefix documents route. No route lies below a "{$}" of
// http.ServeMux, which is the end of a path, so a prefix that ends in one selects that path alone.
func (p *routePolicy) selects(prefix string, route *fiber.Route) bool {
	if path, isRespelled := p.registered[route]; isRespelled {
		prefix = "/" + strings.TrimPrefix(prefix, "/")
		isEnd := strings.HasSuffix(prefix, "/{$}")
		if isEnd && (!strings.HasSuffix(path, "/{$}") || strings.Count(prefix, "/") != strings.Count(path, "/")) {
			return false
		}
		prefix = fiberPath(prefix)
	}
	return coversRoute(prefix, route.Path, p.equal)
}

func newRoutePolicy(cfg *Config, env specEnv) routePolicy {
	names := make([]string, len(cfg.Middleware))
	var customAuth middlewareSet
	for i := range cfg.Middleware {
		names[i] = cfg.Middleware[i].Name
		if len(cfg.Middleware[i].Security) > 0 {
			customAuth.add(kindCustom + middlewareKind(i))
		}
	}
	return routePolicy{
		customAuth:          customAuth,
		custom:              customKinds(cfg.Middleware),
		learned:             env.learned,
		registered:          env.registered,
		infer:               cfg.InferMiddleware,
		names:               names,
		equal:               env.equal,
		defaults:            cfg.Defaults,
		defaultProduces:     cfg.DefaultProduces,
		defaultConsumes:     cfg.DefaultConsumes,
		handlerSummaries:    !cfg.DisableHandlerSummaries,
		groupTags:           !cfg.DisableGroupTags,
		pathTags:            !cfg.DisablePathTags,
		middlewareInference: !cfg.DisableMiddlewareInference,
		validates:           env.validator != nil && !cfg.DisableValidationResponses,
	}
}

// routeFacts is a route's metadata with inferences filled in, before its path is expanded.
type routeFacts struct {
	doc                *Operation // the route's own copy of its documentation, never nil
	security           *[]map[string][]string
	defaultResponses   map[string]RouteResponse     // from Config.Defaults, for the statuses the route does not declare
	answered           map[string][]learnedResponse // the answers learned for the route, by status
	defaultParams      []RouteParameter
	defaultSecurity    *[]map[string][]string // from Config.Defaults, for a route that sets none and has no authentication inferred
	host               string                 // the effective host pattern of a domain route, or "" for any host
	summary            string
	respType           string
	ownConsumes        string
	bodyType           string
	tags               []string
	inferred           []RouteParameter      // what the route's handlers bind, and what recognized middleware reads
	declared           []RouteParameter      // what Config.Middleware and the route's models declare
	bound              []RouteParameterModel // the binds learned for the route
	reads              []learnedRead         // the reads learned for the route, including those of the Use handlers in front of it
	links              []chainLink           // the recognized middleware in front of the route, outermost first
	chain              middlewareSet         // the kinds of links that are documented
	authReplaced       middlewareSet         // custom authentication middleware whose scheme and 401/403 an explicit Security replaces
	documentsInput     bool
	bodyOpen           bool // the route declares no body, so what its handlers read from a form is documented
	parametersDeclared bool
	badRequest         bool
	boundBadRequest    bool // a handler binds with auto handling, which answers 400 to a request that does not bind
	deprecated         bool // a deprecation middleware in front of the route has a date that has passed
}

// resolveRoute fills unset route metadata from handler names, the binds learned for the route's handlers, groups,
// app-wide media types and recognized middleware.
func resolveRoute(r *fiber.Route, covering []coveringMiddleware, policy *routePolicy) routeFacts {
	// A private copy: what the generator derives from it must not reach the Operation every route copy shares.
	doc := cloneOperation(r.Annotation(operationAnnotation{}))
	handler := routeHandlerName(r, doc)
	// The binds of the Use routes in front of the route come before those of its own handlers, so on a name clash the
	// handler closest to the route wins, as a later parameter replaces an earlier one.
	learned := learnedFor(policy.learned, r)
	bound, body, boundBadRequest := bindParts(r.Method, append(coveringBinds(covering, r, policy.equal), learned.binds...))
	bodyOpen := doc.RequestBody == nil
	if bodyOpen {
		doc.RequestBody = body // the body the route declares wins
	}
	facts := routeFacts{
		doc:             doc,
		bodyOpen:        bodyOpen,
		reads:           addedReads(coveringReads(covering, r, policy.equal), learned.reads),
		summary:         doc.Summary,
		tags:            doc.Tags,
		respType:        doc.Produces,
		ownConsumes:     doc.Consumes,
		bodyType:        doc.Consumes,
		bound:           bound,
		boundBadRequest: boundBadRequest,
		answered:        byStatus(learned.responses),
		documentsInput: doc.RequestBody != nil || len(doc.ParameterModels) > 0 ||
			len(doc.Parameters) > 0 || len(bound) > 0,
	}
	if facts.summary == "" && policy.handlerSummaries {
		facts.summary = summaryFromFuncName(handler)
	}
	if len(facts.tags) == 0 && policy.groupTags {
		if tag := inferredTag(r, policy); tag != "" {
			facts.tags = []string{tag}
		}
	}
	if facts.respType == "" {
		facts.respType = policy.defaultProduces
	}
	if facts.bodyType == "" {
		facts.bodyType = policy.defaultConsumes
	}
	applyDefaults(&facts, r, policy)
	if policy.middlewareInference {
		facts.links = middlewareOn(covering, r, policy)
		facts.chain = setOf(facts.links)
	}
	if doc.Security != nil {
		// Explicit security replaces what authentication middleware documents: built-in authentication is dropped
		// altogether, and a Config.Middleware entry that adds a requirement keeps only its other headers,
		// parameters and responses.
		facts.chain &^= authMiddleware
		facts.authReplaced = facts.chain & policy.customAuth
		security := doc.Security
		facts.security = &security
	}
	facts.badRequest = policy.validates && facts.documentsInput
	return facts
}

// applyDefaults fills the tags, parameters and responses Config.Defaults supplies for r; the first entry that
// sets something wins, and what the route declares itself always wins over every entry.
func applyDefaults(facts *routeFacts, r *fiber.Route, policy *routePolicy) {
	tagged := false
	earlier := 0 // the parameters of the previous entries are facts.defaultParams[:earlier]
	for i := range policy.defaults {
		d := &policy.defaults[i]
		if !policy.selects(d.PathPrefix, r) {
			continue
		}
		if !tagged && len(facts.doc.Tags) == 0 && len(d.Tags) > 0 {
			facts.tags, tagged = d.Tags, true
		}
		if facts.defaultSecurity == nil && d.Security != nil {
			security := d.Security
			facts.defaultSecurity = &security
		}
		facts.defaultParams = appendDefaultParams(facts.defaultParams, d.Parameters, earlier)
		earlier = len(facts.defaultParams)
		for status, resp := range d.Responses {
			key := keyDefault
			if status != 0 {
				key = utils.FormatInt(int64(status))
			}
			if _, declared := facts.doc.Responses[key]; declared {
				continue
			}
			if _, set := facts.defaultResponses[key]; set {
				continue
			}
			if facts.defaultResponses == nil {
				facts.defaultResponses = make(map[string]RouteResponse)
			}
			facts.defaultResponses[key] = resp
		}
	}
}

// appendDefaultParams appends the parameters of a Defaults entry to params, except one whose location and name, by
// parameterIdentity, a previous entry, params[:earlier], already sets. Within one entry a later parameter still
// replaces an earlier one.
func appendDefaultParams(params, entry []RouteParameter, earlier int) []RouteParameter {
	for i := range entry {
		key := parameterIdentity(effectiveLocation(entry[i].In), entry[i].Name)
		if !slices.ContainsFunc(params[:earlier], func(p RouteParameter) bool {
			return parameterIdentity(effectiveLocation(p.In), p.Name) == key
		}) {
			params = append(params, entry[i])
		}
	}
	return params
}

// effectiveHost combines the host patterns a route is behind, innermost first, into the one pattern a
// hostname must match to reach it: label by label, a literal wins over a parameter. ok is false when no
// hostname can match them all (a different number of labels, or two different literals), so the route
// answers nowhere.
func effectiveHost(patterns []string) (pattern string, ok bool) { //nolint:nonamedreturns // a string and a bool read better named
	switch len(patterns) {
	case 0:
		return "", true
	case 1:
		return patterns[0], true
	}
	labels := strings.Split(patterns[0], ".")
	for _, other := range patterns[1:] {
		otherLabels := strings.Split(other, ".")
		if len(otherLabels) != len(labels) {
			return "", false
		}
		for i, label := range otherLabels {
			switch {
			case strings.HasPrefix(label, ":"):
			case strings.HasPrefix(labels[i], ":"):
				labels[i] = label
			case labels[i] != label:
				return "", false
			}
		}
	}
	return strings.Join(labels, "."), true
}

// hostCovers reports whether every hostname matching route also matches cover; "" is any host.
func hostCovers(cover, route string) bool {
	if cover == "" {
		return true
	}
	if route == "" {
		return false
	}
	coverLabels, routeLabels := strings.Split(cover, "."), strings.Split(route, ".")
	if len(coverLabels) != len(routeLabels) {
		return false
	}
	for i, label := range coverLabels {
		if !strings.HasPrefix(label, ":") && label != routeLabels[i] {
			return false
		}
	}
	return true
}
