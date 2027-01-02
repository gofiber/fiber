package redirect

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/urlnorm"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// testApp builds an app running the middleware over cfg, redirecting with 302,
// and a fall-through route so a request no rule redirects answers 200 "fell
// through".
func testApp(cfg Config, unescape bool) *fiber.App {
	cfg.StatusCode = fiber.StatusFound

	app := fiber.New(fiber.Config{UnescapePath: unescape})
	app.Use(New(cfg))
	app.Get("/*", func(c fiber.Ctx) error { return c.SendString("fell through") })
	return app
}

// get sends one GET to app and returns the response status and Location.
func get(t *testing.T, app *fiber.App, path string) (status int, location string) { //nolint:nonamedreturns // names document the pair
	t.Helper()
	resp := apptest.Do(t, app, path)
	return resp.StatusCode, resp.Header.Get("Location")
}

// redirectTestRequireFound asserts that one GET for path redirects to want.
func redirectTestRequireFound(t *testing.T, app *fiber.App, path, want string) {
	t.Helper()
	status, location := get(t, app, path)
	require.Equal(t, fiber.StatusFound, status, "request %q", path)
	require.Equal(t, want, location, "request %q", path)
}

// requireWinMap asserts that one GET for path redirects to want, over the deprecated Rules map.
func requireWinMap(t *testing.T, rules map[string]string, path, want string) {
	t.Helper()
	redirectTestRequireFound(t, testApp(Config{Rules: rules}, false), path, want)
}

// requireWin asserts that one GET for path redirects to want, over a RuleList.
func requireWin(t *testing.T, rules []Rule, path, want string) {
	t.Helper()
	redirectTestRequireFound(t, testApp(Config{RuleList: rules}, false), path, want)
}

// requireRule builds a one-rule app and asserts where the request lands:
// redirected to want, or fallen through with no Location where want is "".
func requireRule(t *testing.T, unescape bool, pattern, target, request, want string) {
	t.Helper()
	app := testApp(Config{RuleList: []Rule{{From: pattern, To: target}}}, unescape)
	if want == "" {
		status, location := get(t, app, request)
		require.Equal(t, fiber.StatusOK, status, "the rule must not fire on %q", request)
		require.Empty(t, location)
		return
	}
	redirectTestRequireFound(t, app, request, want)
}

// redirectTestCase is one request against a one-rule app, as requireRule takes
// it: want is the Location it is redirected to, or "" where the rule must not
// fire.
type redirectTestCase struct {
	name, pattern, target, request, want string
}

// redirectTestRun runs every case as a parallel subtest of its own through
// requireRule, on an app with UnescapePath set to unescape. A case without a
// pattern uses the one given, and one without a name is named after its target
// and request.
func redirectTestRun(t *testing.T, unescape bool, pattern string, cases []redirectTestCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(cmp.Or(tc.name, tc.target+" "+tc.request), func(t *testing.T) {
			t.Parallel()
			requireRule(t, unescape, cmp.Or(tc.pattern, pattern), tc.target, tc.request, tc.want)
		})
	}
}

func Test_Redirect(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{
		RuleList: []Rule{{From: "/default", To: "google.com"}}, StatusCode: fiber.StatusMovedPermanently,
	}))
	app.Use(New(Config{
		RuleList: []Rule{{From: "/default/*", To: "fiber.wiki"}}, StatusCode: fiber.StatusTemporaryRedirect,
	}))
	app.Use(New(Config{RuleList: []Rule{{From: "/redirect/*", To: "$1"}}, StatusCode: fiber.StatusSeeOther}))
	app.Use(New(Config{RuleList: []Rule{{From: "/pattern/*", To: "golang.org"}}, StatusCode: fiber.StatusFound}))
	app.Use(New(Config{RuleList: []Rule{{From: "/", To: "/swagger"}}, StatusCode: fiber.StatusMovedPermanently}))
	app.Use(New(Config{
		RuleList: []Rule{{From: "/params", To: "/with_params"}}, StatusCode: fiber.StatusMovedPermanently,
	}))
	app.Get("/api/*", func(c fiber.Ctx) error { return c.SendString("API") })
	app.Get("/new", func(c fiber.Ctx) error { return c.SendString("Hello, World!") })

	tests := []struct {
		name       string
		url        string
		redirectTo string
		statusCode int
	}{
		{
			"should be returns status StatusFound without a wildcard",
			"/default", "google.com", fiber.StatusMovedPermanently,
		},
		{
			"should be returns status StatusTemporaryRedirect  using wildcard",
			"/default/xyz", "fiber.wiki", fiber.StatusTemporaryRedirect,
		},
		{
			"should be returns status StatusSeeOther without set redirectTo to use the default",
			"/redirect/github.com/gofiber/redirect", "github.com/gofiber/redirect", fiber.StatusSeeOther,
		},
		{"should return the status code default", "/pattern/xyz", "golang.org", fiber.StatusFound},
		{"access URL without rule", "/new", "", fiber.StatusOK},
		{"redirect to swagger route", "/", "/swagger", fiber.StatusMovedPermanently},
		{"no redirect to swagger route", "/api/", "", fiber.StatusOK},
		{"no redirect to swagger route #2", "/api/test", "", fiber.StatusOK},
		{"redirect with query params", "/params?query=abc", "/with_params?query=abc", fiber.StatusMovedPermanently},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status, location := get(t, app, tt.url)
			require.Equal(t, tt.statusCode, status)
			require.Equal(t, tt.redirectTo, location)
		})
	}
}

// Test_Redirect_StartAnchor verifies a rule only matches from the start of the path (issue #4476).
func Test_Redirect_StartAnchor(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{RuleList: []Rule{{From: "/old", To: "/new"}}, StatusCode: fiber.StatusMovedPermanently}))
	app.Get("/very/old", func(c fiber.Ctx) error { return c.SendString("not redirected") })

	// The rule matches the whole path and redirects.
	status, location := get(t, app, "/old")
	require.Equal(t, fiber.StatusMovedPermanently, status)
	require.Equal(t, "/new", location)

	// A path that only ends with the rule path must not be redirected.
	status, location = get(t, app, "/very/old")
	require.Equal(t, fiber.StatusOK, status)
	require.Empty(t, location)
}

// Test_Redirect_SameOriginTargets verifies a captured path segment cannot take a path-only target off this origin.
func Test_Redirect_SameOriginTargets(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "", []redirectTestCase{
		{"protocol relative", "/api/*", "/$1", "/api//evil.com", "/evil.com"},
		{"long slash run", "/redirect/*", "$1", "/redirect///evil.com", "/evil.com"},
		{"absolute url", "/redirect/*", "$1", "/redirect/https://evil.com", "/https://evil.com"},
		{"non fetch scheme", "/redirect/*", "$1", "/redirect/javascript:x", "/javascript:x"},

		// Same-origin composition is untouched.
		{"ordinary capture", "/api/*", "/$1", "/api/users", "/users"},
		{"capture below a prefix", "/old/*", "/new/$1", "/old//evil.com", "/new//evil.com"},
		{"relative reference", "/g", "google.com", "/g", "google.com"},
		// The query is appended after the location is made same-origin, so it survives the collapse.
		{"query is preserved", "/api/*", "/$1", "/api//evil.com?a=1&b=2", "/evil.com?a=1&b=2"},

		// A target naming its own authority is the author's call, so it is left as configured.
		{"absolute target", "/ext/*", "https://cdn.example.com/$1", "/ext/a", "https://cdn.example.com/a"},
		{"protocol relative target", "/pr/*", "//cdn.example.com/$1", "/pr/a", "//cdn.example.com/a"},
	})
}

// Test_Redirect_SameOriginTargets_Unescaped covers the same guard once UnescapePath decodes the capture.
func Test_Redirect_SameOriginTargets_Unescaped(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, true, "", []redirectTestCase{
		// A decoded slash or colon is one in the location too, so the guard has to hold what it opens to this origin.
		{"decoded slashes", "/r/*", "$1", "/r/%2F%2Fevil.com", "/evil.com"},
		{"decoded slash below the root", "/api/*", "/$1", "/api/%2Fevil.com", "/evil.com"},
		{"decoded scheme", "/r/*", "$1", "/r/https%3A%2F%2Fevil.com", "/https://evil.com"},

		// A decoded tab, space or backslash is sent as the escape it came in. No client deletes, trims or folds an
		// escape, so what follows it opens no authority and names no scheme: the location is a path below the
		// request's, as it is without UnescapePath.
		{"leading space", "/r/*", "$1", "/r/%20//evil.com", "%20//evil.com"},
		{"leading tab", "/r/*", "$1", "/r/%09//evil.com", "%09//evil.com"},
		{"tab before scheme", "/r/*", "$1", "/r/%09https://evil.com", "./%09https://evil.com"},
		{"interior tab", "/api/*", "/$1", "/api/%09/evil.com", "/%09/evil.com"},
		{"interior space", "/api/*", "/$1", "/api/%20/evil.com", "/%20/evil.com"},
		{"leading backslashes", "/r/*", "$1", "/r/%5C%5Cevil.com", "%5C%5Cevil.com"},
		{"backslash below the root", "/api/*", "/$1", "/api/%5Cevil.com", "/%5Cevil.com"},
		{"ordinary capture", "/api/*", "/$1", "/api/users", "/users"},
	})
}

// Test_Redirect_CaptureStaysBelowTheTargetPath pins that a capture adds to the target's path and never climbs out of it.
func Test_Redirect_CaptureStaysBelowTheTargetPath(t *testing.T) {
	t.Parallel()
	const target = "https://storage.example.com/acme/$1"

	// The router resolved the request's own dot segments, so the composition spells these.
	redirectTestRun(t, false, "", []redirectTestCase{
		{name: "wildcard cut out of a segment", pattern: "/@*", target: target, request: "/@../evil/x"},
		{name: "single dot", pattern: "/@*", target: target, request: "/@./x"},
		{
			name: "dots split over two captures", pattern: "/f/*-*", target: "https://storage.example.com/acme/$1$2/x",
			request: "/f/.-.",
		},
		{name: "path-only target", pattern: "/@*", target: "/users/$1", request: "/@../admin"},
		{name: "escaped slash", pattern: "/a/*", target: target, request: "/a/..%2Fevil/x"},

		// Lookalikes and the author's own dot segments still redirect.
		{name: "segment with parameters", pattern: "/old/*", target: target, request: "/old/..;/evil/x"},
		{name: "three dots", pattern: "/@*", target: target, request: "/@.../x", want: "https://storage.example.com/acme/.../x"},
		{name: "dots inside a name", pattern: "/a/*", target: target, request: "/a/..x/y..", want: "https://storage.example.com/acme/..x/y.."},
		{name: "dots in a query value", pattern: "/@*", target: "/search?q=$1", request: "/@../x", want: "/search?q=../x"},
		{
			name: "encoded tab without UnescapePath", pattern: "/a/*", target: target, request: "/a/.%09./x",
			want: "https://storage.example.com/acme/.%09./x",
		},
		{name: "the author's own dot segment", pattern: "/a/*", target: "../new/$1", request: "/a/x", want: "../new/x"},
		{name: "a value beside the author's own", pattern: "/@*", target: "../new/$1", request: "/@../x"},
	})

	// UnescapePath decodes what kept the segment from being one, and the capture is escaped again before it is
	// placed. A client deletes a tab or a CR, trims a space and reads "%2e" as a dot, and does none of that to
	// "%09", "%0D", "%20" and "%252e": the segment stays the name it was, and the request goes where it goes
	// without UnescapePath.
	const acme = "https://storage.example.com/acme/"
	redirectTestRun(t, true, "/a/*", []redirectTestCase{
		{name: "decoded tab", target: target, request: "/a/.%09./evil/x", want: acme + ".%09./evil/x"},
		{name: "decoded CR", target: target, request: "/a/..%0D/evil/x", want: acme + "..%0D/evil/x"},
		{name: "decoded percent", target: target, request: "/a/%252e%252E/evil/x", want: acme + "%252e%252E/evil/x"},
		{name: "trailing space", target: target, request: "/a/..%20", want: acme + "..%20"},
		// Placed as one, the "?" moved the author's own dot segment into a query, out of the path it shortens.
		{
			name: "decoded question mark", target: target + "/../b", request: "/a/.%09.%2Fevil%3F",
			want: acme + ".%09./evil%3F/../b",
		},

		// What spells a dot segment to some reader is refused as it is without UnescapePath.
		{name: "decoded backslash is a slash", target: target, request: "/a/..%5Cevil/x"},
		{name: "decoded slash", pattern: "/@*", target: target, request: "/@..%2Fevil/x"},
		{name: "dots are not escaped", pattern: "/@*", target: target, request: "/@../evil/x"},
		{name: "decoded slash beside the author's own", pattern: "/@*", target: "../new/$1", request: "/@..%2Fx"},
	})
}

// Test_Redirect_TwoDigitCaptures pins that "$10" names the tenth capture rather than "$1" followed by "0", and that
// the guard on the authority sees a two-digit "$N" token too.
func Test_Redirect_TwoDigitCaptures(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "", []redirectTestCase{
		{"tenth capture composes", "/t/*/*/*/*/*/*/*/*/*/*/*", "/r/$11/$10/$1", "/t/a/b/c/d/e/f/g/h/i/j/k", "/r/k/j/a"},
		{
			"tenth capture in the authority", "/t/*/*/*/*/*/*/*/*/*/*", "https://$10.cdn.example.com/",
			"/t/evil.com/x/b/c/d/e/f/g/h/i/tenant", "",
		},
	})
}

// Test_Redirect_ExtraSlashesBeforeTheCapture covers a target opening its authority with more than two slashes.
func Test_Redirect_ExtraSlashesBeforeTheCapture(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/go/*", []redirectTestCase{
		{name: "three slashes", target: "///$1", request: "/go/evil.com"},
		{name: "four slashes", target: "////$1", request: "/go/evil.com"},
		{name: "slash then backslash", target: `//\$1`, request: "/go/evil.com"},
		{name: "scheme with three slashes", target: "https:///$1", request: "/go/evil.com"},
		{name: "scheme then backslash", target: `https://\$1`, request: "/go/evil.com"},

		// A host the author wrote after the run is still their choice.
		{name: "fixed host after the run", target: "///static/$1", request: "/go/x", want: "///static/x"},
	})
}

// Test_Redirect_SlashesAloneAreTheRoot covers a path of slashes alone, which the router reads as "/".
func Test_Redirect_SlashesAloneAreTheRoot(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/", []redirectTestCase{
		{target: "/new", request: "//", want: "/new"},
		{target: "/new", request: "///", want: "/new"},
		{pattern: "/*", target: "/new/$1", request: "//", want: "/new/"},
	})
}

// Test_Redirect_OverlappingRulesAreDeterministic pins that two patterns matching one path resolve the same every run.
func Test_Redirect_OverlappingRulesAreDeterministic(t *testing.T) {
	t.Parallel()
	build := func() *fiber.App {
		return testApp(Config{RuleList: []Rule{
			{From: "/cdn/*", To: "/first/$1"},
			{From: "/cdn/*x", To: "/second/$1"},
		}}, false)
	}

	resp := apptest.Do(t, build(), "/cdn/ax")
	first := resp.Header.Get("Location")
	require.NotEmpty(t, first)

	// Rebuilding the middleware re-walks the rules map, which is where the randomization came from.
	for range 20 {
		resp := apptest.Do(t, build(), "/cdn/ax")
		require.Equal(t, first, resp.Header.Get("Location"))
	}
}

func Test_AuthoritySpan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in         string
		start, end int
	}{
		{"https://cdn.example.com/$1", 8, 23},
		{"https://$1.example.com", 8, 22},
		{"//cdn.example.com/a", 2, 17},
		{"//cdn.example.com", 2, 17},
		{"https://cdn.example.com", 8, 23},
		{"https://cdn.example.com?q=1", 8, 23},
		{`https://cdn.example.com\x`, 8, 23},
		// No authority: a path-only target, or a scheme with no "//".
		{"/$1", 0, 0},
		{"$1", 0, 0},
		{"mailto:someone@example.com", 0, 0},
		{"", 0, 0},
	} {
		start, end := authoritySpan(tc.in)
		require.Equal(t, tc.start, start, "start for %q", tc.in)
		require.Equal(t, tc.end, end, "end for %q", tc.in)
	}
}

func Test_AsBrowserReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{" //evil.com", "//evil.com"},
		{"/\t/evil.com", "//evil.com"},
		{"/\r\n/evil.com", "//evil.com"},
		{"\t\t//evil.com", "//evil.com"},
		{"/a/b  ", "/a/b"},
		{"/ /evil.com", "/ /evil.com"}, // an interior space survives
		{"/clean/path", "/clean/path"},
		{"", ""},
		{" \t ", ""},
	} {
		require.Equal(t, tc.want, urlnorm.AsBrowserReads(tc.in), "input %q", tc.in)
	}
}

func Test_SchemeEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"https://evil.com", 5},
		{"javascript:x", 10},
		{"a:", 1},
		{"h+t-t.p1://x", 8},
		{"", -1},
		{":", -1},          // a scheme cannot be empty
		{"1http://x", -1},  // nor start with a digit
		{"/https://x", -1}, // already rooted, so not a scheme
		{"//evil.com", -1},
		{"google.com", -1}, // no colon at all
		{"/a/b?x=1:2", -1}, // the colon is past the path separator
	} {
		require.Equal(t, tc.want, schemeEnd(tc.in), "input %q", tc.in)
	}
}

// Test_Redirect_ConfigOutcomes covers what GET /default is answered when the
// middleware is skipped by Next, has no rules, runs the default config, or has
// an empty or a valid rule list.
func Test_Redirect_ConfigOutcomes(t *testing.T) {
	t.Parallel()
	rule := []Rule{{From: "/default", To: "google.com"}}

	for _, tc := range []struct {
		name     string
		location string
		cfg      []Config // the arguments of New
		status   int
		route    bool // a route behind the middleware answers 200
	}{
		{
			name:   "Next always returns true",
			cfg:    []Config{{Next: func(fiber.Ctx) bool { return true }, RuleList: rule, StatusCode: fiber.StatusMovedPermanently}},
			route:  true,
			status: fiber.StatusOK,
		},
		{
			name:     "Next always returns false",
			cfg:      []Config{{Next: func(fiber.Ctx) bool { return false }, RuleList: rule, StatusCode: fiber.StatusMovedPermanently}},
			status:   fiber.StatusMovedPermanently,
			location: "google.com",
		},
		{
			name:   "no rules with default route defined",
			cfg:    []Config{{StatusCode: fiber.StatusMovedPermanently}},
			route:  true,
			status: fiber.StatusOK,
		},
		{
			name:   "no rules and no default route defined",
			cfg:    []Config{{StatusCode: fiber.StatusMovedPermanently}},
			status: fiber.StatusNotFound,
		},
		{name: "default config and no default route", status: fiber.StatusNotFound},
		{name: "default config and default route", route: true, status: fiber.StatusOK},
		{
			name:   "empty rules",
			cfg:    []Config{{RuleList: []Rule{}, StatusCode: fiber.StatusMovedPermanently}},
			route:  true,
			status: fiber.StatusOK,
		},
		{
			name:     "valid regex and well-formed replacement URL",
			cfg:      []Config{{RuleList: rule, StatusCode: fiber.StatusMovedPermanently}},
			route:    true,
			status:   fiber.StatusMovedPermanently,
			location: "google.com",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(tc.cfg...))
			if tc.route {
				app.Use(func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			}

			status, location := get(t, app, "/default")
			require.Equal(t, tc.status, status)
			require.Equal(t, tc.location, location)
		})
	}
}

// Test_Redirect_NewValidatesRules pins which rule configurations New refuses. A config setting the deprecated map
// and the ordered list at once is refused: the two disagree about what decides precedence, and picking one silently
// is the bug RuleList replaced.
func Test_Redirect_NewValidatesRules(t *testing.T) {
	t.Parallel()
	deep := "/p/" + strings.Repeat("(?:", 16000) + "a" + strings.Repeat(")", 16000)
	oldToNew := []Rule{{From: "/old", To: "/new"}}
	oldToNewMap := map[string]string{"/old": "/new"}

	for _, tc := range []struct {
		name   string
		cfg    Config
		panics bool
	}{
		{name: "invalid regex", cfg: Config{RuleList: []Rule{{From: "(", To: "google.com"}}}, panics: true},
		{name: "unterminated quote", cfg: Config{RuleList: []Rule{{From: `/p/*\Qab*`, To: "/safe"}}}, panics: true},
		{name: "map and list together", cfg: Config{Rules: oldToNewMap, RuleList: oldToNew}, panics: true},
		{name: "map alone", cfg: Config{Rules: oldToNewMap}},
		{name: "list alone", cfg: Config{RuleList: oldToNew}},
		{
			name: "deep nesting is bounded",
			cfg:  Config{RuleList: []Rule{{From: deep, To: "/x"}, {From: "/p/a", To: "/y"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.panics {
				require.Panics(t, func() { New(tc.cfg) })
			} else {
				require.NotPanics(t, func() { New(tc.cfg) })
			}
		})
	}
}

// Test_Redirect_TargetIsReadAsTheClientWillRead pins the guard on the target the parser sees, tabs, LFs and CRs gone.
func Test_Redirect_TargetIsReadAsTheClientWillRead(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, true, "/r/*", []redirectTestCase{
		{name: "tab before the host", target: "https://\t$1", request: "/r/%2Fevil.com"},
		{name: "newline before the host", target: "https://\n$1", request: "/r/%2Fevil.com"},
		{name: "carriage return before the host", target: "https://\r$1", request: "/r/%2Fevil.com"},
		{name: "protocol relative", target: "//\t$1", request: "/r/%2Fevil.com"},
		{name: "tab defeating the slash skip", target: "https://\t/$1", request: "/r/evil.com"},
		{name: "tab hiding a bracketed capture", target: "https://\t/[$1::1]", request: "/r/beef"},
		{name: "tab before a bracketed capture", target: "https://\t[2001:db8::$1]", request: "/r/8080"},
	})
}

// Test_Redirect_HostTextTheParserDeletes pins that the code points UTS #46 deletes cannot make a target look host-pinned.
func Test_Redirect_HostTextTheParserDeletes(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"\u00ad", "\ufeff", "\u200b", "\u2060", "\ufe0f", "\u3002", "\uff0e", "\uff61"} {
		t.Run(strconv.QuoteToASCII(suffix), func(t *testing.T) {
			t.Parallel()
			requireRule(t, false, "/r/*", "https://$1"+suffix, "/r/evil.com", "")
		})
	}
}

// Test_Redirect_ControlCharacterPinsNoHost covers the leading or trailing run of controls and spaces a client removes.
func Test_Redirect_ControlCharacterPinsNoHost(t *testing.T) {
	t.Parallel()
	for _, sep := range []string{"\x00", "\x01", "\x1f", "\x7f"} {
		t.Run(strconv.QuoteToASCII(sep), func(t *testing.T) {
			t.Parallel()
			requireRule(t, false, "/r/*x*", "https://$1"+sep+"$2", "/r/evil.comx", "")
		})
	}
}

// Test_Redirect_NumericSuffixPinsNoHost covers the IPv4 reading, where "https://$1.1" composed loopback from "127.0.0".
func Test_Redirect_NumericSuffixPinsNoHost(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/r/*", []redirectTestCase{
		{target: "https://$1.1", request: "/r/127.0.0"},
		{target: "https://$1.0x1", request: "/r/127.0.0"},
		{target: "https://$1.0.0.1", request: "/r/127"},
		{target: "https://$1.0", request: "/r/127.0.0"},
	})
}

// Test_Redirect_DotlessTailPinsNoHost covers a literal with no dot, only the tail of a label the capture opens.
func Test_Redirect_DotlessTailPinsNoHost(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/r/*", []redirectTestCase{
		{target: "https://$1x", request: "/r/127.0.0"},
		{target: "https://$1x", request: "/r/10.0.0"},
		{target: "https://$1cafe", request: "/r/0x"},
		{target: "https://$1beef", request: "/r/0x"},
		// The head can simply end with a dot, leaving the author's text a bare final label.
		{target: "https://$1xyz", request: "/r/evil."},
		{target: "https://$1com", request: "/r/evil."},
		{target: "https://$1io", request: "/r/evil."},
		// The literal sits between two captures, the one place a literal is open on the left without starting the authority.
		{pattern: "/r/*/*", target: "https://$1xyz:$2", request: "/r/evil./8080"},
		{pattern: "/r/*/*", target: "https://$1cafe:$2", request: "/r/0x/8080"},
		// Its only dot is trailing, and a trailing dot separates nothing from what precedes it.
		{target: "https://$1xyz.", request: "/r/evil."},
		{target: "https://$1com.", request: "/r/evil."},
		// The address rule only sees these once the port is cut off and the last label taken after the trim.
		{target: "https://$110.0.0.1:8080", request: "/r/0"},
		{target: "https://$110.0.0.1.", request: "/r/0"},
	})
}

// Test_Redirect_CarriesQueryOntoTargetsOwnQuery pins how the request's query joins a target's own query or fragment.
func Test_Redirect_CarriesQueryOntoTargetsOwnQuery(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/old", []redirectTestCase{
		{target: "/new?from=old", request: "/old?bar=2", want: "/new?from=old&bar=2"},
		{target: "/new#frag", request: "/old?bar=2", want: "/new?bar=2#frag"},
		{target: "/new?from=old#frag", request: "/old?bar=2", want: "/new?from=old&bar=2#frag"},
		{target: "https://cdn.example.com/p?a=1", request: "/old?b=2", want: "https://cdn.example.com/p?a=1&b=2"},

		// Unchanged where there was nothing to merge.
		{target: "/new", request: "/old?bar=2", want: "/new?bar=2"},
		{target: "/new?from=old", request: "/old", want: "/new?from=old"},
		{target: "/new#frag", request: "/old", want: "/new#frag"},
		{target: "/new", request: "/old", want: "/new"},
	})
}

// Test_Redirect_CarriesQueryAsReceived pins that the request's query reaches the Location byte for byte, but
// for the bytes no query holds. Written back from the parsed arguments it came out respelled, "a=1;b=2" as the
// one parameter "a=1%3Bb%3D2".
func Test_Redirect_CarriesQueryAsReceived(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/old", []redirectTestCase{
		{name: "semicolon", target: "/new", request: "/old?a=1;b=2", want: "/new?a=1;b=2"},
		{name: "plus sign and escaped space", target: "/new", request: "/old?a=%2B+%20", want: "/new?a=%2B+%20"},
		{name: "empty parameters", target: "/new", request: "/old?a&&b=", want: "/new?a&&b="},
		{name: "lowercase escape", target: "/new", request: "/old?x=%c3%a9", want: "/new?x=%c3%a9"},
		{name: "no parameters at all", target: "/new", request: "/old?10:00+02:00", want: "/new?10:00+02:00"},
		{name: "behind the target's own", target: "/new?v=2", request: "/old?a=1;b=2", want: "/new?v=2&a=1;b=2"},
		{name: "ahead of a fragment", target: "/new#frag", request: "/old?a=1;b=2", want: "/new?a=1;b=2#frag"},
		// A byte no query holds is escaped, so the Location stays a URI reference (RFC 9110 Section 10.2.2).
		{name: "a % that starts no escape", target: "/new", request: "/old?x=100%", want: "/new?x=100%25"},
		{name: "a % before one hex digit", target: "/new", request: "/old?x=%4&y=%zz", want: "/new?x=%254&y=%25zz"},
		{name: "bytes no query holds", target: "/new", request: "/old?x=a|b^c\\d`e{f}&ids[]=1", want: "/new?x=a%7Cb%5Ec%5Cd%60e%7Bf%7D&ids%5B%5D=1"},
		{name: "beside an escape", target: "/new?v=2", request: "/old?x=%41|%2", want: "/new?v=2&x=%41%7C%252"},
	})
}

// Test_Redirect_CarriesQueryEditedAhead pins that the arguments a handler ahead of the middleware changed through
// QueryArgs() are carried, as fasthttp writes them, and that one that only read them leaves the query as received.
func Test_Redirect_CarriesQueryEditedAhead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		edit            func(c fiber.Ctx)
		name, req, want string
	}{
		{name: "read", req: "/old?a=1;b=2&c=%20&d", edit: func(c fiber.Ctx) { _ = c.Query("c") }, want: "/new?a=1;b=2&c=%20&d"},
		{name: "set", req: "/old?x=old", edit: func(c fiber.Ctx) { c.RequestCtx().QueryArgs().Set("x", "new") }, want: "/new?x=new"},
		{
			name: "deleted", req: "/old?x=old&y=1",
			edit: func(c fiber.Ctx) { c.RequestCtx().QueryArgs().Del("x") }, want: "/new?y=1",
		},
		{name: "the only one deleted", req: "/old?x=old", edit: func(c fiber.Ctx) { c.RequestCtx().QueryArgs().Del("x") }, want: "/new"},
		{name: "added to none", req: "/old", edit: func(c fiber.Ctx) { c.RequestCtx().QueryArgs().Add("z", "1") }, want: "/new?z=1"},
		{
			name: "set as a string", req: "/old?x=old",
			edit: func(c fiber.Ctx) { c.RequestCtx().URI().SetQueryString("x=set") }, want: "/new?x=set",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				tc.edit(c)
				return c.Next()
			})
			app.Use(New(Config{RuleList: []Rule{{From: "/old", To: "/new"}}, StatusCode: fiber.StatusFound}))
			redirectTestRequireFound(t, app, tc.req, tc.want)
		})
	}
}

// Test_Redirect_UnescapePathSendsTheSameLocation pins that a request is sent to the same Location whether or
// not UnescapePath decodes the path its rule reads. A capture of a decoded path is data, and it used to be
// placed in the target as it was: a decoded "?", "#" or "%" became the syntax of the URL the client was sent to.
func Test_Redirect_UnescapePathSendsTheSameLocation(t *testing.T) {
	t.Parallel()
	const cdn = "https://cdn.example.com/"
	for _, mode := range []struct {
		name     string
		unescape bool
	}{{name: "default"}, {name: "UnescapePath", unescape: true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			redirectTestRun(t, mode.unescape, "/old/*", []redirectTestCase{
				{name: "question mark", target: "/new/$1", request: "/old/a%3Fb?x=1", want: "/new/a%3Fb?x=1"},
				{name: "number sign", target: "/new/$1", request: "/old/a%23b", want: "/new/a%23b"},
				{name: "percent sign", target: "/new/$1", request: "/old/100%25", want: "/new/100%25"},
				{name: "escaped escape", target: "/new/$1", request: "/old/50%2525", want: "/new/50%2525"},
				{name: "tab", target: "/new/$1", request: "/old/a%09b", want: "/new/a%09b"},
				{name: "space and non-ASCII", target: "/new/$1", request: "/old/a%20%C3%A9", want: "/new/a%20%C3%A9"},
				{name: "backslash", target: "/new/$1", request: "/old/a%5Cb", want: "/new/a%5Cb"},
				{name: "braces", target: "/new/$1", request: "/old/%7Bid%7D", want: "/new/%7Bid%7D"},
				{name: "absolute target", target: cdn + "$1", request: "/old/a%3Fb", want: cdn + "a%3Fb"},
				{name: "number sign in a fragment", target: "/new#$1", request: "/old/a%23b", want: "/new#a%23b"},
				{name: "number sign in a query", target: "/find?q=$1", request: "/old/a%23b", want: "/find?q=a%23b"},
				{name: "ampersand in a query", target: "/find?q=$1", request: "/old/a%26b", want: "/find?q=a%26b"},
				{name: "equals sign in a query", target: "/find?q=$1", request: "/old/a%3Db", want: "/find?q=a%3Db"},
				{name: "plus sign in a query", target: "/find?q=$1", request: "/old/a%2Bb", want: "/find?q=a%2Bb"},
				{name: "semicolon in a query", target: "/find?q=$1", request: "/old/a%3Bb", want: "/find?q=a%3Bb"},
				{name: "raw ampersand in a query", target: "/find?q=$1", request: "/old/a&admin=1", want: "/find?q=a%26admin%3D1"},
				{name: "raw plus sign in a query", target: "/find?q=$1", request: "/old/c++", want: "/find?q=c%2B%2B"},
				{name: "raw semicolon in a query", target: "/find?q=$1", request: "/old/a;b", want: "/find?q=a%3Bb"},
			})
		})
	}
}

// Test_Redirect_UnescapePathCaptureInAQuery pins that a capture of a decoded path stays one value in the query
// of a target. The decoded path no longer tells an "&" the client sent from a "%26", so both are data:
// "/find?q=$1" sent "/old/a%26admin=1" on to "/find?q=a&admin=1", with a parameter the request added.
func Test_Redirect_UnescapePathCaptureInAQuery(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, true, "/old/*", []redirectTestCase{
		{name: "added parameter", target: "/find?q=$1", request: "/old/a%26admin=1", want: "/find?q=a%26admin%3D1"},
		{name: "plus sign", target: "/find?q=$1", request: "/old/a+b", want: "/find?q=a%2Bb"},
		{name: "the author's own stay", target: "/find?q=$1&p=1+2", request: "/old/a&b", want: "/find?q=a%26b&p=1+2"},
		{name: "two tokens", target: "/find?$1=$1", request: "/old/a=b", want: "/find?a%3Db=a%3Db"},
		{name: "a token naming no capture", target: "/find?q=$1&r=$2", request: "/old/a&b", want: "/find?q=a%26b&r=$2"},
		{name: "the request's query", target: "/find?q=$1", request: "/old/a%26b?c=d&e", want: "/find?q=a%26b&c=d&e"},
		// Outside the query the three delimit nothing, so the path and the fragment keep them.
		{name: "path and query", target: "/new/$1?q=$1", request: "/old/a&b=c", want: "/new/a&b=c?q=a%26b%3Dc"},
		{name: "query and fragment", target: "/new?q=$1#$1", request: "/old/a&b", want: "/new?q=a%26b#a&b"},
		{name: "question mark in a fragment", target: "/new#x?$1", request: "/old/a&b", want: "/new#x?a&b"},
	})
}

// Test_Redirect_UnescapePathCaptureInAPath pins how a capture of a decoded path is written where the request's
// own spelling cannot be told any more: as the segments of a path, each escaped as url.PathEscape escapes one.
func Test_Redirect_UnescapePathCaptureInAPath(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, true, "/old/*", []redirectTestCase{
		// A decoded slash separates segments, as it does for the router that decoded it.
		{name: "slash", target: "/new/$1", request: "/old/a%2Fb", want: "/new/a/b"},
		{name: "kept", target: "/new/$1", request: "/old/a%26b%3Dc%2Bd%3Ae%40f%24", want: "/new/a&b=c+d:e@f$"},
		{name: "escaped", target: "/new/$1", request: "/old/(a);b,c!d'e*", want: "/new/%28a%29%3Bb%2Cc%21d%27e%2A"},
		{name: "brackets", target: "/new/$1", request: "/old/a%5Bb%5D", want: "/new/a%5Bb%5D"},
	})
}

// Test_Redirect_LocationIsAURIReference pins that what the request path supplies cannot make the Location something
// other than a URI reference (RFC 9110 Section 10.2.2), whether or not UnescapePath decodes the path.
func Test_Redirect_LocationIsAURIReference(t *testing.T) {
	t.Parallel()
	for _, unescape := range []bool{false, true} {
		app := testApp(Config{RuleList: []Rule{
			{From: "/old/*", To: "/new/$1"},
			{From: "/find/*", To: "/find?q=$1&r={a}#$1"},
			{From: "/r/*", To: "$1"},
		}}, unescape)
		for _, tc := range []struct{ request, want string }{
			// A byte no path holds, and a "%" that starts no escape (RFC 3986 Section 2.1, Section 3.3).
			{"/old/a|b^c\\d`e{f}[1]", "/new/a%7Cb%5Ec%5Cd%60e%7Bf%7D%5B1%5D"},
			{"/old/100%", "/new/100%25"},
			{"/old/%zz%20|", "/new/%25zz%20%7C"},
			{"/find/a|b&c%", "/find?q=a%7Cb%26c%25&r=%7Ba%7D#a%7Cb&c%25"},
			// A colon in the first segment of a relative-path reference (RFC 3986 Section 4.2).
			{"/r/10:30", "./10:30"},
			{"/r/10:30/x?y=1", "./10:30/x?y=1"},
			{"/r/a/10:30", "a/10:30"},
			{"/r/a?t=10:30", "a?t=10:30"},
		} {
			// The target goes out as written, which httptest would escape.
			req := apptest.Req(fiber.MethodGet, "/")
			req.URL.Opaque = tc.request
			require.Equal(t, tc.want, apptest.Do(t, app, req).Header.Get("Location"), "%s, UnescapePath %t", tc.request, unescape)
		}
	}
}

// Test_Redirect_DeprecatedMapHeuristicIsNotExact records what the deprecated
// map cannot do. Its order is read off the path text a rule pins, so two rules
// separated only by regexp syntax can order the wrong way round: "[a-z]" spells
// more bytes than "[ab]" while matching more paths. RuleList is the answer:
// the author says which comes first and nothing has to be inferred.
func Test_Redirect_DeprecatedMapHeuristicIsNotExact(t *testing.T) {
	t.Parallel()
	const narrow, broad = `/p/*[ab]`, `/p/*[a-z]`

	// The map hands "/p/za" to the broader rule, which is not what the author
	// would have picked.
	requireWinMap(t, map[string]string{broad: "/wide", narrow: "/narrow"}, "/p/za", "/wide")

	// Ordering them explicitly settles it.
	requireWin(t, []Rule{{From: narrow, To: "/narrow"}, {From: broad, To: "/wide"}}, "/p/za", "/narrow")
}

// Test_Redirect_FirstMatchWins pins the order rules are tried in: the first
// whose pattern matches answers, as routes do, and the broader rule still takes
// every path the narrower one leaves.
func Test_Redirect_FirstMatchWins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		narrow Rule
		broad  Rule
		shared string
		wide   string
	}{
		{"a suffix past the wildcard", Rule{From: "/old/*", To: "/new"}, Rule{From: "/*", To: "/home"}, "/old/thing", "/other"},
		{"an exact rule and a class", Rule{From: "/api/users", To: "/exact"}, Rule{From: "/api/[a-z]+", To: "/broad"}, "/api/users", "/api/other"},
		{"a dot matches any byte", Rule{From: "/api/users", To: "/exact"}, Rule{From: "/api/user.", To: "/broad"}, "/api/users", "/api/userx"},
		{"a narrower class", Rule{From: "/api/[ab]", To: "/narrow"}, Rule{From: "/api/[abcdefghijklmnopqrstuvwxyz]", To: "/broad"}, "/api/a", "/api/z"},
		{"an alternation matches every branch", Rule{From: "/x", To: "/exact"}, Rule{From: "/very/specific|/x", To: "/alt"}, "/x", "/very/specific"},
		{"a grouped alternation", Rule{From: "/p/[a-z]xy", To: "/narrow"}, Rule{From: "/p/[a-z](reports|x.*)", To: "/grouped"}, "/p/axy", "/p/areports"},
		{"an optional atom", Rule{From: "/api/ab", To: "/exact"}, Rule{From: "/api/ab{0,1}", To: "/maybe"}, "/api/ab", "/api/a"},
		{"an anchor consumes nothing", Rule{From: "/p/[a]", To: "/exact"}, Rule{From: "/p/[a-z]$", To: "/class"}, "/p/a", "/p/b"},
		{"a class escape", Rule{From: "/api/1", To: "/one"}, Rule{From: `/api/\d+`, To: "/digits"}, "/api/1", "/api/27"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The path both match goes to whichever rule the author put first.
			requireWin(t, []Rule{tc.narrow, tc.broad}, tc.shared, tc.narrow.To)
			// What only the broader rule matches still reaches it.
			requireWin(t, []Rule{tc.narrow, tc.broad}, tc.wide, tc.broad.To)
			// Reversing the order reverses the winner on the shared path, which
			// is the whole of what author order buys.
			requireWin(t, []Rule{tc.broad, tc.narrow}, tc.shared, tc.broad.To)
		})
	}
}

// Test_Redirect_DeprecatedMapOrderIsBySpecificity pins the heuristic that orders the deprecated Rules map.
func Test_Redirect_DeprecatedMapOrderIsBySpecificity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		rules map[string]string
		path  string
		want  string
	}{
		// The deprecated field goes on working, since it has to for the whole of v3.
		{
			name: "a wildcard rule still redirects", path: "/api/users", want: "/users",
			rules: map[string]string{"/api/*": "/$1"},
		},
		{name: "an exact rule still redirects", rules: map[string]string{"/old": "/new"}, path: "/old", want: "/new"},
		{
			// Same prefix, so only what each pins past the wildcard separates them.
			name: "a suffix past the wildcard is more specific", path: "/cdn/foox", want: "/narrow",
			rules: map[string]string{"/cdn/*": "/broad", "/cdn/*x": "/narrow"},
		},
		{
			name: "and the broader rule still takes what the narrower does not", path: "/cdn/foo", want: "/broad",
			rules: map[string]string{"/cdn/*": "/broad", "/cdn/*x": "/narrow"},
		},
		{
			name: "an extension is a suffix like any other", path: "/p/q.png", want: "/img",
			rules: map[string]string{"/p/*": "/any", "/p/*.png": "/img"},
		},
		{
			// The prefix comparison still decides first: an anchored prefix is the stronger claim.
			name: "a longer prefix outranks a longer total", path: "/old/z", want: "/new",
			rules: map[string]string{"/*": "/catchall", "/old/*": "/new"},
		},
		{
			name: "a deeper prefix wins too", path: "/a/b/c", want: "/two",
			rules: map[string]string{"/a/*": "/one", "/a/b/*": "/two"},
		},
		{
			// The two pin the same prefix and total, and a wildcard matches a run of any length, so the class is narrower.
			name: "a character class outranks a wildcard", path: "/api/a?token=secret", want: "/class?token=secret",
			rules: map[string]string{"/api/*": "/wild/$1", "/api/[ab]": "/class"},
		},
		{
			name: "the wildcard still takes paths outside the class", path: "/api/z", want: "/wild/z",
			rules: map[string]string{"/api/*": "/wild/$1", "/api/[ab]": "/class"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireWinMap(t, tc.rules, tc.path, tc.want)
		})
	}
}

// Test_Redirect_ThirdSlashUnderNonSpecialScheme covers an authority the author left empty with a third slash.
func Test_Redirect_ThirdSlashUnderNonSpecialScheme(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, true, "/p/*", []redirectTestCase{
		{name: "empty authority leaves the capture in the path", target: "myapp:///$1", request: "/p/evil.com", want: "myapp:///evil.com"},
		{name: "deeper path under an empty authority", target: "myapp:///x/$1", request: "/p/evil.com", want: "myapp:///x/evil.com"},

		// A special scheme skips them, so the capture is the host and the rule still hands the destination away.
		{name: "special scheme still skips them", target: "https:///$1", request: "/p/evil.com"},
		{name: "two slashes still open an authority", target: "myapp://$1", request: "/p/evil.com"},
	})
}

// Test_Redirect_FileAuthorityOpensOnBackslashes covers "file:/$1", where a captured "\evil.com/share" names a host.
func Test_Redirect_FileAuthorityOpensOnBackslashes(t *testing.T) {
	t.Parallel()
	// The backslash reaches the location as one when the request spells it out. The target goes out as written,
	// which httptest would escape.
	app := testApp(Config{RuleList: []Rule{{From: "/r/*", To: "file:/$1"}}}, false)
	for _, tc := range []struct{ request, want string }{
		{`/r/\evil.com/share`, ""},
		// A third slash closes the authority empty, like "file:///tmp".
		{`/r/\\evil.com/share`, "file:/%5C%5Cevil.com/share"},
	} {
		req := apptest.Req(fiber.MethodGet, "/")
		req.URL.Opaque = tc.request
		require.Equal(t, tc.want, apptest.Do(t, app, req).Header.Get("Location"), tc.request)
	}

	// UnescapePath decodes "%2F" to the slash that opens the authority, and to the third one that closes it empty.
	// A decoded backslash is sent as the escape it came in, which no client folds into a slash: the value stays a
	// path, as "tmp/report" does.
	for _, tc := range []struct{ request, want string }{
		{"/r/%2Fevil.com/share", ""},
		{"/r/%2F%2Fevil.com/share", "file:///evil.com/share"},
		{"/r/%5Cevil.com/share", "file:/%5Cevil.com/share"},
		{"/r/%5C%5Cevil.com/share", "file:/%5C%5Cevil.com/share"},
		{"/r/tmp/report", "file:/tmp/report"},
	} {
		requireRule(t, true, "/r/*", "file:/$1", tc.request, tc.want)
	}

	// The span itself, which is what the runtime guard asks of the composition.
	for _, target := range []string{`file:/\evil.com/share`, `file:\\evil.com/share`, `file:\/evil.com`, "file://evil.com"} {
		start, end := authoritySpan(target)
		require.Equal(t, "evil.com", target[start:end], target)
	}
	for _, target := range []string{`file:/\\evil.com`, "file:///tmp", `file:\\\evil.com`} {
		start, end := authoritySpan(target)
		require.Equal(t, start, end, target)
	}
}

// Test_Redirect_AnchorsBindEveryBranch covers a top-level "|", where concatenated anchors made "^/a|/b$".
func Test_Redirect_AnchorsBindEveryBranch(t *testing.T) {
	t.Parallel()
	app := testApp(Config{RuleList: []Rule{{From: "/a|/b", To: "/moved"}}}, false)
	for _, tc := range []struct {
		request string
		want    int
	}{
		{"/a", fiber.StatusFound},
		{"/b", fiber.StatusFound},
		{"/a-extra", fiber.StatusOK},
		{"/extra/b", fiber.StatusOK},
	} {
		status, _ := get(t, app, tc.request)
		require.Equal(t, tc.want, status, tc.request)
	}
}

// Test_Redirect_RuleListMatching pins which of two rules answers a request when their patterns overlap in the ways
// the regexp syntax allows.
func Test_Redirect_RuleListMatching(t *testing.T) {
	t.Parallel()
	hex := []Rule{{From: `/p/\x{61}`, To: "/exact"}, {From: "/p/[a-z]", To: "/class"}}
	narrowBroad := func(narrow, broad string) []Rule {
		return []Rule{{From: narrow, To: "/narrow"}, {From: broad, To: "/broad"}}
	}

	for _, tc := range []struct {
		name, request, want string
		rules               []Rule
	}{
		{"finite repetition is counted", "/p/a", "/narrow", narrowBroad(`/p/[a][ab]?`, `/p/[ab]{1,2}`)},
		{"unbounded rules keep their breadth", "/p/z", "/narrow", narrowBroad(`/p/[z]+`, `/p/[a-z]+`)},
		{"hex escape outranks a class", "/p/a", "/exact", hex},
		{"the class still takes the rest", "/p/b", "/class", hex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireWin(t, tc.rules, tc.request, tc.want)
		})
	}
}

// Test_Redirect_BareFileSchemeIsAPath covers a "file:" target with no slashes, which names no authority.
func Test_Redirect_BareFileSchemeIsAPath(t *testing.T) {
	t.Parallel()
	requireRule(t, false, "/r/*", "file:tmp$1", "/r/report", "file:tmpreport")

	// A bare "file:" target holds no authority span, so it is opaque-path and the composed location is what gets checked.
	start, end := authoritySpan("file:tmp/report")
	require.Equal(t, 0, start)
	require.Equal(t, 0, end)
	start, end = authoritySpan("file://host/report")
	require.NotEqual(t, start, end)
}

// Test_Redirect_FileSchemeEmptyAuthority covers "file", whose "file:///$1" is the empty authority of a local path.
func Test_Redirect_FileSchemeEmptyAuthority(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, true, "/p/*", []redirectTestCase{
		{name: "local path composes", target: "file:///$1", request: "/p/tmp/report", want: "file:///tmp/report"},
		{name: "deeper local path", target: "file:///var/$1", request: "/p/log", want: "file:///var/log"},
		// Two slashes still open an authority, so the capture is the host there.
		{name: "capture as the file host", target: "file://$1/x", request: "/p/evil.com"},
	})
}

// Test_ShadowedRules pins which rule orders leave a rule dead. Reported rather
// than reordered: the order is the author's, so the answer is to tell them.
func Test_ShadowedRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		rules   []Rule
		shadows bool
	}{
		{"catch-all first", []Rule{{From: "/*", To: "/a"}, {From: "/old/*", To: "/b"}}, true},
		{"catch-all last", []Rule{{From: "/old/*", To: "/b"}, {From: "/*", To: "/a"}}, false},
		{"wildcard eats the exact rule", []Rule{{From: "/api/*", To: "/a"}, {From: "/api/users", To: "/b"}}, true},
		{"exact rule first", []Rule{{From: "/api/users", To: "/b"}, {From: "/api/*", To: "/a"}}, false},
		{"more wildcards eat fewer", []Rule{{From: "/p/*a*b", To: "/a"}, {From: "/p/*ab", To: "/b"}}, true},
		{"fewer wildcards first", []Rule{{From: "/p/*ab", To: "/b"}, {From: "/p/*a*b", To: "/a"}}, false},
		{"a suffix under a wildcard", []Rule{{From: "/p/*", To: "/a"}, {From: "/p/*.png", To: "/b"}}, true},
		{"a deeper path under a wildcard", []Rule{{From: "/users/*", To: "/a"}, {From: "/users/*/orders/*", To: "/b"}}, true},
		{"disjoint rules shadow nothing", []Rule{{From: "/a/*", To: "/x"}, {From: "/b/*", To: "/y"}}, false},
		{"one rule shadows nothing", []Rule{{From: "/a/*", To: "/x"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			compiled := make([]compiledRule, 0, len(tc.rules))
			for _, rule := range tc.rules {
				compiled = append(compiled, compiledRule{
					from:    rule.From,
					pattern: regexp.MustCompile("^(?:" + strings.ReplaceAll(rule.From, "*", "(.*)") + ")$"),
				})
			}
			require.Equal(t, tc.shadows, shadowedRules(compiled, nil))
		})
	}
}

// Test_RuleList pins each key the deprecated map is sorted by, and that a
// RuleList is handed back in the order the author wrote it.
func Test_RuleList(t *testing.T) {
	t.Parallel()
	t.Run("a rule list keeps the author's order", func(t *testing.T) {
		t.Parallel()
		list := []Rule{{From: "/*", To: "/broad"}, {From: "/api/users", To: "/exact"}}
		require.Equal(t, list, orderedRules(Config{RuleList: list}))
	})

	type ruleMap = map[string]string
	for _, tc := range []struct {
		name  string
		rules ruleMap
		want  []string
	}{
		// A rule with no wildcard at all pins the whole of what it spells.
		{
			"more pinned before the wildcard wins",
			ruleMap{"/api/*": "/a", "/api/users": "/b"},
			[]string{"/api/users", "/api/*"},
		},
		{"then more pinned in total", ruleMap{"/cdn/*": "/a", "/cdn/*x": "/b"}, []string{"/cdn/*x", "/cdn/*"}},
		{"then fewer wildcards", ruleMap{"/p/*a*b": "/a", "/p/*ab": "/b"}, []string{"/p/*ab", "/p/*a*b"}},
		// Nothing else separates them, so the key itself keeps it total.
		{"then the key itself", ruleMap{"/p/b*": "/b", "/p/a*": "/a"}, []string{"/p/a*", "/p/b*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rules := orderedRules(Config{Rules: tc.rules})
			got := make([]string, 0, len(rules))
			for _, rule := range rules {
				got = append(got, rule.From)
				require.Equal(t, tc.rules[rule.From], rule.To)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_ShadowedRulesIsBounded pins that the scan gives up rather than walking
// every pair of a rule list long enough for the cost to show.
func Test_ShadowedRulesIsBounded(t *testing.T) {
	t.Parallel()
	shadowing := func(n int) []compiledRule {
		rules := make([]compiledRule, 0, n)
		rules = append(rules, compiledRule{from: "/*", pattern: regexp.MustCompile(`^(?:(.*))$`)})
		for i := 1; i < n; i++ {
			from := "/p" + strconv.Itoa(i)
			rules = append(rules, compiledRule{from: from, pattern: regexp.MustCompile("^(?:" + from + ")$")})
		}
		return rules
	}

	require.True(t, shadowedRules(shadowing(maxShadowChecked), nil))
	require.False(t, shadowedRules(shadowing(maxShadowChecked+1), nil))
}

// benchRules builds n non-overlapping rules, the last of which is the one a
// benchmark request matches.
func benchRules(n int) []Rule {
	rules := make([]Rule, 0, n)
	for i := range n {
		id := strconv.Itoa(i)
		rules = append(rules, Rule{From: "/old" + id + "/*", To: "/new" + id + "/$1"})
	}
	return rules
}

// Benchmark_Redirect_New measures building the middleware, which is where rule
// order is settled. It is parameterized over the rule count because that is
// what a per-rule startup cost shows up in.
func Benchmark_Redirect_New(b *testing.B) {
	for _, n := range []int{1, 10, 100, 500} {
		b.Run(strconv.Itoa(n)+"-rules", func(b *testing.B) {
			rules := benchRules(n)
			b.ReportAllocs()
			for b.Loop() {
				New(Config{RuleList: rules})
			}
		})
	}
}

// Benchmark_Redirect_NewDeprecatedMap is the same over the deprecated map,
// which has to be ordered before it can be used.
func Benchmark_Redirect_NewDeprecatedMap(b *testing.B) {
	for _, n := range []int{1, 10, 100, 500} {
		b.Run(strconv.Itoa(n)+"-rules", func(b *testing.B) {
			rules := make(map[string]string, n)
			for _, rule := range benchRules(n) {
				rules[rule.From] = rule.To
			}
			b.ReportAllocs()
			for b.Loop() {
				New(Config{Rules: rules})
			}
		})
	}
}

// Sequential because FewestAllocs uses testing.AllocsPerRun.
func Test_Redirect_NoCapturesDoesNotAllocate(t *testing.T) {
	app := testApp(Config{RuleList: []Rule{{From: "/old", To: " /ne\tw "}}}, false)
	handler := app.Handler()
	ctx := new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fiber.MethodGet)
	ctx.Request.SetRequestURI("/old")
	allocs := apptest.FewestAllocs(200, 1, func() {
		ctx.Response.Reset()
		handler(ctx)
	})
	require.Equal(t, fiber.StatusFound, ctx.Response.StatusCode())
	require.Equal(t, "/new", string(ctx.Response.Header.Peek(fiber.HeaderLocation)))
	require.Zero(t, allocs)
}

// Benchmark_Redirect_Handler measures the request path over the target shapes
// that cost different amounts to compose.
func Benchmark_Redirect_Handler(b *testing.B) {
	for _, tc := range []struct {
		name    string
		request string
		rules   []Rule
	}{
		{name: "static", rules: []Rule{{From: "/old", To: "/new"}}, request: "/old"},
		{name: "one-capture", rules: []Rule{{From: "/api/*", To: "/v2/$1"}}, request: "/api/users"},
		{name: "two-captures", rules: []Rule{{From: "/users/*/orders/*", To: "/user/$1/order/$2"}}, request: "/users/7/orders/9"},
		{name: "guarded-host", rules: []Rule{{From: "/cdn/*", To: "https://$1.cdn.example.com/"}}, request: "/cdn/images"},
		{name: "with-query", rules: []Rule{{From: "/api/*", To: "/v2/$1"}}, request: "/api/users?a=1&b=2"},
		{name: "miss", rules: benchRules(50), request: "/nothing/here"},
		{name: "last-of-50", rules: benchRules(50), request: "/old49/thing"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			app := fiber.New()
			app.Use(New(Config{RuleList: tc.rules}))
			app.Get("/*", func(c fiber.Ctx) error { return c.SendString("fell through") })

			b.ReportAllocs()
			for b.Loop() {
				resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, tc.request, http.NoBody))
				if err != nil {
					b.Fatal(err)
				}
				resp.Body.Close() //nolint:errcheck // the body is empty and the error says nothing here
			}
		})
	}
}

// Test_Redirect_CaptureInAuthorityIsRefused pins the rule that replaced the
// per-value authority analysis: a target whose host holds a capture never
// compiles, whatever the author pinned around it. The table is the corpus the
// old analysis was built from, so every bypass it once had to reason about is
// now answered by the same line.
func Test_Redirect_CaptureInAuthorityIsRefused(t *testing.T) {
	t.Parallel()
	targets := []string{
		// The whole host, in every shape it was written.
		"https://$1", "//$1", "https://$1$2", "https://$1:$2", "https://$1.$2",
		// A label beside author text, which used to be honored.
		"https://$1.example.com", "https://$1.example.com/", "https://$1.abc.def",
		"https://$1cdn.example.com", "https://$1xyz.example.com", "https://$1.cafe", "https://$1.de",
		"https://assets.$1.com", "https://tenant-$1/app", "//$1.assets.example.com/",
		"https://$1.assets.example.com$2", "https://$1.cdn.example.com:8080",
		// Trailing label with nothing pinned after it.
		"https://cdn.example.com$1", "https://example.com$1", "https://example.com$1/health", "//$1.",
		// Ports, which the host analysis had to tell apart from labels.
		"https://cdn.example.com:$1", "https://cdn.example.com:$1/health", "https://127.0.0.1:$1",
		"https://[::1]:$1/health", "https://$1:8080", "//$1:8080", "https://example.com:$1$2",
		// Userinfo, where a value could move the host past an "@".
		"https://$1@example.com", "https://$1@example.com/", "myapp://$1@example.com",
		"https://user@$1.example.com/",
		// Percent-escapes and IDN, which the analysis decoded and mapped.
		"https://$1%41.example.com", "https://$1.例え.jp/", "https://$1.xn--r8jz45g.jp/",
		// Non-special scheme, where a backslash does not end the authority.
		"myapp://example.com$1", `myapp://example.com\$1`, `myapp://$1\@example.com`,
		// A special scheme reaches its host without the "//", so the span has to
		// be read there too: "https:host" and "https://host" name the same host.
		"https:$1", "https:cdn.example.com$1", "ws:$1.example.com", "HTTPS:$1",
		"https:$1@example.com",
	}

	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			requireRule(t, false, "/r/*", target, "/r/evil.com", "")
		})
	}
}

// Test_Redirect_CaptureOutsideAuthorityStillRedirects is the other half: the
// refusal is scoped to the authority, so a capture in the path, query or
// fragment of an absolute target is untouched.
func Test_Redirect_CaptureOutsideAuthorityStillRedirects(t *testing.T) {
	t.Parallel()
	redirectTestRun(t, false, "/r/*", []redirectTestCase{
		{name: "path", target: "https://cdn.example.com/$1", request: "/r/a/b", want: "https://cdn.example.com/a/b"},
		{name: "path under a port", target: "https://cdn.example.com:8080/$1", request: "/r/x", want: "https://cdn.example.com:8080/x"},
		{name: "query", target: "https://cdn.example.com/?q=$1", request: "/r/x", want: "https://cdn.example.com/?q=x"},
		{name: "fragment", target: "https://cdn.example.com/#$1", request: "/r/x", want: "https://cdn.example.com/#x"},
		{name: "userinfo pinned, path captured", target: "https://user@cdn.example.com/$1", request: "/r/x", want: "https://user@cdn.example.com/x"},
		{name: "relative target", target: "/new/$1", request: "/r/x", want: "/new/x"},
		{name: "no capture at all", target: "https://cdn.example.com/fixed", request: "/r/x", want: "https://cdn.example.com/fixed"},
	})
}
