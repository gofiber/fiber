package openapi

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/paramdelim"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

const wildcardParamName = "wildcard"

const maxPathVariants = 64

// maxPathWalk bounds the optional-segment expansion separately from maxPathVariants, so branches
// discarded during normalization neither crowd out valid variants nor let the walk grow unbounded.
const maxPathWalk = 1024

type pathVariant struct {
	PathParamAliases map[string]string
	ParamConstraints map[string]string // Parameter name -> raw "<...>" constraint text
	Path             string
	ParamNames       []string
}

type resolvedParamName struct {
	openAPI string
	raw     string
}

func normalizePathHierarchy(path string) string {
	var b strings.Builder
	b.Grow(len(path))
	inTemplate := false
	for i := 0; i < len(path); i++ {
		switch ch := path[i]; {
		case inTemplate:
			if ch == '}' {
				inTemplate = false
				_, _ = b.WriteString("{}") //nolint:errcheck // strings.Builder.WriteString never returns an error
			}
		case ch == '{':
			inTemplate = true
		default:
			_ = b.WriteByte(ch) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		}
	}
	return b.String()
}

type canonicalPathItem struct {
	path   string
	params []string
}

type pathState struct {
	aliases     map[string]string
	constraints map[string]string // Parameter name -> raw "<...>" constraint text
	path        string
	params      []string
	holes       []int // Offsets in path where an omitted optional segment would have been
	paramIdx    int
}

func (s *pathState) addParam(resolved resolvedParamName, tokenName, rawConstraints string) {
	name := uniquePathParamName(resolved.openAPI, s.params)
	s.path += "{" + name + "}"
	s.params = append(s.params, name)
	s.aliases[resolved.raw] = name
	if tokenName != "" {
		s.aliases[tokenName] = name
	}
	if rawConstraints != "" {
		if s.constraints == nil {
			s.constraints = make(map[string]string, 1)
		}
		s.constraints[name] = rawConstraints
	}
	s.paramIdx++
}

func (s *pathState) clone() pathState {
	return pathState{
		path:        s.path,
		params:      append([]string(nil), s.params...),
		aliases:     maps.Clone(s.aliases),
		constraints: maps.Clone(s.constraints),
		holes:       append([]int(nil), s.holes...),
		paramIdx:    s.paramIdx,
	}
}

func buildOpenAPIPathVariants(fiberPath string, params []string, strict bool) []pathVariant {
	var (
		length    = len(fiberPath)
		leaves    int
		seen      = map[string]struct{}{}
		variants  []pathVariant
		keepSlash = strict && strings.HasSuffix(fiberPath, "/")
	)
	more := func() bool { return len(variants) < maxPathVariants && leaves < maxPathWalk }

	var walk func(i int, current pathState)
	walk = func(i int, current pathState) {
		for i < length {
			// A branch whose omitted segment left an interior "//" can only end in discarded variants.
			if hasInteriorOmittedSegment(current.path, current.holes) {
				return
			}
			var (
				resolved                  resolvedParamName
				tokenName, rawConstraints string
				isOptional                bool
			)
			switch fiberPath[i] {
			case ':':
				tokenStart := i + 1
				i = tokenStart
				for i < length {
					c := fiberPath[i]
					if c == '<' || c == '?' || c == '/' || c == '-' || c == '.' || c == ':' || c == '\\' {
						break
					}
					i++
				}
				tokenName = fiberPath[tokenStart:i]

				if i < length && fiberPath[i] == '<' {
					rawConstraints, i = scanConstraintSpan(fiberPath, i)
				}

				isOptional = i < length && fiberPath[i] == '?'
				if isOptional {
					i++
				}
				resolved = resolveOpenAPIPathParamName(current.paramIdx, tokenName, params)

			case '*', '+':
				isOptional = fiberPath[i] == '*'
				resolved = resolveOpenAPIWildcardParamName(current.paramIdx, params)
				i++

			case '\\':
				if i+1 < length {
					current.path += encodeLiteralBraces(fiberPath[i+1 : i+2])
				}
				i += 2
				continue

			default:
				runStart := i
				for i < length {
					c := fiberPath[i]
					if c == ':' || c == '*' || c == '+' || c == '\\' {
						break
					}
					i++
				}
				// A run of parameter starters ("::", ":*") begins the parameter at its last byte; the others are literal.
				if i < length && fiberPath[i] != '\\' && fiberPath[i] != '*' {
					end := i + 1
					for end < length && (fiberPath[end] == ':' || fiberPath[end] == '*' || fiberPath[end] == '+') {
						end++
					}
					i = end - 1
				}
				current.path += encodeLiteralBraces(fiberPath[runStart:i])
				continue
			}

			if isOptional {
				exclude := current.clone()
				exclude.paramIdx++
				exclude.holes = append(exclude.holes, len(exclude.path))
				current.addParam(resolved, tokenName, rawConstraints)
				walk(i, current)
				if more() {
					walk(i, exclude)
				}
				return
			}
			current.addParam(resolved, tokenName, rawConstraints)
		}

		leaves++
		path := current.path
		// A path of only slashes is the root; under StrictRouting a trailing slash is kept, so a variant dropping an optional segment ends in "//" and is discarded.
		if path != "" && !keepSlash {
			path = utils.TrimRight(path, '/')
		}
		if path == "" {
			path = "/"
		}
		// An empty segment left by an omitted optional segment would invent an endpoint; one written in the
		// registered path ("/a//b") is matched literally by the router and stays.
		if hasOmittedEmptySegment(path, current.holes) {
			return
		}
		key := path + "|" + strings.Join(current.params, ",")
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		variants = append(variants, pathVariant{
			Path:             path,
			ParamNames:       current.params,
			PathParamAliases: current.aliases,
			ParamConstraints: current.constraints,
		})
	}

	walk(0, pathState{
		path:     "",
		params:   nil,
		aliases:  map[string]string{},
		paramIdx: 0,
	})

	return variants
}

// hasInteriorOmittedSegment reports whether an empty segment left by an omitted optional segment is followed by
// more than slashes, so no trailing-slash trim can remove it.
func hasInteriorOmittedSegment(path string, holes []int) bool {
	for _, hole := range holes {
		if hole > 0 && hole+1 < len(path) && path[hole-1] == '/' && path[hole] == '/' && path[hole+1] != '/' {
			return true
		}
	}
	return false
}

// hasOmittedEmptySegment reports whether path has an empty segment ("//") whose second slash
// directly follows an omitted optional segment.
func hasOmittedEmptySegment(path string, holes []int) bool {
	for _, hole := range holes {
		if hole > 0 && hole < len(path) && path[hole-1] == '/' && path[hole] == '/' {
			return true
		}
	}
	return false
}

func encodeLiteralBraces(literal string) string {
	if !strings.ContainsAny(literal, "{}") {
		return literal
	}
	replaced := strings.ReplaceAll(literal, "{", "%7B")
	return strings.ReplaceAll(replaced, "}", "%7D")
}

func uniquePathParamName(name string, used []string) string {
	candidate := name
	for i := 2; slices.Contains(used, candidate); i++ {
		candidate = fmt.Sprintf("%s_%d", name, i)
	}
	return candidate
}

func resolveOpenAPIPathParamName(paramIdx int, extracted string, params []string) resolvedParamName {
	raw := extracted
	if paramIdx < len(params) && params[paramIdx] != "" {
		raw = params[paramIdx]
	}
	return resolvedParamName{
		raw:     raw,
		openAPI: sanitizeOpenAPIParamName(raw, paramIdx+1),
	}
}

func resolveOpenAPIWildcardParamName(paramIdx int, params []string) resolvedParamName {
	raw := wildcardParamName
	if paramIdx < len(params) && params[paramIdx] != "" {
		raw = params[paramIdx]
	}
	return resolvedParamName{
		raw:     raw,
		openAPI: sanitizeOpenAPIWildcardParamName(raw, paramIdx+1),
	}
}

func trimWildcardMarkers(name, fallback string) string {
	if trimmed := strings.TrimLeft(name, "*+"); trimmed != "" {
		return trimmed
	}
	return fallback
}

func sanitizeOpenAPIWildcardParamName(name string, idx int) string {
	trimmed := trimWildcardMarkers(name, wildcardParamName)
	trimmed = strings.TrimLeft(trimmed, "_.-")
	if trimmed == "" {
		trimmed = wildcardParamName
	}
	if !strings.HasPrefix(trimmed, wildcardParamName) {
		trimmed = wildcardParamName + trimmed
	}
	return sanitizeOpenAPIParamName(trimmed, idx)
}

func sanitizeOpenAPIParamName(name string, idx int) string {
	sanitized := keyName(trimWildcardMarkers(name, name))
	if sanitized == "" {
		return fmt.Sprintf("param%d", idx)
	}
	return sanitized
}

func keyName(name string) string {
	var builder strings.Builder
	builder.Grow(len(name))
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			_, _ = builder.WriteRune(r) //nolint:errcheck // strings.Builder.WriteRune never returns an error
			continue
		}
		_ = builder.WriteByte('_') //nolint:errcheck // strings.Builder.WriteByte never returns an error
	}
	return builder.String()
}

// Patterns are lexed here per segment for routing tokens only, and in paths.go per character;
// Test_RouteLexers_Agree keeps the two from drifting.

const (
	segmentLiteral segmentKind = iota
	segmentParam
	segmentOptional
	segmentGreedy
)

func routeTokens(seg string) string {
	if !strings.ContainsAny(seg, "\\<") {
		return seg
	}
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		switch ch := seg[i]; ch {
		case '\\':
			i++ // the escaped character is a literal
		case '<':
			_, next := scanConstraintSpan(seg, i)
			i = next - 1
		default:
			_ = b.WriteByte(ch) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		}
	}
	return b.String()
}

// dynamicTargets returns the targets of a route whose pattern has parameters. A page is served only where the router
// matches the pattern followed by the page, as a guard registered there does: what a client sends for a parameter never
// counts as the page.
func dynamicTargets(route *fiber.Route, request, specPath, uiPath string, cfg *fiber.Config, equal segmentEqual) specTargets {
	pattern := withoutConstraints(utils.TrimRight(route.Path, '/')) // the router has checked them
	serves := func(page string) bool {
		return servesBelow(pattern, request, page, cfg) ||
			(!route.IsMiddleware() && (pinnedAt(pattern, request, page, cfg, equal) || standsFor(pattern, request, page, cfg)))
	}
	best, found := "", false
	for _, page := range [...]string{specPath, uiPath} {
		if !hasSuffix(request, page, equal) {
			continue
		}
		base := request[:len(request)-len(page)]
		if page != "" && strings.HasSuffix(base, "/") {
			continue // the router keeps the empty segment in front of the page
		}
		if (!found || len(base) < len(best)) && serves(page) {
			best, found = base, true
		}
	}
	if !route.IsMiddleware() {
		return specTargets{spec: best + specPath, ui: best + uiPath, base: best, specOK: found, uiOK: found}
	}

	onSpec, onUI := endsIn(pattern, specPath, equal), endsIn(pattern, uiPath, equal)
	if !found {
		if !pinnedAt(pattern, request, specPath, cfg, equal) && !pinnedAt(pattern, request, uiPath, cfg, equal) {
			return specTargets{}
		}
		best = request
	}
	return targetsOfMount(best, specPath, uiPath, onSpec && hasSuffix(best, specPath, equal), onUI && hasSuffix(best, uiPath, equal))
}

// servesBelow reports whether request is page below a pattern, whose optional parameters and wildcards at the end can be
// left out. An empty page is the mount itself, without them.
func servesBelow(pattern, request, page string, cfg *fiber.Config) bool {
	for more := true; more; pattern, more = withoutOptionalEnd(pattern) {
		if page != "" && fiber.RoutePatternMatch(request, pattern+literalPattern.Replace(page), *cfg) {
			return true
		}
	}
	return page == "" && fiber.RoutePatternMatch(request, pattern, *cfg)
}

// pinnedAt reports whether request is the page that the pattern itself ends in.
func pinnedAt(pattern, request, page string, cfg *fiber.Config, equal segmentEqual) bool {
	for more := page != ""; more; pattern, more = withoutOptionalEnd(pattern) {
		if hasSuffix(fiber.RemoveEscapeChar(pattern), page, equal) && fiber.RoutePatternMatch(request, pattern, *cfg) {
			return true
		}
	}
	return false
}

// standsFor reports whether the last segments of an endpoint's pattern stand for page, as those of "/docs/:page" do for
// "/docs/openapi.json". A wildcard behind a parameter does not: the endpoint serves the page below the parameter.
func standsFor(pattern, request, page string, cfg *fiber.Config) bool {
	segments := strings.Split(pattern, "/")
	rest := len(segments) - strings.Count(page, "/")
	if page == "" || rest <= 0 {
		return false
	}
	required, optional := false, false
	for _, segment := range segments[rest:] {
		kind, _ := classifySegment(segment)
		required = required || kind == segmentParam
		optional = optional || kind == segmentOptional || kind == segmentGreedy
	}
	return (!required || !optional) && fiber.RoutePatternMatch(request, strings.Join(segments[:rest], "/")+literalPattern.Replace(page), *cfg)
}

// endsIn reports whether a mount pattern itself ends in page, as "/:tenant/swagger/*" does in "/swagger".
func endsIn(pattern, page string, equal segmentEqual) bool {
	for more := page != ""; more; pattern, more = withoutOptionalEnd(pattern) {
		if hasSuffix(fiber.RemoveEscapeChar(pattern), page, equal) {
			return true
		}
	}
	return false
}

// withoutOptionalEnd returns a pattern without its last segment when that is an optional parameter or a wildcard alone.
func withoutOptionalEnd(pattern string) (string, bool) {
	slash := strings.LastIndexByte(pattern, '/')
	last := pattern[slash+1:]
	kind, _ := classifySegment(last)
	if slash >= 0 && (last == "*" || last == "+" || (kind == segmentOptional && last[0] == ':' && strings.Count(last, ":") == 1)) {
		return pattern[:slash], true
	}
	return pattern, false
}

// literalPattern escapes the bytes of a configured path that a pattern reads as parameters.
var literalPattern = strings.NewReplacer(`\`, `\\`, ":", `\:`, "*", `\*`, "+", `\+`)

// withoutConstraints returns a pattern without the "<...>" of its parameters, which can hold a slash.
func withoutConstraints(pattern string) string {
	var b strings.Builder
	inName := false
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		switch {
		case ch == constraintEscapeChar && i+1 < len(pattern):
			inName = false
			_, _ = b.WriteString(pattern[i : i+2]) //nolint:errcheck // strings.Builder.WriteString never returns an error
			i++
			continue
		case inName && ch == constraintSpanStart:
			_, next := scanConstraintSpan(pattern, i)
			i = next - 1
			continue
		case ch == ':':
			inName = true
		default:
			inName = inName && !parameterEnd[ch]
		}
		_ = b.WriteByte(ch) //nolint:errcheck // strings.Builder.WriteByte never returns an error
	}
	return b.String()
}

type segmentKind uint8

func classifySegment(segment string) (segmentKind, string) { //nolint:gocritic // unnamedResult: named returns conflict with nonamedreturns linter
	tokens := routeTokens(segment)
	switch {
	case greedyMarker(segment) != 0:
		return segmentGreedy, tokens
	case strings.HasSuffix(tokens, "?"):
		return segmentOptional, tokens
	case strings.Contains(tokens, ":"):
		return segmentParam, tokens
	default:
		return segmentLiteral, tokens
	}
}

// The wildcards that make a greedy parameter: "+" needs at least one byte, "*" none.
const (
	starMarker = '*'
	plusMarker = '+'
)

// greedyMarker returns the wildcard a segment holds outside its ":name" placeholders ('+' when it has one, else
// '*'), or 0 for none. As in path.go, a placeholder name runs up to the first byte that ends a parameter, so the
// '+' of ":label+suffix" belongs to the name; an escaped byte and a "<...>" constraint are never a wildcard.
func greedyMarker(segment string) byte {
	marker := byte(0)
	inName := false
	for i := 0; i < len(segment); i++ {
		switch ch := segment[i]; {
		case ch == constraintEscapeChar:
			inName = false
			i++ // the escaped character is a literal
		case ch == ':':
			inName = true
		case inName && ch == constraintSpanStart:
			_, next := scanConstraintSpan(segment, i)
			i = next - 1
		case inName:
			inName = !parameterEnd[ch]
		case ch == plusMarker && i+1 < len(segment) && strings.IndexByte(":+*", segment[i+1]) >= 0:
			// As in findNextParamPosition, a '+' before another parameter start is a literal: "a+:b" is "a+" and :b.
		case ch == plusMarker:
			marker = plusMarker
		case ch == starMarker && marker == 0:
			marker = starMarker
		default:
		}
	}
	return marker
}

// Route constraints (":id<int>") type the schema; this grammar mirrors path.go's.
const (
	constraintSpanStart     = '<'
	constraintSpanEnd       = '>'
	constraintSeparator     = ';'
	constraintArgsStart     = '('
	constraintArgsEnd       = ')'
	constraintArgsSeparator = ','
	constraintEscapeChar    = '\\'
)

var parameterEnd = paramdelim.PathEndChars()

// scanConstraintSpan reads the "<...>" span at open, returning its inner text and the index past it.
// As in path.go it closes at the last unescaped '>' before a byte that ends the parameter.
//
//nolint:nonamedreturns // gocritic requires names to tell the two results apart
func scanConstraintSpan(pattern string, open int) (raw string, next int) {
	start := open + 1
	closed := -1
	for i := start; i < len(pattern); i++ {
		if pattern[i] == constraintSpanEnd && pattern[i-1] != constraintEscapeChar {
			closed = i
			continue
		}
		if closed >= 0 && parameterEnd[pattern[i]] {
			break
		}
	}
	if closed < 0 {
		return pattern[start:], len(pattern)
	}
	return pattern[start:closed], closed + 1
}

func pathParamSchema(rawConstraints string) map[string]any {
	schema := map[string]any{}
	for _, entry := range splitNonEscaped(rawConstraints, constraintSeparator) {
		parsed := splitConstraintEntry(entry)
		if parsed.name == "" {
			continue
		}
		applyConstraintToSchema(schema, parsed.name, parsed.args)
	}
	if _, ok := schema[schemaKeyType]; !ok {
		schema[schemaKeyType] = schemaTypeString
	}
	return schema
}

func applyConstraintToSchema(schema map[string]any, name string, args []string) {
	switch resolveConstraintName(name) {
	case fiber.ConstraintInt:
		setSchemaType(schema, schemaTypeInteger)
	case fiber.ConstraintBool:
		setSchemaType(schema, schemaTypeBoolean)
	case fiber.ConstraintFloat:
		setSchemaType(schema, schemaTypeNumber)
	case fiber.ConstraintAlpha:
		setSchemaType(schema, schemaTypeString)
	case fiber.ConstraintGUID:
		setSchemaType(schema, schemaTypeString)
		setSchemaKey(schema, schemaKeyFormat, "uuid")
	case fiber.ConstraintDatetime:
		setSchemaType(schema, schemaTypeString)
		if format := datetimeLayoutFormat(args); format != "" {
			setSchemaKey(schema, schemaKeyFormat, format)
		}
	case fiber.ConstraintRegex:
		setSchemaType(schema, schemaTypeString)
		if len(args) > 0 && args[0] != "" && !strings.Contains(args[0], "/") && ecmaCompatiblePattern(args[0]) {
			setSchemaKey(schema, schemaKeyPattern, args[0])
		}
	case fiber.ConstraintMinLen:
		setSchemaType(schema, schemaTypeString)
		setLengthBound(schema, "minLength", args, 0, lowerBound)
	case fiber.ConstraintMaxLen:
		setSchemaType(schema, schemaTypeString)
		setLengthBound(schema, "maxLength", args, 0, upperBound)
	case fiber.ConstraintLen:
		setSchemaType(schema, schemaTypeString)
		setLengthBound(schema, "minLength", args, 0, lowerBound)
		setLengthBound(schema, "maxLength", args, 0, upperBound)
	case fiber.ConstraintBetweenLen:
		setSchemaType(schema, schemaTypeString)
		setLengthBound(schema, "minLength", args, 0, lowerBound)
		setLengthBound(schema, "maxLength", args, 1, upperBound)
	case fiber.ConstraintMin:
		setSchemaType(schema, schemaTypeInteger)
		setIntBound(schema, schemaKeyMinimum, args, 0, lowerBound)
	case fiber.ConstraintMax:
		setSchemaType(schema, schemaTypeInteger)
		setIntBound(schema, schemaKeyMaximum, args, 0, upperBound)
	case fiber.ConstraintRange:
		setSchemaType(schema, schemaTypeInteger)
		setIntBound(schema, schemaKeyMinimum, args, 0, lowerBound)
		setIntBound(schema, schemaKeyMaximum, args, 1, upperBound)
	default:
	}
}

func resolveConstraintName(name string) string {
	lower := utilsstrings.ToLower(name)
	switch lower {
	case fiber.ConstraintMinLenLower:
		return fiber.ConstraintMinLen
	case fiber.ConstraintMaxLenLower:
		return fiber.ConstraintMaxLen
	case fiber.ConstraintBetweenLenLower:
		return fiber.ConstraintBetweenLen
	default:
		return lower
	}
}

// datetimeLayoutFormat returns the format of the values a layout accepts, or "". time.TimeOnly has none: the format "time"
// is the full-time of RFC 3339, whose offset the layout refuses.
func datetimeLayoutFormat(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case time.RFC3339, time.RFC3339Nano:
		return formatDateTime
	case time.DateOnly:
		return "date"
	default:
		return ""
	}
}

func setSchemaType(schema map[string]any, typ string) {
	setSchemaKey(schema, schemaKeyType, typ)
}

func setSchemaKey(schema map[string]any, key string, value any) {
	if _, ok := schema[key]; !ok {
		schema[key] = value
	}
}

// setIntBound sets a bound from a constraint argument. The router enforces every chained constraint, so the
// strongest bound wins whatever their order: the largest lower bound and the smallest upper bound.
func setIntBound(schema map[string]any, key string, args []string, idx int, side boundSide) {
	if idx >= len(args) {
		return
	}
	parsed, err := utils.ParseInt(utils.TrimSpace(args[idx]))
	if err != nil {
		return
	}
	n := int(parsed)
	if current, ok := schema[key].(int); ok {
		if side == lowerBound {
			n = max(n, current)
		} else {
			n = min(n, current)
		}
	}
	schema[key] = n
}

// setLengthBound is setIntBound for a string length, which no schema may give as negative. The router
// reads a negative lower bound as no restriction and a negative upper bound as matching nothing, so the
// first is left out and the second becomes a "not": {} that rejects every value.
func setLengthBound(schema map[string]any, key string, args []string, idx int, side boundSide) {
	if idx >= len(args) {
		return
	}
	parsed, err := utils.ParseInt(utils.TrimSpace(args[idx]))
	if err != nil {
		return
	}
	if parsed < 0 {
		if side == upperBound {
			schema["not"] = map[string]any{}
		}
		return
	}
	setIntBound(schema, key, args, idx, side)
}

// sharedUnicodeCategories are the general categories "\p{...}" names alike in Go and ECMA-262.
var sharedUnicodeCategories = map[string]bool{
	"L": true, "Lu": true, "Ll": true, "Lt": true, "Lm": true, "Lo": true,
	"M": true, "Mn": true, "Mc": true, "Me": true,
	"N": true, "Nd": true, "Nl": true, "No": true,
	"P": true, "Pc": true, "Pd": true, "Ps": true, "Pe": true, "Pi": true, "Pf": true, "Po": true,
	"S": true, "Sm": true, "Sc": true, "Sk": true, "So": true,
	"Z": true, "Zs": true, "Zl": true, "Zp": true,
	"C": true, "Cc": true, "Cf": true, "Co": true, "Cs": true,
}

// ecmaCompatiblePattern reports whether a Go regular expression reads the same as the ECMA-262 pattern
// OpenAPI defines. It rejects the Go-only syntax: inline flags ("(?i)", "(?s:...)"), "(?P<name>...)",
// "\A", "\z", "\C", "\pL", Unicode script names ("\p{Greek}"), "\Q...\E" and POSIX classes ("[[:alpha:]]"); a constraint using them is enforced by the
// router but published without a pattern rather than with one clients would reject or misread.
func ecmaCompatiblePattern(pattern string) bool {
	if strings.Contains(pattern, "[[:") {
		return false
	}
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			if i+1 < len(pattern) {
				switch pattern[i+1] {
				case 'A', 'z', 'Q', 'E', 'C':
					return false
				case 'p', 'P':
					// Go's one-letter "\pL" and its script names ("\p{Greek}") have no ECMA form; a general
					// category ("\p{L}", "\p{Nd}") is the same in both.
					end := strings.IndexByte(pattern[i+2:], '}')
					if i+2 >= len(pattern) || pattern[i+2] != '{' || end < 0 || !sharedUnicodeCategories[pattern[i+3:i+2+end]] {
						return false
					}
				default:
				}
			}
			i++
		case '(':
			if i+1 < len(pattern) && pattern[i+1] == '?' {
				if i+2 >= len(pattern) {
					return false
				}
				// "(?:", "(?=", "(?!" and "(?<name>" read the same in both; "(?<=" and "(?<!" are lookbehinds Go rejects anyway.
				if !strings.ContainsRune(":=!<", rune(pattern[i+2])) {
					return false
				}
			}
		default:
		}
	}
	return true
}

type parsedConstraint struct {
	name string
	args []string
}

// splitConstraintEntry separates a constraint's name from its arguments, as in path.go.
func splitConstraintEntry(entry string) parsedConstraint {
	entry = utils.TrimSpace(entry)
	start := indexNonEscaped(entry, constraintArgsStart)
	end := strings.LastIndexByte(entry, constraintArgsEnd)
	if start == -1 || end == -1 || end < start {
		return parsedConstraint{name: entry}
	}
	name := utils.TrimSpace(entry[:start])
	raw := entry[start+1 : end]
	if resolveConstraintName(name) == fiber.ConstraintRegex {
		return parsedConstraint{name: name, args: []string{raw}}
	}
	args := splitNonEscaped(raw, constraintArgsSeparator)
	for i := range args {
		args[i] = fiber.RemoveEscapeChar(args[i])
	}
	return parsedConstraint{name: name, args: args}
}

func splitNonEscaped(s string, sep byte) []string {
	var result []string
	for {
		i := indexNonEscaped(s, sep)
		if i == -1 {
			return append(result, s)
		}
		result = append(result, s[:i])
		s = s[i+1:]
	}
}

func indexNonEscaped(s string, char byte) int {
	for i := range len(s) {
		if s[i] == char && (i == 0 || s[i-1] != constraintEscapeChar) {
			return i
		}
	}
	return -1
}
