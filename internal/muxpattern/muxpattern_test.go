package muxpattern

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_Check(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{ // text of the error, "" for none
		"/":                  "",
		"/users/{id}":        "",
		"/%3Aid/%2A/%2B/%5C": "",
		"/users/:id":         `":id" is a pattern of Fiber's own router`,
		"/users/:id<int>?":   `":id<int>?" is a pattern of Fiber's own router`,
		"/*":                 `"*" is a pattern of Fiber's own router`,
		"/files*":            `"files*" is a pattern of Fiber's own router`,
		"/files/+":           `"+" is a pattern of Fiber's own router`,
		`/name\:verb`:        `"name\\:verb" is a pattern of Fiber's own router`,
		"users/{id}":         "does not start with a slash",
		"/{from}-{to}":       "bad wildcard",
		"/{path...}/x":       "not at end",
		"/{id}/x/{id}":       "duplicate wildcard name",
		"/a//b":              "unclean path",
		"/a/../b":            "unclean path",
	} {
		for _, err := range []error{Check(path), CheckPrefix(path)} {
			if want == "" {
				require.NoError(t, err, path)
			} else {
				require.ErrorContains(t, err, want, path)
			}
		}
	}
	for path, want := range map[string]string{ // what only a Use route refuses
		"/users/{$}":       "covers every path below its own",
		"/files/{path...}": "covers every path below its own",
		"/api/v:version":   `"v:version" is a pattern of Fiber's own router`,
		"/files+":          `"files+" is a pattern of Fiber's own router`,
	} {
		require.NoError(t, Check(path))
		require.ErrorContains(t, CheckPrefix(path), want)
	}
}

// Test_ParsePrefix_CoversAsServeMux pins what a guard mounted with Use relies on: its prefix covers a path exactly when
// ServeMux finds a route on or below that prefix, however the client spells the path.
func Test_ParsePrefix_CoversAsServeMux(t *testing.T) {
	t.Parallel()
	paths := []string{
		"/", "/x", "/café", "/café/x", "/caf%C3%A9", "/caf%c3%a9/x", "/cafe/x", "/caf%C3%A9x", "/tag@2x/x", "/tag%402x/x",
		"/a%2Fb/x", "/a%2fb", "/a/b/x", "/a", "/ab", "/orgs", "/orgs/", "/orgs/acme", "/orgs/acme/x", "/orgs/a%2Fb/x",
		"/orgs/a%20b", "/a%2525/x", "/a%25/x", "/A/x",
	}
	for _, prefix := range []string{"/", "/café", "/caf%C3%A9", "/tag@2x", "/a%2Fb", "/a", "/orgs/{org}", "/orgs/{org}/x", "/a%2525"} {
		mux := http.NewServeMux()
		mux.Handle(strings.TrimSuffix(prefix, "/")+"/", http.NotFoundHandler())
		if prefix != "/" {
			mux.Handle(prefix, http.NotFoundHandler())
		}
		for _, path := range paths {
			_, found := mux.Handler(httptest.NewRequest(http.MethodGet, path, http.NoBody))
			_, ok := ParsePrefix(prefix).Match(path, false, nil)
			require.Equal(t, found != "", ok, "prefix %s, path %s", prefix, path)
		}
	}
	// It covers more for a segment that ServeMux takes for no {org}: a handler on "/orgs/{rest...}" may still get the path.
	for path, want := range map[string]bool{"/orgs/%2F/x": true, "/orgs/%2F": true, "/orgs//x": true, "/orgs//": true, "/orgs/": false} {
		_, ok := ParsePrefix("/orgs/{org}").Match(path, false, nil)
		require.Equal(t, want, ok, path)
	}
}

// Test_Tree_FindsAsServeMux puts patterns into one Tree that a ServeMux takes only for different methods, and expects it to
// find those that a ServeMux with that pattern alone picks for the path, or redirects to.
func Test_Tree_FindsAsServeMux(t *testing.T) {
	t.Parallel()
	patterns := []string{
		"/{$}", "/a", "/a/", "/a/{$}", "/a/{x}", "/{x}/b", "/a/b", "/{x}/{y}/c", "/{x}/b/{rest...}", "/{x}", "/caf%C3%A9/{x}", "/a%2Fb",
		"/a/%2F", "/a/%2F/b", "/a/%2F/",
	}
	var tree Tree
	for _, pattern := range patterns {
		tree.Add(Parse(pattern), pattern)
	}
	for _, path := range []string{
		"/", "/a", "/a/", "/a/b", "/a/b/", "/a/b/c", "/a/z/", "/z", "/z/", "/z/b", "/z/b/c", "/z/b/c/d", "/z/y/c", "/z/y/c/",
		"/caf%c3%a9/1", "/caf%C3%A9", "/a%2Fb", "/a%2fb/", "/z/y/x",
		"/%2F", "/a/%2F", "/a/%2f/", "/a/%2F/b", "/a/%2F/z", "/z/%2F", "/z/%2F/c", // an escaped slash alone is one at the end
	} {
		var want []string
		for _, pattern := range patterns {
			mux := http.NewServeMux()
			mux.Handle(pattern, http.NotFoundHandler())
			if _, found := mux.Handler(httptest.NewRequest(http.MethodGet, path, http.NoBody)); found != "" {
				want = append(want, pattern)
			}
		}
		require.ElementsMatch(t, want, tree.Find(nil, path, false), path)
	}
	require.Contains(t, tree.Find(nil, "/a%2Fb", false), "/a%2Fb")
	require.NotContains(t, tree.Find(nil, "/a%2Fb", true), "/a%2Fb") // the path is "/a%2Fb" once it is decoded
	require.Nil(t, (*Tree)(nil).Find(nil, "/a", false))
}

func Test_Pattern_Match(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern, path string
		values        []string
		end           int
		ok            bool
		unescaped     bool
	}{
		{pattern: "/users/{id}", path: "/users/a%2Fb", values: []string{"a%2Fb"}, end: 12, ok: true},
		{pattern: "/users/{id}", path: "/users/a%2Fb", values: []string{"a%2Fb"}, end: 12, ok: true, unescaped: true},
		{pattern: "/users/{id}", path: "/users/7/x", values: []string{"7"}, end: 8, ok: true},
		{pattern: "/users/{id}", path: "/users/", values: []string{""}},
		{pattern: "/u/{user}/{file...}", path: "/u/me/a/b.txt", values: []string{"me", "a/b.txt"}, end: 13, ok: true},
		{pattern: "/files/{path...}", path: "/files/", values: []string{""}, end: 7, ok: true},
		{pattern: "/files/{path...}", path: "/files", values: []string{""}},
		{pattern: "/images/", path: "/images/a/b", end: 11, ok: true},
		{pattern: "/images/{$}", path: "/images/", end: 8, ok: true},
		{pattern: "/images/{$}", path: "/images/a"},
		{pattern: "/images/{$}", path: "/images/%2F", end: 11, ok: true},
		{pattern: "/images/%2F", path: "/images/", end: 8, ok: true},
		{pattern: "/images/%2F", path: "/images/%2f", end: 11, ok: true},
		{pattern: "/users/{id}", path: "/users/%2F", values: []string{""}},
		{pattern: "/users/{id}", path: "/users/%2F", values: []string{"%2F"}, end: 10, ok: true, unescaped: true},
		{pattern: "/caf%C3%A9", path: "/café", end: 6, ok: true, unescaped: true},
		{pattern: "/a%2541", path: "/a%41", end: 5, ok: true, unescaped: true},
	} {
		values := make([]string, len(Parse(tc.pattern).Names()))
		end, ok := Parse(tc.pattern).Match(tc.path, tc.unescaped, values)
		require.Equal(t, tc.ok, ok, "%s %s", tc.pattern, tc.path)
		if ok {
			require.Equal(t, tc.end, end, "%s %s", tc.pattern, tc.path)
			require.ElementsMatch(t, tc.values, values, "%s %s", tc.pattern, tc.path)
		}
	}
}

func Test_Pattern_Prefix(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string]string{
		"/": "/", "/{$}": "/", "/files/{path...}": "/files", "/u/{user}/": "/u/:user", "/users/{id}": "/users/:id",
	} {
		require.Equal(t, want, Parse(pattern).Prefix().Fiber(), pattern)
	}
}

func Test_Pattern_Fiber(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string]string{
		"/":                       "/",
		"/users/{id}/posts/{nr}":  "/users/:id/posts/:nr",
		"/files/{path...}":        "/files/*",
		"/images/":                "/images/",
		"/images/{$}":             "/images/",
		"/café/v1:x+y/%2A/%3Aid/": `/caf%C3%A9/v1\:x\+y/%2A/\:id/`,
	} {
		require.Equal(t, want, Parse(pattern).Fiber(), pattern)
	}
}

func Test_Pattern_Equal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{a: "/x/{a}", b: "/%78/{b}", want: true},
		{a: "/x/", b: "/x/{rest...}", want: true},
		{a: "/x/{a}", b: "/x/a"},
		{a: "/x/{a}", b: "/x/{a...}"},
		{a: "/x/{$}", b: "/x/"},
		{a: "/x", b: "/x/y"},
		{a: "/x", b: "/y"},
	} {
		require.Equal(t, tc.want, Parse(tc.a).Equal(Parse(tc.b)), "%s %s", tc.a, tc.b)
	}
}
