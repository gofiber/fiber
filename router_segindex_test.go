// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

// Test_SegIndex_FindsEveryMatch is the safety contract of the index: from any
// position in the bucket, a scan through it stops at every route that
// Route.match accepts, in bucket order.
func Test_SegIndex_FindsEveryMatch(t *testing.T) {
	t.Parallel()
	next := func(c Ctx) error { return c.Next() }
	paths := []string{"/", "/api", "/api/v1", "/api/v1/", "/api/v1/other", "/api/v2/res1", "/api/v1/res1/7/items/8/9"}
	for _, res := range []string{"res0", "res1", "RES2", "res9", "res10", "res"} {
		for _, rest := range []string{"", "/", "/7", "/7/", "/items", "/7/items", "-7", "-7/items", "/a/b/c", "/7.json"} {
			paths = append(paths, "/api/v1/"+res+rest)
		}
	}
	for _, cfg := range []Config{{}, {StrictRouting: true}, {CaseSensitive: true}} {
		app := New(cfg)
		app.Use(next)
		app.Use("/api", next)
		app.Get("/api/v1/:any", testEmptyHandler)
		for i := range 10 {
			res := "/api/v1/res" + strconv.Itoa(i)
			for _, rest := range []string{"", "/", "/:id", "/:id?", "/:id/items", "/*", "-:id", "/:name.json"} {
				app.Get(res+rest, testEmptyHandler)
			}
			app.Use(res, next)
			app.Use(res+"/:id", next)
		}
		app.Get("/api/:version/res1", testEmptyHandler)
		app.Get("/api/*", testEmptyHandler)
		app.RebuildTree()

		routes, filter := routerTestBucket(app, MethodGet, "/ap")
		require.NotNil(t, filter.index)
		require.Equal(t, 3, filter.index.depth)
		require.Nil(t, filter.prints)

		for _, path := range paths {
			c := app.AcquireCtx(routerTestRequestCtx(MethodGet, path)).(*DefaultCtx) //nolint:errcheck,forcetypeassert // default app returns DefaultCtx
			detectionPath := string(c.detectionPath)
			for _, first := range []int{0, 1, len(routes) / 2, len(routes) - 1} {
				var want, got []int
				var scan routeScan
				scan.init(detectionPath, pathHeadWord(detectionPath), c.pathSlashCount(app))
				for i := first; i < len(routes); i++ {
					if routes[i].match(detectionPath, path, &c.values, skipSlashFilters) {
						want = append(want, i)
					}
				}
				for i := scan.skip(filter, first, first, &c.pathPrint); i < len(routes); i = scan.skip(filter, i+1, first, &c.pathPrint) {
					if routes[i].match(detectionPath, path, &c.values, skipSlashFilters) {
						got = append(got, i)
					}
				}
				require.Equal(t, want, got, "%s from %d with %+v", path, first, cfg)
			}
			app.ReleaseCtx(c)
		}
	}
}

// Test_SegIndex_OnlyWhereItHelps pins the buckets that go without an index:
// small ones, and those whose routes share or leave open every leading segment.
func Test_SegIndex_OnlyWhereItHelps(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		before string
		after  string
		n      int
		depth  int // 0 for no index
	}{
		{name: "small", before: "/api/v1/res", n: segIndexMinBucket - 1},
		{name: "distinct", before: "/api/v1/res", n: segIndexMinBucket, depth: 3},
		{name: "distinct first segment", before: "/res", after: "/:id", n: segIndexMinBucket, depth: 1},
		{name: "distinct past a parameter", before: "/api/:id/res", n: segIndexMinBucket},
		{name: "distinct past the depth limit", before: "/api/1/2/3/4/5/6/7/8/res", n: segIndexMinBucket},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			for i := range tc.n {
				app.Get(tc.before+strconv.Itoa(i)+tc.after, testEmptyHandler)
			}
			app.RebuildTree()
			_, filter := routerTestBucket(app, MethodGet, tc.before)
			require.NotNil(t, filter)
			if tc.depth == 0 {
				require.Nil(t, filter.index)
				return
			}
			require.NotNil(t, filter.index)
			require.Equal(t, tc.depth, filter.index.depth)
			require.Len(t, filter.index.fixed, tc.n)
		})
	}
}

// countingConstraint refuses every value and counts how often it is asked.
type countingConstraint struct{ calls *int }

func (countingConstraint) Name() string { return "counting" }

func (c countingConstraint) Execute(string, ...string) bool {
	*c.calls++
	return false
}

// The SkipUnmatchedRoutes lookahead tests the first routes of an indexed bucket
// ahead of the index, which must not go through them again.
func Test_SegIndex_LookaheadMatchesOnce(t *testing.T) {
	t.Parallel()
	calls := 0
	app := New(Config{SkipUnmatchedRoutes: true, DisableHeadAutoRegister: true})
	app.RegisterCustomConstraint(countingConstraint{calls: &calls})
	app.Use(func(c Ctx) error { return c.Next() })
	for i := range segIndexMinBucket {
		app.Get("/api/v1/res"+strconv.Itoa(i)+"/:id<counting>", testEmptyHandler)
	}
	for i := range segIndexMinBucket {
		calls = 0
		apptest.Expect(t, app, "/api/v1/res"+strconv.Itoa(i)+"/42", StatusNotFound)
		require.Equal(t, 1, calls, "res%d", i)
	}
}

func Test_SegmentsEnd(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/", "/a", "/a/", "/a/b", "/api/v1/users", "/api/v1/users/42/items", "//", "/a//b", "/a/b/c/d/e/f/g/h/i"} {
		var ends []int // where each segment ends, by a plain walk
		for i := 1; i <= len(path); i++ {
			if i == len(path) || path[i] == slashDelimiter {
				ends = append(ends, i)
			}
		}
		for depth := 1; depth <= len(ends)+1; depth++ {
			want := -1
			if depth <= len(ends) {
				want = ends[depth-1]
			}
			require.Equal(t, want, segmentsEnd(path, depth), "%s at %d", path, depth)
		}
	}
}

// sharedPrefixApp returns an app with an API of 100 resources under one prefix,
// whose routes all share a tree bucket, behind a middleware.
func sharedPrefixApp(cfg ...Config) *App {
	app := New(cfg...)
	app.Use(func(c Ctx) error { return c.Next() })
	for i := range 100 {
		res := "/api/v1/res" + strconv.Itoa(i)
		app.Get(res, testEmptyHandler)
		app.Post(res, testEmptyHandler)
		app.Get(res+"/:id", testEmptyHandler)
		app.Put(res+"/:id", testEmptyHandler)
		app.Delete(res+"/:id", testEmptyHandler)
	}
	return app
}

func Benchmark_Router_SharedPrefix(b *testing.B) {
	for _, skip := range []bool{false, true} {
		app := sharedPrefixApp(Config{SkipUnmatchedRoutes: skip})
		for _, res := range []string{"res0", "res99", "missing"} {
			b.Run(res+"/skip="+strconv.FormatBool(skip), func(b *testing.B) {
				appHandler, c := routerBenchHandler(app, MethodGet, "/api/v1/"+res+"/42")
				b.ReportAllocs()
				for b.Loop() {
					appHandler(c)
				}
			})
		}
	}
}
