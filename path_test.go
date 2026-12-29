// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 📝 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

func Test_Path_parseRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern string
		want    routeParser
	}{
		{pattern: "/shop/product/::filter/color::color/size::size", want: routeParser{
			segs: []routeSegment{
				{Const: "/shop/product/:"},
				{IsParam: true, Const: "/color:", PartCount: 1, EndsAtSlash: true},
				{Const: "/color:"},
				{IsParam: true, Const: "/size:", PartCount: 1, EndsAtSlash: true},
				{Const: "/size:"},
				{IsParam: true, IsLast: true, EndsAtSlash: true},
			},
			params:     []string{"filter", "color", "size"},
			minSlashes: 5,
			maxSlashes: 5,
			maxBounded: true,
			probe:      newConstProbe("/color:", 15, 0),
		}},
		{pattern: "/api/v1/:param/abc/*", want: routeParser{
			segs: []routeSegment{
				{Const: "/api/v1/"},
				{IsParam: true, Const: "/abc", PartCount: 1, EndsAtSlash: true},
				{Const: "/abc/", HasOptionalSlash: true},
				{IsParam: true, IsGreedy: true, IsOptional: true, IsLast: true},
			},
			params:        []string{"param", "*1"},
			wildCardCount: 1,
			minSlashes:    4,
			probe:         newConstProbe("/abc", 8, 0),
		}},
		{pattern: "/v1/some/resource/name\\:customVerb", want: routeParser{
			segs:       []routeSegment{{Const: "/v1/some/resource/name:customVerb", IsLast: true}},
			params:     nil,
			minSlashes: 4,
			maxSlashes: 4,
			maxBounded: true,
		}},
		{pattern: "/v1/some/resource/:name\\:customVerb", want: routeParser{
			segs: []routeSegment{
				{Const: "/v1/some/resource/"},
				{IsParam: true, Const: ":customVerb", PartCount: 1},
				{Const: ":customVerb", IsLast: true},
			},
			params:     []string{"name"},
			minSlashes: 4,
			maxSlashes: 4,
			maxBounded: true,
		}},
		// heavy test with escaped characters
		{pattern: "/v1/some/resource/name\\\\:customVerb?\\?/:param/*", want: routeParser{
			segs: []routeSegment{
				{Const: "/v1/some/resource/name:customVerb??/"},
				{IsParam: true, Const: "/", PartCount: 1, EndsAtSlash: true},
				{Const: "/", HasOptionalSlash: true},
				{IsParam: true, IsGreedy: true, IsOptional: true, IsLast: true},
			},
			params:        []string{"param", "*1"},
			wildCardCount: 1,
			minSlashes:    5,
			constEscapes:  true,
		}},
		{pattern: "/api/*/:param/:param2", want: routeParser{
			segs: []routeSegment{
				{Const: "/api/", HasOptionalSlash: true},
				{IsParam: true, IsGreedy: true, IsOptional: true, Const: "/", PartCount: 2},
				{Const: "/"},
				{IsParam: true, Const: "/", PartCount: 1, EndsAtSlash: true},
				{Const: "/"},
				{IsParam: true, IsLast: true, EndsAtSlash: true},
			},
			params:        []string{"*1", "param", "param2"},
			wildCardCount: 1,
			minSlashes:    3,
		}},
		{pattern: "/test:optional?:optional2?", want: routeParser{
			segs: []routeSegment{
				{Const: "/test"},
				{IsParam: true, IsOptional: true, CanYield: true, IsOneByte: true},
				{IsParam: true, IsOptional: true, IsLast: true, EndsAtSlash: true},
			},
			params:     []string{"optional", "optional2"},
			minSlashes: 1,
			yields:     true,
		}},
		{pattern: "/config/+.json", want: routeParser{
			segs: []routeSegment{
				{Const: "/config/"},
				{IsParam: true, IsGreedy: true, Const: ".json", PartCount: 1},
				{Const: ".json", IsLast: true},
			},
			params:     []string{"+1"},
			plusCount:  1,
			minSlashes: 2,
		}},
		{pattern: "/api/:day.:month?.:year?", want: routeParser{
			segs: []routeSegment{
				{Const: "/api/"},
				{IsParam: true, Const: ".", PartCount: 2},
				{Const: "."},
				{IsParam: true, IsOptional: true, Const: ".", PartCount: 1},
				{Const: "."},
				{IsParam: true, IsOptional: true, IsLast: true, EndsAtSlash: true},
			},
			params:     []string{"day", "month", "year"},
			minSlashes: 2,
		}},
		{pattern: "/*v1*/proxy", want: routeParser{
			segs: []routeSegment{
				{Const: "/", HasOptionalSlash: true},
				{IsParam: true, IsGreedy: true, IsOptional: true, Const: "v1", PartCount: 1},
				{Const: "v1"},
				{IsParam: true, IsGreedy: true, IsOptional: true, Const: "/proxy", PartCount: 1},
				{Const: "/proxy", IsLast: true},
			},
			params:        []string{"*1", "*2"},
			wildCardCount: 2,
			minSlashes:    1,
		}},
	} {
		require.Equal(t, tc.want, parseRoute(tc.pattern, regexp.MustCompile), "route: '%s'", tc.pattern)
	}
}

// slashesOf is the pathSlashes of path, found a byte at a time.
func slashesOf(path string) pathSlashes {
	var s pathSlashes
	for i := range len(path) {
		if path[i] != slashDelimiter {
			continue
		}
		s.count++
		if i < slashBits {
			s.bits |= 1 << i
		}
	}
	return s
}

// Test_PathSlashes_Next compares next with a plain search from every byte of paths that end around, or have a slash
// around, the last byte bits covers, with the slashes known and unknown.
func Test_PathSlashes_Next(t *testing.T) {
	t.Parallel()
	for n := 1; n <= slashBits+8; n++ {
		for _, tail := range []string{"", "/", "/a", "/a/", "//", "/abcdefgh/ij"} {
			path := "/" + strings.Repeat("x", n-1) + tail
			for from := range len(path) + 1 {
				want := len(path)
				if i := strings.IndexByte(path[from:], '/'); i != -1 {
					want = from + i
				}
				require.Equal(t, want, slashesOf(path).next(path, from), "%q from %d", path, from)
				require.Equal(t, want, pathSlashes{}.next(path, from), "%q from %d", path, from)
			}
		}
	}
}

func Test_Path_matchParams(t *testing.T) {
	t.Parallel()
	var ctxParams [maxParams]string
	for _, testCollection := range routeTestCases {
		parser := parseRoute(testCollection.pattern, regexp.MustCompile)
		prefix := parseRoute(testCollection.pattern, regexp.MustCompile)
		prefix.markTail() // as register does for a Use prefix
		for _, c := range testCollection.testCases {
			p := &parser
			if c.partialCheck {
				p = &prefix
			}
			match := p.getMatch(c.url, c.url, &ctxParams, slashesOf(c.url), c.partialCheck)
			require.Equal(t, c.match, match, "route: '%s', url: '%s'", testCollection.pattern, c.url)
			if match && len(c.params) > 0 {
				require.Equal(t, c.params[0:len(c.params)], ctxParams[0:len(c.params)], "route: '%s', url: '%s'", testCollection.pattern, c.url)
			}
		}
	}
}

func Test_Route_OptionalParamDoesNotSwallowSlash(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/api/:day-:month?-:year?", func(c Ctx) error {
		return c.SendString("day=" + c.Params("day") + " month=" + c.Params("month"))
	})

	apptest.Expect(t, app, "/api/1-/-", StatusNotFound)
}

// A constraint kept from an earlier parse rules out ParamTail as one the pattern names does; no mount reaches this
// today, since every name a writer resolved resolves again, so the parser is checked directly.
func Test_RouteParser_KeepConstraintsMarksParamTails(t *testing.T) {
	t.Parallel()
	parser := parseRoute("/files/:name.json/*", nil)
	require.True(t, parser.segs[1].ParamTail)
	constrained := parseRoute("/files/:name<int>.json/*", nil)
	require.False(t, constrained.segs[1].ParamTail)
	parser.keepConstraints(constrained.paramConstraints(), nil)
	require.Equal(t, constrained.paramConstraints(), parser.paramConstraints())
	require.False(t, parser.segs[1].ParamTail)
}

// Test_Path_ParameterEndChars_MatchesRouteGrammar pins the shared set against
// the delimiter constants it is built from but no longer names, so widening the
// route grammar has to reach the client's copy too (#4635).
func Test_Path_ParameterEndChars_MatchesRouteGrammar(t *testing.T) {
	t.Parallel()
	var want [256]bool
	want[optionalParam] = true
	want[paramStarterChar] = true
	want[escapeChar] = true
	for _, delimiter := range routeDelimiter {
		want[delimiter] = true
	}

	require.Equal(t, want, parameterEndChars)
}

func Test_RouteParser_SlashBounds(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		pattern    string
		minSlashes int32
		maxSlashes int32
		maxBounded bool
	}{
		{pattern: "/", minSlashes: 0, maxSlashes: 1, maxBounded: true},
		{pattern: "/api/v1/const", minSlashes: 3, maxSlashes: 3, maxBounded: true},
		{pattern: "/api/v1/:param", minSlashes: 3, maxSlashes: 3, maxBounded: true},
		{pattern: "/api/v1/:param?", minSlashes: 2, maxSlashes: 3, maxBounded: true},
		{pattern: "/api/v1/:param/fixedEnd", minSlashes: 4, maxSlashes: 4, maxBounded: true},
		// greedy parameters match across '/', so no upper bound
		{pattern: "/api/*", minSlashes: 1},
		{pattern: "/api/+", minSlashes: 2},
		// optional segments drop their leading slashes from the lower bound
		{pattern: "/api/:day/:month?/:year?", minSlashes: 2, maxSlashes: 4, maxBounded: true},
		// single-byte compare parts have no slash guard in findParamLen,
		// so such parameters can swallow '/' and the max is unbounded
		{pattern: "/api/v1/:a-:b", minSlashes: 3},
		{pattern: "/api/:day.:month?.:year?", minSlashes: 2},
		// successive parameters consume one byte each, possibly a '/'
		{pattern: "/test:sign:param", minSlashes: 1},
		// multi-byte compare parts reject slashes, so bounds stay exact
		{pattern: "/shop/product/::filter/color::color/size::size", minSlashes: 5, maxSlashes: 5, maxBounded: true},
		{pattern: "/v1/some/resource/name\\:customVerb", minSlashes: 4, maxSlashes: 4, maxBounded: true},
	}
	for _, tc := range testCases {
		parser := parseRoute(tc.pattern, regexp.MustCompile)
		require.Equal(t, tc.minSlashes, parser.minSlashes, "route: '%s' minSlashes", tc.pattern)
		require.Equal(t, tc.maxSlashes, parser.maxSlashes, "route: '%s' maxSlashes", tc.pattern)
		require.Equal(t, tc.maxBounded, parser.maxBounded, "route: '%s' maxBounded", tc.pattern)
	}
}

// pathTestPairs returns the concatenation of every ordered pair of items, an
// item paired with itself included.
func pathTestPairs(items []string) []string {
	pairs := make([]string, 0, len(items)*len(items))
	for _, first := range items {
		for _, second := range items {
			pairs = append(pairs, first+second)
		}
	}
	return pairs
}

// Test_Route_Match_SlashBoundsDifferential generatively proves the slash-count
// quick-reject and the probe compare in Route.match are transparent: for every
// generated pattern and path, the filtered Route.match must agree with a raw
// getMatch. It needs no hand-authored expectations, so it also binds pattern
// shapes nobody thought to add to the fixture.
func Test_Route_Match_SlashBoundsDifferential(t *testing.T) {
	t.Parallel()
	segments := []string{
		"/api", "/foo/", "/:a", "/:b?", "/*", "/+", "/:a-:b", "/:f.:e?",
		":tail", "/::c", "/:x:y", "/name\\:verb", "/:p/fixed",
		// probe shapes
		"/:a/:b/fixed", "/:p/verylongconstantsegment", "/x/:y/z/", "/:q/a/b/c",
		"/:a?/fixed", "/:x:y/fixed", "/*/fixed", "/:s<int>/x",
	}
	// patterns: every single segment and every ordered pair
	patterns := append(slices.Clone(segments), pathTestPairs(segments)...)

	pieces := []string{
		"", "/a", "/a/b", "/a-b", "/a.b", "/x/y-z", "/enti/ty-x", "/a/",
		"/:c", "/api", "/api/foo/bar", "/name:verb", "/fixed",
		"/a/fixed", "/a/b/fixed", "/fixedx", "/verylongconstantsegment",
		"/verylongconstantsegmentx", "/x/1/z", "/x/1/z/", "/1/a/b/c", "//fixed",
		"/" + strings.Repeat("n", slashBits-3), // what follows it lies across the end of pathSlashes.bits
	}
	// paths: every ordered pair of pieces (skipping the empty result)
	paths := slices.DeleteFunc(pathTestPairs(pieces), func(path string) bool { return path == "" })

	for _, pattern := range patterns {
		parser := parseRoute(pattern, regexp.MustCompile)
		if len(parser.params) == 0 {
			// non-parametric routes never take the filtered getMatch path
			continue
		}
		route := &Route{routeParser: &parser, Params: parser.params, path: pattern, Path: pattern}
		for _, use := range []bool{false, true} {
			route.use = use
			for _, path := range paths {
				// the zero value is the "unknown" state, which must bypass the filters
				for _, slashes := range []pathSlashes{slashesOf(path), {}} {
					var filteredParams, rawParams [maxParams]string
					filtered := route.match(path, path, &filteredParams, slashes)
					raw := parser.getMatch(path, path, &rawParams, pathSlashes{}, use)
					if filtered != raw {
						t.Fatalf("filter changed outcome: pattern %q, path %q, use %v, slashes %v: filtered=%v raw=%v",
							pattern, path, use, slashes, filtered, raw)
					}
					if raw {
						require.Equal(t, rawParams[:len(parser.params)], filteredParams[:len(parser.params)],
							"params diverged: pattern %q, path %q, use %v", pattern, path, use)
					}
				}
			}
		}
	}
}

// Test_Route_Match_SlashBoundsConsistency proves the slash-count quick-reject in
// Route.match never flips the outcome of the exhaustive matching fixture. Only
// parametric patterns are checked, since only they take the filtered path.
func Test_Route_Match_SlashBoundsConsistency(t *testing.T) {
	t.Parallel()
	for _, testCollection := range routeTestCases {
		parser := parseRoute(testCollection.pattern, regexp.MustCompile)
		if len(parser.params) == 0 {
			continue
		}
		route := &Route{
			routeParser: &parser,
			Params:      parser.params,
			path:        testCollection.pattern,
			Path:        testCollection.pattern,
		}
		prefix := parseRoute(testCollection.pattern, regexp.MustCompile)
		prefix.markTail()
		for _, c := range testCollection.testCases {
			route.use = c.partialCheck
			route.routeParser = &parser
			if c.partialCheck {
				route.routeParser = &prefix
			}
			var ctxParams [maxParams]string
			match := route.match(c.url, c.url, &ctxParams, slashesOf(c.url))
			require.Equal(t, c.match, match, "route: '%s', url: '%s'", testCollection.pattern, c.url)
			if match && len(c.params) > 0 {
				require.Equal(t, c.params[0:len(c.params)], ctxParams[0:len(c.params)], "route: '%s', url: '%s'", testCollection.pattern, c.url)
			}
		}
	}
}

func Test_RoutePatternMatch(t *testing.T) {
	t.Parallel()
	for _, testCase := range routeTestCases {
		for _, c := range testCase.testCases {
			// skip all cases for partial checks
			if c.partialCheck {
				continue
			}
			match := RoutePatternMatch(c.url, testCase.pattern)
			require.Equal(t, c.match, match, "route: '%s', url: '%s'", testCase.pattern, c.url)
		}
	}
}

func TestHasPartialMatchBoundary(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name          string
		path          string
		matchedLength int
		expected      bool
	}{
		{name: "negative length", path: "/demo", matchedLength: -1, expected: false},
		{name: "greater than length", path: "/demo", matchedLength: 6, expected: false},
		{name: "exact match", path: "/demo", matchedLength: len("/demo"), expected: true},
		{name: "zero length", path: "/demo", matchedLength: 0, expected: false},
		{name: "previous rune slash", path: "/demo/child", matchedLength: len("/demo/"), expected: true},
		{name: "next rune slash", path: "/demo/child", matchedLength: len("/demo"), expected: true},
		{name: "no boundary", path: "/demo/child", matchedLength: len("/dem"), expected: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, testCase.expected, hasPartialMatchBoundary(testCase.path, testCase.matchedLength))
		})
	}
}

func Test_Utils_GetTrimmedParam(t *testing.T) {
	t.Parallel()
	for param, want := range map[string]string{
		"":         "",
		"*":        "*",
		":param":   "param",
		":param1?": "param1",
		"noParam":  "noParam",
	} {
		require.Equal(t, want, GetTrimmedParam(param), "param %q", param)
	}
}

func Test_Utils_RemoveEscapeChar(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		":test\\:bla":  ":test:bla",
		"\\abc":        "abc",
		"noEscapeChar": "noEscapeChar",
	} {
		require.Equal(t, want, RemoveEscapeChar(in), "in %q", in)
	}
}

func Test_ConstraintCheckConstraint_InvalidMetadata(t *testing.T) {
	t.Parallel()
	bad := func(handler ConstraintHandler, name string, data ...string) Constraint {
		return *newConstraint(handler, name, data)
	}
	testCases := []struct {
		name       string
		param      string
		constraint Constraint
	}{
		{
			name: "minLen invalid metadata", param: "abcd",
			constraint: bad(minLenConstraintType{}, ConstraintMinLen, "abc"),
		},
		{
			name: "maxLen invalid metadata", param: "abcd",
			constraint: bad(maxLenConstraintType{}, ConstraintMaxLen, "abc"),
		},
		{name: "len invalid metadata", param: "abcd", constraint: bad(lenConstraintType{}, ConstraintLen, "abc")},
		{
			name: "betweenLen invalid first metadata", param: "abcd",
			constraint: bad(betweenLenConstraintType{}, ConstraintBetweenLen, "abc", "5"),
		},
		{
			name: "betweenLen invalid second metadata", param: "abcd",
			constraint: bad(betweenLenConstraintType{}, ConstraintBetweenLen, "1", "abc"),
		},
		{name: "min invalid metadata", param: "10", constraint: bad(minConstraintType{}, ConstraintMin, "abc")},
		{name: "max invalid metadata", param: "10", constraint: bad(maxConstraintType{}, ConstraintMax, "abc")},
		{
			name: "range invalid first metadata", param: "7",
			constraint: bad(rangeConstraintType{}, ConstraintRange, "abc", "10"),
		},
		{
			name: "range invalid second metadata", param: "7",
			constraint: bad(rangeConstraintType{}, ConstraintRange, "1", "abc"),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			require.False(t, testCase.constraint.CheckConstraint(testCase.param))
		})
	}
}

func Test_Constraint_NumericArgsIgnoreWhitespace(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		pattern string
		path    string
		match   bool
	}{
		{pattern: "/:id<range(1, 10)>", path: "/5", match: true},
		{pattern: "/:id<range(1, 10)>", path: "/11", match: false},
		{pattern: "/:id<range( 1 ,10 )>", path: "/10", match: true},
		{pattern: "/:id<min( 5 )>", path: "/5", match: true},
		{pattern: "/:id<min( 5 )>", path: "/4", match: false},
		{pattern: "/:id<max( 5 )>", path: "/5", match: true},
		{pattern: "/:name<betweenLen(2, 4)>", path: "/abc", match: true},
		{pattern: "/:name<betweenLen(2, 4)>", path: "/abcde", match: false},
		{pattern: "/:name<minLen( 3)>", path: "/abc", match: true},
		{pattern: "/:name<maxLen( 3)>", path: "/abc", match: true},
		{pattern: "/:name<len( 3)>", path: "/abc", match: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.pattern+" "+testCase.path, func(t *testing.T) {
			t.Parallel()
			parser := parseRoute(testCase.pattern, nil)
			var params [maxParams]string
			require.Equal(t, testCase.match, parser.getMatch(testCase.path, testCase.path, &params, slashesOf(testCase.path), false))
		})
	}
}

func Test_Constraint_NameIgnoresWhitespace(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		pattern string
		path    string
		match   bool
	}{
		{pattern: "/:id<int; min(5)>", path: "/5", match: true},
		{pattern: "/:id<int; min(5)>", path: "/3", match: false},
		{pattern: "/:id< int >", path: "/5", match: true},
		{pattern: "/:id< int >", path: "/abc", match: false},
		{pattern: "/:id<min (5)>", path: "/3", match: false},
		{pattern: "/:name<minLen(3) ; maxLen(5)>", path: "/abcd", match: true},
		{pattern: "/:name<minLen(3) ; maxLen(5)>", path: "/abcdefgh", match: false},
		{pattern: "/:name< regex(^a+$) >", path: "/aaa", match: true},
		{pattern: "/:name< regex(^a+$) >", path: "/abc", match: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.pattern+" "+testCase.path, func(t *testing.T) {
			t.Parallel()
			parser := parseRoute(testCase.pattern, nil)
			var params [maxParams]string
			require.Equal(t, testCase.match, parser.getMatch(testCase.path, testCase.path, &params, slashesOf(testCase.path), false))
		})
	}
}

// A custom constraint can be costly, so it is only asked about a value that the pattern goes on behind.
func Test_Constraint_AskedOnlyWhereThePatternGoesOn(t *testing.T) {
	t.Parallel()
	calls := 0
	parser := parseRoute("/a/:id<counting>/end", nil, countingConstraint{calls: &calls})
	var params [maxParams]string
	for path, want := range map[string]int{"/a/1/end": 1, "/a/1/other": 0, "/a/1/en": 0, "/a//end": 0, "/b/1/end": 0} {
		for _, slashes := range []pathSlashes{slashesOf(path), {}} {
			calls = 0
			require.False(t, parser.getMatch(path, path, &params, slashes, false), path)
			require.Equal(t, want, calls, path)
		}
	}
}

func Test_ConstraintCheckConstraint_NilRegexMatcher(t *testing.T) {
	t.Parallel()
	constraint := *newConstraint(regexConstraintType{}, ConstraintRegex, []string{"("})

	require.NotPanics(t, func() { require.False(t, constraint.CheckConstraint("123")) })
}

func Benchmark_Utils_RemoveEscapeChar(b *testing.B) {
	b.ReportAllocs()
	var res string
	for b.Loop() {
		res = RemoveEscapeChar(":test\\:bla")
	}

	require.Equal(b, ":test:bla", res)
}

func Benchmark_Path_matchParams(t *testing.B) {
	var ctxParams [maxParams]string
	for _, testCollection := range benchmarkCases {
		parser := parseRoute(testCollection.pattern, regexp.MustCompile)
		for _, c := range testCollection.testCases {
			var matchRes bool
			state := "match"
			if !c.match {
				state = "not match"
			}
			slashes := slashesOf(c.url)
			t.Run(testCollection.pattern+"_"+state+"_"+c.url, func(b *testing.B) {
				for b.Loop() {
					if match := parser.getMatch(c.url, c.url, &ctxParams, slashes, c.partialCheck); match {
						matchRes = true
					}
				}
				require.Equal(t, c.match, matchRes, "route: '%s', url: '%s'", testCollection.pattern, c.url)
				if matchRes && len(c.params) > 0 {
					require.Equal(t, c.params[0:len(c.params)-1], ctxParams[0:len(c.params)-1], "route: '%s', url: '%s'", testCollection.pattern, c.url)
				}
			})
		}
	}
}

func Benchmark_Path_OptionalMiss(b *testing.B) {
	for _, tc := range []struct {
		name         string
		pattern      string
		path         string
		partialCheck bool
	}{
		{"before_optional", "/api/:version?/users", "/en/pricing", false},
		{"empty_optional", "/:lang?/users", "/", false},
		{"missing_literal", "/:lang?/users", "/en/pricing", false},
		{"api_missing_literal", "/api/:version?/users", "/api/v1/pricing", false},
		{"partial_boundary", "/:lang?/user", "/en/users", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			parser := parseRoute(tc.pattern, regexp.MustCompile)
			var params [maxParams]string
			slashes := slashesOf(tc.path)
			require.False(b, parser.getMatch(tc.path, tc.path, &params, slashes, tc.partialCheck))
			b.ReportAllocs()
			var matched bool
			for b.Loop() {
				matched = parser.getMatch(tc.path, tc.path, &params, slashes, tc.partialCheck)
			}
			require.False(b, matched)
		})
	}
}

func Benchmark_ConstraintExecution(b *testing.B) {
	var ctxParams [maxParams]string
	var match bool

	constraintPatterns := []struct {
		name    string
		pattern string
		url     string
	}{
		{"int", "/api/:id<int>", "/api/12345"},
		{"bool", "/api/:flag<bool>", "/api/true"},
		{"float", "/api/:val<float>", "/api/3.14"},
		{"alpha", "/api/:name<alpha>", "/api/hello"},
		{"guid", "/api/:id<guid>", "/api/12345678-1234-1234-1234-123456789abc"},
		{"minLen", "/api/:name<minLen(3)>", "/api/hello"},
		{"maxLen", "/api/:name<maxLen(10)>", "/api/hello"},
		{"len", "/api/:name<len(5)>", "/api/hello"},
		{"betweenLen", "/api/:name<betweenLen(2,10)>", "/api/hello"},
		{"min", "/api/:id<min(5)>", "/api/10"},
		{"max", "/api/:id<max(100)>", "/api/10"},
		{"range", "/api/:id<range(1,20)>", "/api/10"},
		{"datetime", "/api/:date<datetime(2006-01-02)>", "/api/2024-01-15"},
		{"regex", "/api/:id<regex(^[0-9]+$)>", "/api/12345"},
	}

	for _, tc := range constraintPatterns {
		b.Run(tc.name, func(b *testing.B) {
			parser, slashes := parseRoute(tc.pattern, regexp.MustCompile), slashesOf(tc.url)
			for b.Loop() {
				match = parser.getMatch(tc.url, tc.url, &ctxParams, slashes, false)
			}
		})
	}
	_ = match
}

func Benchmark_RoutePatternMatch(t *testing.B) {
	for _, testCollection := range benchmarkCases {
		for _, c := range testCollection.testCases {
			// skip all cases for partial checks
			if c.partialCheck {
				continue
			}
			var matchRes bool
			state := "match"
			if !c.match {
				state = "not match"
			}
			t.Run(testCollection.pattern+"_"+state+"_"+c.url, func(b *testing.B) {
				for b.Loop() {
					if match := RoutePatternMatch(c.url, testCollection.pattern); match {
						matchRes = true
					}
				}
				require.Equal(t, c.match, matchRes, "route: '%s', url: '%s'", testCollection.pattern, c.url)
			})
		}
	}
}

func Test_Route_TooManyParams_Panic(t *testing.T) {
	t.Parallel()
	parse := func(route string) { parseRoute(route, regexp.MustCompile) }
	register := func(route string) { New().Get(route, func(c Ctx) error { return c.SendString("test") }) }
	for _, tc := range []struct {
		add  func(route string) // parses or registers the route
		name string
		n    int // parameters in the route
	}{
		{name: "exactly_maxParams", add: parse, n: maxParams},
		{name: "maxParams_plus_one", add: parse, n: maxParams + 1},
		{name: "35_params", add: parse, n: maxParams + 5},
		{name: "register_via_Get", add: register, n: maxParams + 1},
		{name: "register_maxParams_works", add: register, n: maxParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			route := paramsRoute(t, tc.n)
			if tc.n <= maxParams {
				require.NotPanics(t, func() { tc.add(route) })
				return
			}
			want := fmt.Sprintf("Route '%s' has %d parameters, which exceeds the maximum of 30", route, tc.n)
			require.PanicsWithValue(t, want, func() { tc.add(route) })
		})
	}
}

// paramsRoute generates a route with n parameters for testing parseRoute maxParams condition.
// Returns a route in the format "/:p1/:p2/:p3/.../:pN"
func paramsRoute(t *testing.T, n int) string {
	t.Helper()
	params := make([]string, n)
	for i := range params {
		params[i] = fmt.Sprintf(":p%d", i+1)
	}
	return "/" + strings.Join(params, "/")
}

// Test_RegexHandler_Default verifies Fiber defaults RegexHandler to regexp.MustCompile.
func Test_RegexHandler_Default(t *testing.T) {
	t.Parallel()
	app := New()

	require.NotNil(t, app.config.RegexHandler)
	require.Equal(t, reflect.ValueOf(regexp.MustCompile).Pointer(), reflect.ValueOf(app.config.RegexHandler).Pointer())

	app.Get("/api/:id<regex(\\d+)>", func(c Ctx) error { return c.SendString("matched") })

	apptest.Expect(t, app, "/api/123", StatusOK)
}

// mockRegexCompiler is a mock implementation of regex matching for testing
type mockRegexCompiler struct {
	*regexp.Regexp
	matchCalled bool
}

func (m *mockRegexCompiler) MatchString(s string) bool {
	m.matchCalled = true
	return m.Regexp.MatchString(s)
}

type matchOnlyRegexCompiler struct {
	re *regexp.Regexp
}

func (m *matchOnlyRegexCompiler) MatchString(s string) bool {
	return m.re.MatchString(s)
}

type regexPattern string

// mockRegexHandler is a mock regex handler function for testing
func mockRegexHandler(lastPattern *string, compileCalled *bool) any {
	return func(pattern string) regexMatcher {
		*compileCalled = true
		*lastPattern = pattern
		return &mockRegexCompiler{Regexp: regexp.MustCompile(pattern)}
	}
}

func Test_RegexHandler_Custom(t *testing.T) {
	t.Parallel()
	var lastPattern string
	var compileCalled bool
	app := New(Config{RegexHandler: mockRegexHandler(&lastPattern, &compileCalled)})
	app.Get("/api/:id<regex(\\d+)>", func(c Ctx) error { return c.SendString("matched") })

	require.True(t, compileCalled, "RegexHandler should have been called")
	require.Equal(t, `\d+`, lastPattern, "Pattern should match")
	apptest.Expect(t, app, "/api/123", StatusOK)
	apptest.Expect(t, app, "/api/abc", StatusNotFound)
}

// Test_RegexHandler_MatchOnlyCompiler verifies Fiber accepts compilers that only implement MatchString.
func Test_RegexHandler_MatchOnlyCompiler(t *testing.T) {
	t.Parallel()
	var compileCalled bool

	app := New(Config{
		RegexHandler: func(pattern string) *matchOnlyRegexCompiler {
			compileCalled = true
			return &matchOnlyRegexCompiler{re: regexp.MustCompile(pattern)}
		},
	})

	app.Get("/api/:id<regex(\\d+)>", func(c Ctx) error { return c.SendString("matched") })

	require.True(t, compileCalled)

	apptest.Expect(t, app, "/api/123", StatusOK)
}

// Test_RegexHandler_DefaultCompilerPreservesConstraintField verifies stdlib handlers still populate the exported regexp field.
func Test_RegexHandler_DefaultCompilerPreservesConstraintField(t *testing.T) {
	t.Parallel()
	parser := parseRoute("/api/:id<regex(\\d+)>", regexp.MustCompile)
	require.Len(t, parser.segs, 2)
	require.Len(t, parser.constraintsOf(0), 1)
	require.NotNil(t, parser.constraints[0][0].RegexCompiler)
	require.True(t, parser.constraints[0][0].matchConstraint("123"))
	require.False(t, parser.constraints[0][0].matchConstraint("abc"))
}

func Test_RegexHandler_CustomCompilerUsesSegmentMatcher(t *testing.T) {
	t.Parallel()
	parser := parseRoute("/api/:id<regex(\\d+)>", func(pattern string) *matchOnlyRegexCompiler {
		return &matchOnlyRegexCompiler{re: regexp.MustCompile(pattern)}
	})
	require.Len(t, parser.segs, 2)
	require.Len(t, parser.constraintsOf(0), 1)
	require.True(t, parser.constraints[0][0].matchConstraint("123"))
	require.False(t, parser.constraints[0][0].matchConstraint("abc"))
}

// Test_RoutePatternMatch_UnrootedPath pins the boundary of the path contract:
// the empty string is read as "/", and any other string without a leading
// slash matches no pattern, the root wildcard included, even though the router
// roots such a request target before matching it.
func Test_RoutePatternMatch_UnrootedPath(t *testing.T) {
	t.Parallel()
	require.True(t, RoutePatternMatch("", "/"))
	require.True(t, RoutePatternMatch("", "/*"))
	require.True(t, RoutePatternMatch("/", "/"))
	require.True(t, RoutePatternMatch("/*", "/*"))

	for _, path := range []string{"*", "user/john", "a/../b", "admin//secret"} {
		for _, pattern := range []string{"/*", "/+", "/:name", "/user/:name", "*"} {
			require.False(t, RoutePatternMatch(path, pattern), "path=%q pattern=%q", path, pattern)
			require.False(t, RoutePatternMatch(path, pattern, Config{StrictRouting: true, CaseSensitive: true}), "path=%q pattern=%q", path, pattern)
		}
	}
}

func Test_RoutePatternMatch_WithRegex(t *testing.T) {
	t.Parallel()
	require.True(t, RoutePatternMatch("/api/123", "/api/:id<regex(\\d+)>"))
	require.False(t, RoutePatternMatch("/api/abc", "/api/:id<regex(\\d+)>"))

	var lastPattern string
	var compileCalled bool
	require.True(t, RoutePatternMatch("/api/123", "/api/:id<regex(\\d+)>", Config{
		RegexHandler: mockRegexHandler(&lastPattern, &compileCalled),
	}))
	require.True(t, compileCalled, "RegexHandler should have been called")
}

func Test_RegexHandler_ComplexPattern(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/date/:date<regex(\\d{4}-\\d{2}-\\d{2})>", func(c Ctx) error {
		return c.SendString("date: " + c.Params("date"))
	})

	apptest.Expect(t, app, "/date/2024-01-15", 200)
	apptest.Expect(t, app, "/date/2024-1-5", 404)
}

// Test_RegexHandler_InvalidConfigurationPanics verifies invalid handlers fail fast.
func Test_RegexHandler_InvalidConfigurationPanics(t *testing.T) {
	t.Parallel()
	var typedNil func(string) *regexp.Regexp
	const notFunction = "fiber: Config.RegexHandler must be a non-nil function"
	const badSignature = "fiber: Config.RegexHandler must have signature func(string) T"
	for _, tc := range []struct {
		handler any
		name    string
		want    string
	}{
		{name: "typed_nil_function", handler: typedNil, want: notFunction},
		{name: "non_function", handler: "invalid", want: notFunction},
		{name: "invalid_signature", handler: func(int) *regexp.Regexp { return nil }, want: badSignature},
		{name: "named_string_parameter", handler: func(regexPattern) *regexp.Regexp { return nil }, want: badSignature},
		{
			name: "invalid_return_type", handler: func(string) string { return "" },
			want: "fiber: Config.RegexHandler return type must support MatchString(string) bool",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.PanicsWithValue(t, tc.want, func() { New(Config{RegexHandler: tc.handler}) })
		})
	}
}

func Test_RegexHandler_NilReturnPanics(t *testing.T) {
	t.Parallel()
	app := New(Config{RegexHandler: func(string) *regexp.Regexp { return nil }})

	require.PanicsWithValue(t, "fiber: Config.RegexHandler must not return nil", func() {
		app.Get("/api/:id<regex(\\d+)>", func(c Ctx) error { return c.SendString("matched") })
	})
}

// Test_RoutePatternMatch_NormalizesInputs covers the guards that run before any
// parsing: an empty path and an empty or slash-less pattern are all coerced to
// the forms the router itself registers, so callers do not have to pre-normalize.
func Test_RoutePatternMatch_NormalizesInputs(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name    string
		path    string
		pattern string
		want    bool
	}{
		{name: "empty pattern becomes root", path: "/", pattern: "", want: true},
		{name: "empty pattern does not match a child", path: "/a", pattern: "", want: false},
		{name: "empty path becomes root", path: "", pattern: "/", want: true},
		{name: "both empty", path: "", pattern: "", want: true},
		{name: "pattern gains a leading slash", path: "/a", pattern: "a", want: true},
		{name: "slash-less pattern with a param", path: "/1", pattern: ":id", want: true},
		{name: "slash-less pattern that should not match", path: "/b", pattern: "a", want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, RoutePatternMatch(tc.path, tc.pattern), "path=%q pattern=%q", tc.path, tc.pattern)
		})
	}
}

func Test_RoutePatternMatch_InvalidRegexHandlerPanics(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "fiber: Config.RegexHandler must be a non-nil function", func() {
		RoutePatternMatch("/api/123", "/api/:id<regex(\\d+)>", Config{RegexHandler: "invalid"})
	})
}

// Test_RouteParser_ConstParamShape pins which patterns the "/const/:param"
// specialization claims. A gate that silently stops firing turns the
// specialization into dead code, and one that fires too widely is a
// correctness bug, so both directions are asserted.
func Test_RouteParser_ConstParamShape(t *testing.T) {
	t.Parallel()
	specialized := []string{"/user/keys/:key_id", "/api/v1/:param", "/:param", "/a/:b", "/repos/:owner", "/x/:y"}
	generic := []string{
		"/", "/const", "/*", "/+", "/api/*", "/api/+",
		"/api/:a/:b",           // two params
		"/api/:a/fixed",        // param not last
		"/api/:a?",             // optional param (const carries the optional slash)
		"/apix:a?",             // optional param with no optional slash on the const
		"/api/:a<int>",         // constrained param
		"/api/:a-:b",           // adjacent params
		"/api/",                // no param at all
		"/user/keys/:id/extra", // trailing const
	}

	for _, pattern := range specialized {
		parser := parseRoute(pattern, regexp.MustCompile)
		require.True(t, parser.constParam, "expected specialization for %q", pattern)
	}
	for _, pattern := range generic {
		parser := parseRoute(pattern, regexp.MustCompile)
		require.False(t, parser.constParam, "unexpected specialization for %q", pattern)
	}
}

// Test_RouteParser_Probe pins which patterns get a probe and what it holds.
func Test_RouteParser_Probe(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		pattern string
		want    constProbe
	}{
		// no parameter, or nothing after it
		{pattern: "/", want: constProbe{}},
		{pattern: "/api/v1/const", want: constProbe{}},
		{pattern: "/api/:id", want: constProbe{}},
		{pattern: "/api/:id/", want: constProbe{}},
		{pattern: "/repos/:owner/:repo", want: constProbe{}},
		// first constant after a parameter; skip counts the lone '/' in between
		{pattern: "/:p/fixed", want: newConstProbe("/fixed", 1, 0)},
		{pattern: "/repos/:owner/:repo/issues", want: newConstProbe("/issues", 7, 1)},
		{pattern: "/repos/:owner/:repo/issues/:number", want: newConstProbe("/issues/", 7, 1)},
		{pattern: "/:a/:b/:c/fixed", want: newConstProbe("/fixed", 1, 2)},
		{pattern: "/api/:a/b/:c/dd/:e", want: newConstProbe("/b/", 5, 0)},
		{pattern: "/api/:a<int>/x", want: newConstProbe("/x", 5, 0)},
		{pattern: "/v1/some/resource/:name/x", want: newConstProbe("/x", 18, 0)},
		// longer than a word: the first word is the probe
		{pattern: "/api/:v/collaborators/:user", want: newConstProbe("/collabo", 5, 0)},
		// a trailing '/' getMatch may drop is left out of the probe
		{pattern: "/user/:name/keys/", want: newConstProbe("/keys", 6, 0)},
		{pattern: "/api/:a/x/:b?/y", want: newConstProbe("/x", 5, 0)},
		// parameters that do not end at the next '/'
		{pattern: "/api/*/x", want: constProbe{}},
		{pattern: "/api/+/x", want: constProbe{}},
		{pattern: "/api/:a?/x", want: constProbe{}},
		{pattern: "/api/:a:b/x", want: constProbe{}},
		{pattern: "/api/:a-:b/x", want: constProbe{}},
		{pattern: "/files/:name.json/:x", want: constProbe{}},
		{pattern: "/v1/some/resource/:name\\:customVerb", want: constProbe{}},
		// a droppable trailing '/' on the leading constant moves the first parameter
		{pattern: "/api/:a?/:b/x", want: constProbe{}},
	}
	for _, tc := range testCases {
		parser := parseRoute(tc.pattern, regexp.MustCompile)
		require.Equal(t, tc.want, parser.probe, "route: '%s'", tc.pattern)
	}

	// reset must not carry a probe over into RoutePatternMatch's pooled parser
	parser := parseRoute("/:p/fixed", regexp.MustCompile)
	require.NotZero(t, parser.probe.mask)
	parser.reset()
	require.Equal(t, constProbe{}, parser.probe)
}

// pathTestRejects asserts that probe rejects every one of paths outright when
// want is set, and rejects none of them otherwise.
func pathTestRejects(t *testing.T, probe constProbe, want bool, paths ...string) {
	t.Helper()

	for _, path := range paths {
		require.Equal(t, want, probe.rejects(path), "path %q", path)
	}
}

// Test_ConstProbe_Rejects pins the probe compare and the paths it rejects outright.
func Test_ConstProbe_Rejects(t *testing.T) {
	t.Parallel()
	probe := newConstProbe("/issues/", 7, 1)

	pathTestRejects(t, probe, false, "/repos/a/b/issues/1", "/repos/a/b/issues/")
	pathTestRejects(t, probe, true, "/repos/a/b/pulls/1")
	// compared in full
	pathTestRejects(t, probe, true, "/repos/a/b/issues", "/repos/a/b/issue")
	// too few slashes, or too short for the leading constant
	pathTestRejects(t, probe, true, "/repos/a/b", "/repos/a", "/repos/", "/repos", "")
	// the leading constant's own bytes are not compared here
	pathTestRejects(t, probe, false, "/xxxxx/a/b/issues/1")
	// slashes in a later word, in the overlapping tail, and at the end
	pathTestRejects(t, probe, false, "/repos/abcdefghijklmnop/b/issues/1", "/repos/abcdefghijklmnop/qrstuvwxyz/issues/")
	pathTestRejects(t, probe, true,
		"/repos/abcdefghijklmnop/qrstuvwxyz", "/repos/abcdefghijklmnop/qrstuvwxyz/", "/repos/abcdefghijklmnop/",
		"/repos/abcdefghi/", "/repos/abcdefghi")

	// a short probe masks the lanes past it; skip 0 follows the first parameter
	short := newConstProbe("/x", 3, 0)
	pathTestRejects(t, short, false, "/a/b/x", "/a/b/xyz/q")
	pathTestRejects(t, short, true, "/a/b/y", "/a/b/", "/a/b", "/a/", "/a/bcdefghijklmnop")
	pathTestRejects(t, short, false, "/a/bcdefghijklmnop/x")

	// every parameter and tail length around the word boundaries
	deep := newConstProbe("/k", 3, 1)
	for paramLen := range 20 {
		for tailLen := range 20 {
			path := "/a/" + strings.Repeat("p", paramLen) + "/" + strings.Repeat("q", tailLen)
			require.True(t, deep.rejects(path), "path %q lacks a second slash after the parameter", path)
			require.False(t, deep.rejects(path+"/k"), "path %q has the constant at the second slash", path+"/k")
			require.False(t, deep.rejects(path+"/kj"), "path %q: the bytes after the constant are getMatch's business", path+"/kj")
			require.True(t, deep.rejects(path+"/j"), "path %q has a different byte at the second slash", path+"/j")
		}
	}
}

// Test_ProbeMemo_MatchesProbe pins that sharing locate among the probes of a
// scan changes no answer: a memo carried across the scan heads of probes at
// different slashes, in any order and back again, must reject exactly what
// each probe rejects on its own. Probes that share their from but not their
// skip, as "/:a/x" and "/:a/:b/x" do, read different slashes, so the memo
// must tell them apart.
func Test_ProbeMemo_MatchesProbe(t *testing.T) {
	t.Parallel()
	var probes []constProbe
	var heads []scanHead
	for _, pattern := range []string{
		"/repos/:owner/:repo/issues", "/repos/:owner/:repo/pulls/:number",
		"/repos/:owner/:repo/issues/:number", "/repos/:owner/pulls",
		"/:p/fixed", "/:a/:b/:c/fixed", "/api/:a/b/:c/dd/:e", "/api/:v/collaborators/:user",
		"/user/:name/keys/", "/v1/some/resource/:name/x", "/:a/x", "/:a/:b/x",
	} {
		probe := parseRoute(pattern, regexp.MustCompile).probe
		require.NotZero(t, probe.mask, "pattern %q must carry a probe", pattern)
		var head scanHead
		head.setProbe(probe)
		require.NotZero(t, head.probeLen, "pattern %q's probe must fit a scan head", pattern)
		probes = append(probes, probe)
		heads = append(heads, head)
	}
	paths := []string{
		"", "/", "/repos", "/repos/a/b", "/repos/a/b/issues", "/repos/a/b/issues/1",
		"/repos/a/b/pulls/2", "/repos/abcdefghijklmnop/qrstuvwxyz/issues/", "/repos/a/pulls",
		"/p/fixed", "/a/b/c/fixed", "/api/1/b/2/dd/3", "/api/v1/collaborators/octocat",
		"/user/bob/keys", "/user/bob/keys/", "/v1/some/resource/n/x", "/a/x", "/a/b/x", "/a/b/y",
	}

	for _, path := range paths {
		// Forward, backward and interleaved, so the memo is both hit and
		// replaced between probes that do and do not share a slash.
		order := make([]int, 0, 3*len(probes))
		for i := range probes {
			order = append(order, i)
		}
		for i := range probes {
			order = append(order, len(probes)-1-i)
		}
		for i := range probes {
			order = append(order, (i*5)%len(probes))
		}

		var memo probeMemo
		for _, i := range order {
			require.Equal(t, probes[i].rejects(path), memo.headRejects(&heads[i], path),
				"probe %d (from %d, skip %d) on %q", i, probes[i].from, probes[i].skip, path)
		}
	}
}

// Test_wordAt checks every offset of a few strings against a byte loop.
func Test_wordAt(t *testing.T) {
	t.Parallel()
	pack := func(s string) uint64 {
		var w uint64
		for i := 0; i < len(s) && i < 8; i++ {
			w |= uint64(s[i]) << (8 * i)
		}
		return w
	}
	for _, s := range []string{"", "/", "/a", "/abcdef", "/abcdefg", "/abcdefgh", "/abcdefghi", "/repos/a/b/issues/1"} {
		for i := 0; i <= len(s); i++ {
			require.Equal(t, pack(s[i:]), wordAt(s, i), "s=%q i=%d", s, i)
		}
	}
}

// Test_packConst pins the word and mask the prefix filter and probes are built from.
func Test_packConst(t *testing.T) {
	t.Parallel()
	word, mask := packConst("")
	require.Zero(t, word)
	require.Zero(t, mask)

	word, mask = packConst("/ab")
	require.Equal(t, uint64('/')|uint64('a')<<8|uint64('b')<<16, word)
	require.Equal(t, uint64(0xFFFFFF), mask)

	word, mask = packConst("/abcdefghij")
	require.Equal(t, pathHeadWord("/abcdefg"), word)
	require.Equal(t, ^uint64(0), mask)
}

// Test_RouteParser_ConstParamDifferential proves matchConstParam is a pure
// rewrite of the generic segment walk: for every specialized pattern and every
// path, the specialized and generic matchers must agree on both the outcome
// and the captured parameter. Running the two against each other is the whole
// safety argument for the specialization.
func Test_RouteParser_ConstParamDifferential(t *testing.T) {
	t.Parallel()
	prefixes := []string{"/", "/a/", "/user/keys/", "/api/v1/", "/verylongprefix/"}
	patterns := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		patterns = append(patterns, p+":id")
	}

	pieces := []string{
		"", "/", "/a", "/a/", "/a/b", "/a/b/c", "/user", "/user/",
		"/user/keys", "/user/keys/", "/user/keys/1337", "/user/keys/1337/x",
		"/api", "/api/v1", "/api/v1/", "/api/v1/x", "/api/v1/x/y",
		"/verylongprefix", "/verylongprefix/z", "/VERYLONGPREFIX/z",
	}
	paths := pathTestPairs(pieces)

	for _, pattern := range patterns {
		parser := parseRoute(pattern, regexp.MustCompile)
		require.True(t, parser.constParam, "pattern %q lost its specialization", pattern)

		// Same parser with the specialization switched off: segs is shared and
		// read-only, so this exercises the generic walk over identical data.
		fallback := parser
		fallback.constParam = false

		for _, path := range paths {
			for _, partialCheck := range []bool{false, true} {
				var got, want [maxParams]string
				gotOK := parser.getMatch(path, path, &got, slashesOf(path), partialCheck)
				wantOK := fallback.getMatch(path, path, &want, slashesOf(path), partialCheck)
				require.Equal(t, wantOK, gotOK,
					"outcome diverged: pattern %q, path %q, partialCheck %v", pattern, path, partialCheck)
				if wantOK {
					require.Equal(t, want[0], got[0],
						"param diverged: pattern %q, path %q, partialCheck %v", pattern, path, partialCheck)
				}
			}
		}
	}
}

// Test_RouteParser_ConstParamFixture runs the specialization against the
// exhaustive path-matching fixture, which covers pattern and URL shapes the
// generated set above does not reach.
func Test_RouteParser_ConstParamFixture(t *testing.T) {
	t.Parallel()
	checked := 0
	for _, testCollection := range routeTestCases {
		parser := parseRoute(testCollection.pattern, regexp.MustCompile)
		if !parser.constParam {
			continue
		}
		fallback := parser
		fallback.constParam = false

		for _, c := range testCollection.testCases {
			var got, want [maxParams]string
			gotOK := parser.getMatch(c.url, c.url, &got, slashesOf(c.url), c.partialCheck)
			wantOK := fallback.getMatch(c.url, c.url, &want, slashesOf(c.url), c.partialCheck)
			require.Equal(t, wantOK, gotOK, "route: '%s', url: '%s'", testCollection.pattern, c.url)
			if wantOK {
				require.Equal(t, want[0], got[0], "route: '%s', url: '%s'", testCollection.pattern, c.url)
			}
			checked++
		}
	}
	require.NotZero(t, checked, "fixture exercised no specialized routes")
}

// Test_RoutePatternMatch_MatchesRouter is a differential test: RoutePatternMatch
// documents itself as "see logic in (*Route).match and (*App).register", so for
// every pattern/path/config combination it must agree with what the router
// actually does. It caught RoutePatternMatch trimming trailing slashes from the
// pattern but not from the path.
func Test_RoutePatternMatch_MatchesRouter(t *testing.T) {
	t.Parallel()
	patterns := []string{
		"/", "/a", "/a/b", "/:id", "/a/:id", "/a/:id?", "/a/*", "/*", "/+",
		"/a/+", "/:a/:b", "/a-:b", "/a.:b", "/:a?/b", "/api/v1/:id/x",
		"/a/*/b", "/:id<int>", "/:id<minLen(3)>", "/a/:b?/c", "/ab/*",
		// Case-sensitive constraints: these are evaluated against the value
		// getMatch slices out of the untouched path, not the detection path.
		"/:id<regex(^[a-z]+$)>", "/:id<regex(^[A-Z]+$)>", "/:id<regex(^[^a-z]+$)>",
		"/user/:n<regex(^[A-Z][a-z]+$)>",
		// Escaped specials: register strips the escapes before deriving the
		// root/star flags, so the helper has to as well.
		`/\*`, `/\:id`, `/a\-b`,
	}
	paths := []string{
		"/", "/a", "/a/", "/a/b", "/a/b/", "/1", "/a/1", "/a/b/c",
		"/a-b", "/a.b", "/b", "/api/v1/9/x", "/a/x/b", "/abc", "/ab",
		"/a/b/c/d", "//", "/a//b", "/ab/", "/A", "/A/",
		"/ABC", "/Abc", "/user/John", "/a%2Fb", "/a%20b", "/a%41b",
		// Spellings the router normalizes before matching.
		"/a/./b", "/a/../b", "/./a", "/a/b/..", "/%61", "/a/%2e%2e/b", "/a%2e/b", "/%2561",
		// Escapes that are still there once the router has decoded the path.
		"/a/%252e%252e/b", "/a/b/%252e%252e", "/a%252Fb", "/%252561",
	}
	configs := []Config{
		{},
		{StrictRouting: true},
		{CaseSensitive: true},
		{StrictRouting: true, CaseSensitive: true},
		{UnescapePath: true},
		{UnescapePath: true, CaseSensitive: true},
		{UnescapePath: true, StrictRouting: true},
	}

	for _, cfg := range configs {
		name := fmt.Sprintf("strict=%v/casesensitive=%v/unescape=%v",
			cfg.StrictRouting, cfg.CaseSensitive, cfg.UnescapePath)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, pattern := range patterns {
				for _, path := range paths {
					app := New(cfg)
					matched := false
					routed := ""
					app.Use(func(c Ctx) error {
						routed = strings.Clone(c.Path())
						return c.Next()
					})
					app.Get(pattern, func(_ Ctx) error {
						matched = true
						return nil
					})

					apptest.Do(t, app, path, sweepTestConfig)

					require.Equal(t, matched, RoutePatternMatch(routed, pattern, cfg),
						"pattern=%q path=%q routed=%q", pattern, path, routed)
					// only without UnescapePath does the path as sent read like the routed one
					if !cfg.UnescapePath {
						require.Equal(t, matched, RoutePatternMatch(path, pattern, cfg),
							"pattern=%q path=%q", pattern, path)
					}
				}
			}
		})
	}
}

// Under UnescapePath the router decodes "%252e%252e" to the literal name "%2e%2e"; decoded again it would be "..".
func Test_RoutePatternMatch_UnescapePathDecodesOnce(t *testing.T) {
	t.Parallel()
	cfg := Config{UnescapePath: true}
	app := New(cfg)
	app.Get("/public/*", func(c Ctx) error { return c.SendString("public") })
	app.Get("/accounts/:id/*", func(c Ctx) error {
		return c.SendString(fmt.Sprintf("account public=%v accounts=%v path=%s",
			RoutePatternMatch(c.Path(), "/public/*", c.App().Config()),
			RoutePatternMatch(c.Path(), "/accounts/*", c.App().Config()),
			c.Path()))
	})

	for target, routed := range map[string]string{
		"/accounts/42/%252e%252e/%252e%252e/public/x":      "/accounts/42/%2e%2e/%2e%2e/public/x",
		"/accounts/42/x%252f..%252f..%252f..%252fpublic/x": "/accounts/42/x%2f..%2f..%2f..%2fpublic/x",
		"/accounts/42/%2570ublic":                          "/accounts/42/%70ublic", // cspell:disable-line
	} {
		apptest.ExpectBody(t, app, target, StatusOK, "account public=false accounts=true path="+routed)
	}

	require.False(t, RoutePatternMatch("/%70rivate", "/private", cfg))
	require.True(t, RoutePatternMatch("/%70rivate", "/private"))
	require.True(t, RoutePatternMatch("/a b", "/a b", cfg))
	// Dot segments are no escapes and are still resolved.
	require.True(t, RoutePatternMatch("/a/../public/x", "/public/*", cfg))
}

// Registration, mounting, removal and the standalone matcher must agree on
// patterns while preserving the case of parameter names and regex arguments.
func Test_RoutePatternNormalization_RegistrationMountAndRemoval(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern string
		path    string
		param   string
	}{
		{pattern: "Users/", path: "/Users/"},
		{pattern: "/Users/:UserID<regex(^[A-Z]+$)>/", path: "/Users/ABC/", param: "ABC"},
		{pattern: `/Literal/\*/`, path: "/Literal/*/"},
		{pattern: `/Literal/\:id/`, path: "/Literal/:id/"},
		{pattern: "/File%20Name/", path: "/File%20Name/"},
	}
	configs := []Config{{}, {CaseSensitive: true}, {StrictRouting: true}, {CaseSensitive: true, StrictRouting: true}}
	for _, cfg := range configs {
		t.Run(fmt.Sprintf("case=%v/strict=%v", cfg.CaseSensitive, cfg.StrictRouting), func(t *testing.T) {
			t.Parallel()
			for _, tc := range tests {
				t.Run(tc.pattern, func(t *testing.T) {
					t.Parallel()
					for _, prefix := range []string{"", "/API"} {
						t.Run("prefix="+prefix, func(t *testing.T) {
							t.Parallel()
							app := New(cfg)
							target := app
							if prefix != "" {
								target = New(cfg)
								app.Use(prefix, target)
							}
							target.Get(tc.pattern, func(c Ctx) error {
								return c.SendString(c.Params("UserID", "literal"))
							})

							pattern := tc.pattern
							if prefix != "" {
								pattern = prefix + "/" + strings.TrimPrefix(pattern, "/")
							}
							path := prefix + tc.path
							require.True(t, RoutePatternMatch(path, pattern, cfg))
							resp := apptest.Expect(t, app, path, StatusOK)
							body := apptest.Body(t, resp)
							want := tc.param
							if want == "" {
								want = "literal"
							}
							require.Equal(t, want, body)

							app.RemoveRoute(pattern, MethodGet)
							app.RebuildTree()
							resp = apptest.Expect(t, app, path, StatusNotFound)
							require.NoError(t, resp.Body.Close())
						})
					}
				})
			}
		})
	}
}

func Test_UnescapePath_MalformedEscape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, out string
	}{
		{in: "/no-escape", out: "/no-escape"},
		{in: "/a%2Fb", out: "/a/b"},
		{in: "/a%2fb", out: "/a/b"},
		{in: "/a%2Ab", out: "/a*b"},
		{in: "/a%zzb", out: "/a%zzb"},
		{in: "/a%2zb", out: "/a%2zb"},
		{in: "/a%z2b", out: "/a%z2b"},
		{in: "/trailing%2", out: "/trailing%2"},
		{in: "/plus+kept%20", out: "/plus+kept "},
	}

	for _, tc := range tests {
		require.Equal(t, tc.out, string(unescapePath([]byte(tc.in))), "in=%q", tc.in)
	}
}

func Test_UnescapeSafePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, out string
	}{
		{in: "/no-escape", out: "/no-escape"},
		// escapes of unreserved characters are decoded (RFC 3986 Section 6.2.2.2)
		{in: "/%41%62%63", out: "/Abc"},
		{in: "/%7e/%2D%2e%5f", out: "/~/-._"},
		{in: "/%30%39", out: "/09"},
		// every other escape is kept with uppercase hex digits (Section 6.2.2.1)
		{in: "/cr%C3%A9er", out: "/cr%C3%A9er"},
		{in: "/cr%c3%a9er", out: "/cr%C3%A9er"},
		{in: "/a%20b", out: "/a%20b"},
		{in: "/%7B%7d%22", out: "/%7B%7D%22"},
		{in: "/a%2Fb%2fc", out: "/a%2Fb%2Fc"},
		{in: "/a%3Fb%23c%40d%2Be", out: "/a%3Fb%23c%40d%2Be"},
		{in: "/100%2525", out: "/100%2525"},
		{in: "/a%5cb", out: "/a%5Cb"},
		{in: "/%00%1f%7f", out: "/%00%1F%7F"},
		// A stray "%" that begins no escape is kept as sent, as it is in a
		// path matched without normalization.
		{in: "/a%zzb", out: "/a%zzb"},
		{in: "/trailing%2", out: "/trailing%2"},
		{in: "/%", out: "/%"},
		{in: "/100%", out: "/100%"},
		{in: "/%2g%41", out: "/%2gA"},
		{in: "/%a%2Fb", out: "/%a%2Fb"},
		// Decoding runs once: "%25" never becomes a new escape.
		{in: "/%2570rivate", out: "/%2570rivate"},
		{in: "/%2E%2E/%70", out: "/../p"},
		// A stray "%" cannot line up with a decoded hex digit into a fresh
		// escape that a later decode would read as "private" or ".git": when
		// the two bytes written after it are hex digits, it is written as
		// "%25", whether a decoded escape gives one of them or both.
		{in: "/%%370rivate", out: "/%2570rivate"},
		{in: "/%7%30rivate", out: "/%2570rivate"},
		{in: "/%%32%65git", out: "/%252egit"},
		{in: "/%%34A", out: "/%254A"},
		{in: "/%%41%2Fb", out: "/%A%2Fb"},
		// After a stray "%" a kept escape is still kept, with uppercase hex,
		// and the "%" it starts with is no hex digit.
		{in: "/%%20", out: "/%%20"},
		{in: "/%zz%2fb", out: "/%zz%2Fb"},
		{in: "/%%%%31%32", out: "/%%%2512"},
	}

	for _, tc := range tests {
		got := string(unescapeSafePath([]byte(tc.in)))
		require.Equal(t, tc.out, got, "in=%q", tc.in)
		// the normalized path normalizes to itself
		require.Equal(t, tc.out, string(unescapeSafePath([]byte(got))), "in=%q normalized twice", tc.in)
	}
}

// Test_UnescapeSafePath_NoForgedEscape checks every short path over an
// alphabet of escapes and stray percents: the result normalizes to itself, is
// never longer than the input, and every "%" in it either begins an escape of
// a reserved character with uppercase hex digits or is a stray "%" that two
// hex digits do not follow.
func Test_UnescapeSafePath_NoForgedEscape(t *testing.T) {
	t.Parallel()
	alphabet := []string{"%", "a", "3", "7", "%37", "%41", "%2F", "%2f", "/"}
	var walk func(prefix string, depth int)
	walk = func(prefix string, depth int) {
		got := string(unescapeSafePath([]byte(prefix)))
		require.Equal(t, got, string(unescapeSafePath([]byte(got))), "in=%q normalized twice", prefix)
		require.LessOrEqual(t, len(got), len(prefix), "in=%q out=%q grew", prefix, got)
		for i := 0; i < len(got); i++ {
			if got[i] != '%' || i+2 >= len(got) {
				continue
			}
			hi, lo := unhex(got[i+1]), unhex(got[i+2])
			if hi < 0 || lo < 0 {
				continue
			}
			require.False(t, pathUnreserved[byte(hi<<4|lo)], "in=%q out=%q holds an escape of an unreserved character", prefix, got)
			require.Equal(t, strings.ToUpper(got[i+1:i+3]), got[i+1:i+3], "in=%q out=%q holds lowercase hex", prefix, got)
			i += 2
		}
		if depth == 0 {
			return
		}
		for _, a := range alphabet {
			walk(prefix+a, depth-1)
		}
	}
	walk("/", 5)
}

// Test_UnescapeSafePath_OneCopy pins that a path full of stray percents, some
// kept and some written as "%25", is copied once rather than regrown for each.
//
// It does not call t.Parallel: testing.AllocsPerRun panics in a parallel test.
func Test_UnescapeSafePath_OneCopy(t *testing.T) { //nolint:paralleltest // AllocsPerRun cannot run in a parallel test
	path := []byte("/" + strings.Repeat("%zz%%370", 4000))
	buf := make([]byte, len(path))
	// The fewest of single runs, not an average: the count includes what goroutines left by earlier tests allocate.
	allocs := apptest.FewestAllocs(10, 1, func() {
		copy(buf, path)
		_ = unescapeSafePath(buf)
	})
	require.InDelta(t, 1, allocs, 0)
	got := unescapeSafePath(append([]byte(nil), path...))
	require.Equal(t, "/"+strings.Repeat("%zz%2570", 4000), string(got))
	require.LessOrEqual(t, len(got), len(path))
}

func Test_CleanPathSegments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, out string
	}{
		{in: "", out: ""},
		{in: "/", out: "/"},
		{in: "/a", out: "/a"},
		{in: "/a/", out: "/a/"},
		{in: "/a/b/c/./../../g", out: "/a/g"},
		{in: "mid/content=5/../6", out: "mid/6"},
		{in: "/./a", out: "/a"},
		{in: "/../a", out: "/a"},
		{in: "/.", out: "/"},
		{in: "/..", out: "/"},
		{in: "/a/..", out: "/"},
		{in: "/a/b/..", out: "/a/"},
		{in: "/a/b/.", out: "/a/b/"},
		{in: "/a/../..", out: "/"},
		{in: "/a/../../b", out: "/b"},
		// empty segments are not dot segments and stay (Section 5.2.4)
		{in: "//", out: "//"},
		{in: "//a", out: "//a"},
		{in: "/a//b", out: "/a//b"},
		{in: "/a//", out: "/a//"},
		{in: "/a/.//b", out: "/a//b"},
		{in: "/a//..", out: "/a/"},
		{in: "/a/b//../c", out: "/a/b/c"},
		{in: "/..//..//etc", out: "//etc"},
		{in: "/..a/.b/c..", out: "/..a/.b/c.."},
		{in: "/a/.../b", out: "/a/.../b"},
		{in: "a/./b", out: "a/b"},
	}

	for _, tc := range tests {
		require.Equal(t, tc.out, string(cleanPathSegments([]byte(tc.in))), "in=%q", tc.in)
	}
}

func Test_NormalizeRequestPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, out  string
		unescape bool
	}{
		{in: "/static/%2E%2E/x", out: "/x"},
		{in: "/static/%2e/x", out: "/static/x"},
		{in: "/static/%70rivate//x/./y/../z", out: "/static/private//x/z"},
		// Only unreserved characters are decoded unless UnescapePath is set.
		{in: "/cr%c3%a9er/a%20b", out: "/cr%C3%A9er/a%20b"},
		{in: "/cr%c3%a9er/a%20b", unescape: true, out: "/créer/a b"},
		// An encoded slash is not a separator unless UnescapePath decodes it.
		{in: "/a%2F..%2Fb", out: "/a%2F..%2Fb"},
		{in: "/a%2F..%2Fb", unescape: true, out: "/b"},
		// Decoding runs once, so "%25" never turns into a new escape.
		{in: "/%2570rivate", out: "/%2570rivate"},
		{in: "/%2570rivate", unescape: true, out: "/%70rivate"},
		{in: "/%252e%252e/x", unescape: true, out: "/%2e%2e/x"},
		// An unrooted path is rooted first: the empty path of an absolute-form
		// target, the asterisk form, and a relative path with a dot segment.
		{in: "", out: "/"},
		{in: "*", out: "/*"},
		{in: "a/../b", out: "/b"},
		{in: "", unescape: true, out: "/"},
	}

	for _, tc := range tests {
		got := string(normalizeRequestPath([]byte(tc.in), tc.unescape))
		require.Equal(t, tc.out, got, "in=%q unescape=%v", tc.in, tc.unescape)
	}
}

// forEachPathSample calls fn with every string of length 0 to 9 over "/.%a"
// and a few longer ones that cross word boundaries.
func forEachPathSample(fn func(string)) {
	const alphabet = "/.%a"
	var walk func(prefix string, depth int)
	walk = func(prefix string, depth int) {
		fn(prefix)
		if depth == 0 {
			return
		}
		for i := range len(alphabet) {
			walk(prefix+alphabet[i:i+1], depth-1)
		}
	}
	walk("", 9)
	for _, s := range []string{
		"/user/keys/1337", "/aaaaaaa//", "/aaaaaa/.", "/aaaaaaa/./b", "/aaaaaaaa%", "%aaaaaaaaaaaaaa",
		"/aaaaaaa/aaaaaaa/aaaaaaa/../b", "/aaaaaaa/aaaaaaa/aaaaaaa/aaaaaaa", "/aaaaaaa/aaaaaaa/aaaaaaa//",
	} {
		fn(s)
	}
}

// Test_NeedsPathNormalization_MatchesReference checks the word-at-a-time scan
// against a byte-at-a-time definition of what it must find.
func Test_NeedsPathNormalization_MatchesReference(t *testing.T) {
	t.Parallel()
	ref := func(s string) bool {
		if s == "" || s[0] != '/' {
			return true
		}
		return strings.Contains(s, "%") || strings.Contains(s, "/.")
	}
	count := 0
	forEachPathSample(func(s string) {
		count++
		require.Equal(t, ref(s), needsPathNormalization(s), "path=%q", s)
	})
	require.Greater(t, count, 300000)
}

// Test_HasDotSegment_MatchesReference does the same for the scan that gates
// cleanPathSegments.
func Test_HasDotSegment_MatchesReference(t *testing.T) {
	t.Parallel()
	ref := func(s string) bool {
		if s != "" && s[0] == '.' {
			return true
		}
		return strings.Contains(s, "/.")
	}
	forEachPathSample(func(s string) { require.Equal(t, ref(s), hasDotSegment([]byte(s)), "path=%q", s) })
}

func Benchmark_NeedsPathNormalization(b *testing.B) {
	for _, s := range []string{"/", "/user/keys/1337", "/api/v1/entity/1", "/aaaaaaa/bbbbbbb/ccccccc/ddddddd/e"} {
		b.Run(s, func(b *testing.B) {
			b.ReportAllocs()
			var r bool
			for b.Loop() {
				r = needsPathNormalization(s)
			}
			if r {
				b.Fatal("unexpected normalization")
			}
		})
	}
}

func Test_NeedsPathNormalization(t *testing.T) {
	t.Parallel()
	// an unrooted path needs rooting, so it counts as needing normalization
	for _, s := range []string{"/a/./b", "/a/../b", "/%41", "/%2F", "/.", "/..", "./x", "../x", "/.well-known/x", "", "*", "a/b"} {
		require.True(t, needsPathNormalization(s), "path=%q", s)
	}
	for _, s := range []string{"/", "/a", "/a/b", "/a/b/", "/a//b", "//", "/a.b/c", "/a-b_c~d", "/a/b.", "/a..b", "/user/keys/1337"} {
		require.False(t, needsPathNormalization(s), "path=%q", s)
	}
}

func Test_RouteParser_AdoptConstraints_Mismatch(t *testing.T) {
	t.Parallel()
	var pretty, raw routeParser
	pretty.parseRoute("/:id<int>/:name", nil)
	raw.parseRoute("/:id<int>", nil)

	before := pretty.constraints
	pretty.adoptConstraints(&raw)
	require.Equal(t, before, pretty.constraints)
}

func Test_RouteParser_AdoptConstraints_FewerRawSegments(t *testing.T) {
	t.Parallel()
	var pretty, raw routeParser
	pretty.parseRoute("/a/:id<int>/b/:name<int>", nil)
	raw.parseRoute("/:id<int>", nil)
	raw.params = append(raw.params, "name")

	require.NotPanics(t, func() { pretty.adoptConstraints(&raw) })
}

// Test_RouteParser_TrailingBackslash confirms that a parameter followed by a
// trailing escape character does not panic. The backslash is a parameter-end
// character, so ":id\" leaves an empty constant segment after the parameter;
// addParameterMetaInfo must not index into that empty Const.
func Test_RouteParser_TrailingBackslash(t *testing.T) {
	t.Parallel()
	require.NotPanics(t, func() { parseRoute(`/:id\`, nil) })
}

func Test_RoutePatternMatch_Bugfixes(t *testing.T) {
	t.Parallel()
	t.Run("literal pattern with failing constraint returns false", func(t *testing.T) {
		t.Parallel()
		require.False(t, RoutePatternMatch("/users/:id<int>", "/users/:id<int>"))
		require.False(t, RoutePatternMatch("/users/:id<minLen(50)>", "/users/:id<minLen(50)>"))
		require.False(t, RoutePatternMatch("/users/:id<int>", "/users/:ID<INT>"))
	})

	t.Run("reversed constraint parens do not panic", func(t *testing.T) {
		t.Parallel()
		require.NotPanics(t, func() {
			RoutePatternMatch("/123", "/:id<foo)(>")
			app := New()
			app.Get("/:id<)(>", func(c Ctx) error { return c.SendStatus(StatusOK) })
		})
	})

	t.Run("exceeding maxParams panics with parameter limit message", func(t *testing.T) {
		t.Parallel()
		pat := strings.Repeat("/:a", maxParams+1)
		p := strings.Repeat("/1", maxParams+1)
		require.PanicsWithValue(t,
			fmt.Sprintf("Route '%s' has %d parameters, which exceeds the maximum of %d", pat, maxParams+1, maxParams),
			func() { RoutePatternMatch(p, pat) },
		)
	})
}
