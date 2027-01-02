// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/utils/v2/swar"
	"github.com/stretchr/testify/require"
)

// Test_RouteTree_LeadsToEveryMatch is the safety contract of the tree and its filters: a scan of the bucket for a path
// stops at every route of the stack that Route.match accepts, in registration order. The routes are made up of few
// segments, so that they share some and differ in others, ahead of parameters and behind them. Half of the apps have
// hardly any but constants and plain parameters, as few routes are listed otherwise.
func Test_RouteTree_LeadsToEveryMatch(t *testing.T) {
	t.Parallel()
	plain := []string{"users", "Users", "teams", "v1", "v2", "x.json", "a-segment-of-over-16-bytes", ":a", ":b"}
	other := []string{
		":c?", "*", "+", ":d.json", ":e-:f", ":g:h", "pre-:i", "pre-:k?", ":j<int>", "",
		"pre-x-:m", "prelude:n", "tea:o", "v:p", strings.Repeat("z", 60) + ":l",
	}
	values := []string{
		"users", "TEAMS", "v1", "v2", "x.json", "a-segment-of-over-16-bytes", "7", "a-b", "pre-1", "pre-x-1", "preludes", "",
		strings.Repeat("z", 60),
	}
	matched, listed, bySeveral, byLead, guessed := 0, 0, 0, 0, 0
	for seed := range 400 {
		dice := rand.New(rand.NewPCG(uint64(seed), 0))
		pick := func(from []string) string { return from[dice.IntN(len(from))] }
		app := New(Config{StrictRouting: seed%2 == 0, CaseSensitive: seed%3 == 0})
		patterns, usual, odd := make([]string, 10+dice.IntN(60)), plain, 12
		if seed%8 == 7 { // many endpoints that share each of their segments, of which hardly any is a parameter
			patterns, usual, odd = make([]string, 600), plain[2:7], 400
		}
		for i := range patterns {
			for range 1 + dice.IntN(5) {
				segments := usual
				if dice.IntN(odd) == 0 || (seed%4 < 2 && dice.IntN(3) == 0) {
					segments = other
				}
				patterns[i] += "/" + pick(segments)
			}
			if dice.IntN(8) > 0 {
				patterns[i] = "/api" + patterns[i]
			}
			if dice.IntN(20) == 0 { // about as many slashes as a signature tells apart
				patterns[i] = "/api" + strings.Repeat("/v1", filterMaxCount-3) + patterns[i]
			}
			if dice.IntN(odd/2) == 0 {
				app.Use(patterns[i], testEmptyHandler)
			} else {
				app.Get(patterns[i], testEmptyHandler)
			}
		}
		app.startupProcess()

		c := app.AcquireCtx(routerTestRequestCtx(MethodGet, "/")).(*DefaultCtx) //nolint:errcheck,forcetypeassert // default app returns DefaultCtx
		for range 50 {
			// a pattern with values for its parameters, at times with another segment, cut short, going on, or without
			// the leading slash, as an override can leave a path
			segments := append(strings.Split(pick(patterns), "/"), pick(values))
			for i, segment := range segments[1:] {
				if strings.ContainsAny(segment, ":*+") || dice.IntN(8) == 0 {
					segments[1+i] = pick(values)
				}
			}
			if dice.IntN(8) == 0 { // up to around the end of pathSlashes.bits
				segments[min(2, len(segments)-1)] = strings.Repeat("z", slashBits-10+dice.IntN(10))
			}
			c.pathOriginal = strings.Join(segments[:max(len(segments)-dice.IntN(3), 2)], "/")
			if dice.IntN(30) == 0 {
				c.pathOriginal = c.pathOriginal[1:]
			}
			c.configDependentPaths()

			bucket := c.bucketIn(app.tree)
			stops := bucket.routes
			if bucket.filter != nil {
				listed++
				if run := bucket.filter.run; run.end-run.first > 2 {
					bySeveral++
				}
				if bucket.filter.lead != 0 {
					byLead++
				}
				// Where a scan goes on does not depend on where it has been: Endpoint and the lookahead go ahead of Next.
				filter := *bucket.filter
				filter.first.notCounts = [2]uint16{math.MaxUint16, math.MaxUint16} // a scan from the start
				var from, got [4]int
				var not [4]uint32
				for i := range got {
					from[i], not[i] = dice.IntN(len(bucket.routes)+1), dice.Uint32N(2)*sigMiddleware
					got[i] = c.nextCandidate(&filter, from[i], not[i])
				}
				for i := range got {
					c.scan.filter = nil
					require.Equal(t, c.nextCandidate(&filter, from[i], not[i]), got[i], "app %d: from %v for %q", seed, from[:i+1], c.pathOriginal)
				}
				// Nor does it pass a match when it starts at the first endpoint, or for one, and does without a scan.
				at := int(bucket.filter.first.at)
				for i, not := range []uint32{0, sigMiddleware} {
					c.scan.filter = nil
					first := c.nextCandidate(bucket.filter, at*(1-i), not)
					if c.scan.filter == nil {
						guessed++
					}
					for _, route := range bucket.routes[at:first] {
						require.False(t, (i == 0 || !route.use) && route.match(string(c.detectionPath), string(c.path), &c.values, pathSlashes{}),
							"app %d: passes %s for %q", seed, route.Path, c.pathOriginal)
					}
				}
				stops, c.scan.filter = nil, nil
				for i := c.nextCandidate(bucket.filter, 0, 0); i < len(bucket.routes); i = c.nextCandidate(bucket.filter, i+1, 0) {
					stops = append(stops, bucket.routes[i])
				}
			}
			for _, route := range app.stack[c.methodInt] {
				if !route.match(string(c.detectionPath), string(c.path), &c.values, pathSlashes{}) {
					continue
				}
				i := slices.Index(stops, route)
				require.GreaterOrEqual(t, i, 0, "app %d: no stop at %s for %q", seed, route.Path, c.pathOriginal)
				stops = stops[i+1:]
				matched++
			}
		}
		app.ReleaseCtx(c)
	}
	require.Greater(t, matched, 20000, "the corpus must match")
	require.Greater(t, listed, 5000, "the corpus must go through lists")
	require.Greater(t, bySeveral, 500, "the corpus must go through lists by three segments or more")
	require.Greater(t, byLead, 5000, "the corpus must go through lists by a lead")
	require.Greater(t, guessed, 500, "the corpus must do without a scan at times")
}

// Test_SegmentKey compares the keys of a path's segments, and of a route for just that path, with those of the segments
// it splits into, with slashes ahead of, at and behind the last byte whose slashes are known up front.
func Test_SegmentKey(t *testing.T) {
	t.Parallel()
	for n := range slashBits * 2 {
		for _, tail := range []string{"", "/", "/x", "/x/", "//y"} {
			path := "/api/" + strings.Repeat("z", n) + tail
			c := &DefaultCtx{slashes: slashesOf(path), detectionPath: append([]byte(path), make([]byte, swar.WordLen)...)[:len(path)]}
			parser := parseRoute(path, nil)
			parser.computeKeys(path, false)
			segments, start := strings.Split(path, "/")[1:], 1
			for seg := range filterSegments {
				for end := seg + 1; end <= filterSegments; end++ {
					want, wantFrom := segAbsent, len(path)
					if seg < len(segments) {
						text := strings.Join(segments[seg:min(end, len(segments))], "/")
						want, wantFrom = hashSegment(append([]byte(text), make([]byte, swar.WordLen)...), 0, len(text)), start
					}
					key, from := c.segmentKey(uint8(seg), uint8(end))
					require.Equal(t, want, key, "segments %d to %d of %q", seg, end, path)
					require.Equal(t, wantFrom, from, "segments %d to %d of %q", seg, end, path)
					require.Equal(t, want, parser.segmentKey(uint8(seg), uint8(end)), "segments %d to %d of route %q", seg, end, path)
				}
				if seg < len(segments) {
					start += len(segments[seg]) + 1
				}
			}
		}
	}
	// In a signature, two keys share a bit exactly when they differ and one is inverted.
	for a := range 256 {
		for b := range 256 {
			require.Equal(t, a == b, segKey(a<<8).sig()&^segKey(b<<8).sig() == 0)
		}
	}
}

// A path that starts a segment with the constant of a route leads to it, however long that is.
func Test_SegPart(t *testing.T) {
	t.Parallel()
	for n := range 300 {
		segment := []byte(strings.Repeat("abcdefg", 43)[:n+1])
		part := partOf(segment[:n])
		require.Equal(t, n >= 3, part != 0, "a constant of %d bytes", n)
		require.True(t, part == 0 || part.leads(segment), "a constant of %d bytes", n)
		require.False(t, part.leads(nil), "a constant of %d bytes", n)
	}
}

// The lead of a route is the first constant of three bytes or more that a parameter follows in its segment.
func Test_RouteParser_Lead(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string]string{
		"/api/img-:id":           "/img-",
		"/api/v:version/img-:id": "/img-",
		"/api/tea:a/img-:id":     "/tea",
		"/api/img/:id/doc-*":     "/doc-",
	} {
		app := New()
		app.Get(pattern, testEmptyHandler)
		app.startupProcess()
		parser := app.stack[app.methodInt(MethodGet)][0].routeParser
		require.Equal(t, want, parser.lead(), pattern)
		require.Equal(t, partOf([]byte(want[1:])), parser.keys.part, pattern)
	}
}

// The lists go by as many bytes of the leads as leave a scan the fewest routes to go through.
func Test_LeadLength(t *testing.T) {
	t.Parallel()
	numbered := func(lead string, n int, more ...string) []string {
		for i := range n {
			more = append(more, lead+strconv.Itoa(i)+"-")
		}
		return more
	}
	for _, tc := range []struct {
		name  string
		leads []string
		want  int
	}{
		{name: "One", leads: []string{"/img-"}, want: len("/img-")},
		{name: "ShortestTellsApart", leads: []string{"/img-", "/video-", "/document-"}, want: len("/img-")},
		{name: "ShortestLeavesFew", leads: numbered("/res", 200), want: len("/res0-")},
		{name: "OneTooShort", leads: numbered("/res", 200, "/res"), want: len("/res0-")},
		{name: "LongStartInCommon", leads: numbered("/report-2024-q", 20), want: len("/report-2024-q0-")},
		{name: "OverAByte", leads: numbered("/"+strings.Repeat("a", 300), 20), want: math.MaxUint8},
	} {
		got, _ := leadLength(tc.leads, int64(len(tc.leads)))
		require.Equal(t, tc.want, int(got), tc.name)
	}
}

// A route is still reached when its lead is too short for the lists.
func Test_BucketFilter_ShortLead(t *testing.T) {
	t.Parallel()
	app := New()
	for i := range 100 {
		app.Get("/api/v1/res"+strconv.Itoa(i)+"-:id", func(c Ctx) error { return c.SendString(c.Route().Path) })
	}
	app.Get("/api/v1/res:x", func(c Ctx) error { return c.SendString(c.Route().Path) })
	app.startupProcess()
	_, filter := routerTestBucket(app, MethodGet, "/ap")
	require.Equal(t, len("/res0-"), int(filter.lead))
	apptest.ExpectBody(t, app, "/api/v1/resort", StatusOK, "/api/v1/res:x")
	apptest.ExpectBody(t, app, "/api/v1/res42-7", StatusOK, "/api/v1/res42-:id")
}

// Test_BucketFilter_Narrows pins what the filter is for: the routes a request loads stay few as a bucket grows,
// wherever its routes differ, and it goes through those it reads on the way once. Hardly more are on the way than it
// lets through. Which segments it goes by is up to them.
func Test_BucketFilter_Narrows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		path     string       // of a request for each resource, which "#" stands for, or "@" and "$" for one in groups of 20
		patterns []string     // the routes of each resource
		runs     []segmentRun // of the lists, if they go by more than listSeg
		n        int          // the number of resources
		through  int          // the number of routes the filter lets through for a path at most, the middleware included
		listSeg  uint8
		sigSeg   uint8
		leadSeg  uint8
		lead     uint8
	}{
		{name: "FirstSegments", path: "/api/v1/#/42", patterns: []string{"/api/v1/#", "/api/v1/#/:id"}, n: 50, through: 2, listSeg: 2, sigSeg: noSegment},
		{name: "BehindParameters", path: "/orgs/x/7/#/42", patterns: []string{"/orgs/:org/:id/#", "/orgs/:org/:id/#/:sub"}, n: 50, through: 2, listSeg: 3, sigSeg: noSegment},
		{name: "SomeDeeper", path: "/api/x/#/y", patterns: []string{"/api/:x", "/api/:x/#/:y", "/api/:x/#/:y/:z"}, n: 25, through: 2, listSeg: 2, sigSeg: noSegment},
		{name: "TwoSegments", path: "/api/x/#/b", patterns: []string{"/api/:x/#/a", "/api/:x/#/b", "/api/:x/#/c"}, n: 25, through: 2, runs: []segmentRun{{2, 4}}, sigSeg: noSegment},
		{
			name: "DeeperInOneList", path: "/api/x/res0/7/@a",
			patterns: []string{"/api/:x/#", "/api/:x/#/*", "/api/:x/res0/:id/@a", "/api/:x/res0/:id/@b", "/api/:x/res0/:id/@c", "/api/:x/res0/:id/@d", "/api/:x/res0/:id/@e", "/api/:x/res0/:id/@f"},
			n:        20, through: 3, listSeg: 2, sigSeg: 4,
		},
		{name: "OptionalParameter", path: "/api/#/7", patterns: []string{"/api/#/:x?"}, n: 25, through: 2, listSeg: 1, sigSeg: noSegment},
		{name: "Lead", path: "/api/x/#-42", patterns: []string{"/api/:x/#-:id/y", "/api/:x/#-:id", "/api/:x/#-:id?"}, n: 150, through: 3, sigSeg: noSegment, leadSeg: 2, lead: 6},
		{name: "LeadAmongConstants", path: "/api/v1/#-42", patterns: []string{"/api/v1/#", "/api/v1/#/:id", "/api/v1/#-:id"}, n: 50, through: 2, listSeg: 2, sigSeg: noSegment, leadSeg: 2, lead: 6},
		{name: "LeadOfTwo", path: "/api/x/#-42", patterns: []string{"/api/:x/#-:id/y", "/api/:x/#-:id", "/api/:x/#"}, n: 50, through: 2, listSeg: 2, sigSeg: noSegment, leadSeg: 2, lead: 6},
		{name: "LeadBesideDeeper", path: "/api/v1/#-42", patterns: []string{"/api/v1/#-:id", "/api/v1/x/#"}, n: 50, through: 2, listSeg: 3, sigSeg: noSegment, leadSeg: 2, lead: 6},
		{name: "DeeperBesideLead", path: "/api/v1/x/#", patterns: []string{"/api/v1/#-:id", "/api/v1/x/#"}, n: 50, through: 2, listSeg: 3, sigSeg: noSegment, leadSeg: 2, lead: 6},
		{name: "BehindALead", path: "/api/v1/img-7/#", patterns: []string{"/api/v1/img-:id/#"}, n: 50, through: 2, listSeg: 3, sigSeg: noSegment},
		{name: "AheadOfAPart", path: "/api/#/res-42", patterns: []string{"/api/#/res-:id"}, n: 50, through: 2, listSeg: 1, sigSeg: noSegment},
		{name: "InGroups", path: "/api/@/$", patterns: []string{"/api/@/$"}, n: 160, through: 2, runs: []segmentRun{{1, 3}}, sigSeg: noSegment},
		{name: "InGroupsAroundAConstant", path: "/api/@/v2/$", patterns: []string{"/api/@/v2/$"}, n: 160, through: 2, runs: []segmentRun{{1, 4}}, sigSeg: noSegment},
		{name: "InGroupsBehindAParameter", path: "/orgs/x/@/y/$", patterns: []string{"/orgs/:org/@/:id/$"}, n: 160, through: 2, runs: []segmentRun{{2, 3}, {4, 5}}, sigSeg: noSegment},
		{name: "InGroupsAndOpen", path: "/api/@/$", patterns: []string{"/api/@/$", "/api/@/:id"}, n: 160, through: 3, runs: []segmentRun{{1, 3}}, sigSeg: 1},
		{name: "BesideOpen", path: "/api/#", patterns: []string{"/api/#", "/api/:x/@"}, n: 160, through: 2, listSeg: 1, sigSeg: 2},
		{name: "ManyInAList", path: "/api/x/users", patterns: []string{"/api/:x/users", "/api/:x/#"}, n: 50, through: 51, listSeg: 2, sigSeg: noSegment},
		{name: "BehindTheBitmap", path: "/api/" + strings.Repeat("x", slashBits) + "/#", patterns: []string{"/api/:x/#"}, n: 50, through: 2, listSeg: 2, sigSeg: noSegment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fill := func(pattern string, i int) string {
				return strings.NewReplacer("#", "res"+strconv.Itoa(i), "@", "group"+strconv.Itoa(i/20), "$", "act"+strconv.Itoa(i%20)).Replace(pattern)
			}
			app := New()
			app.Use(func(c Ctx) error { return c.Next() })
			for i := range tc.n {
				for _, pattern := range tc.patterns {
					if i%20 == 0 || strings.ContainsAny(pattern, "#$") || !strings.Contains(pattern, "@") { // one of the group is once
						app.Get(fill(pattern, i), testEmptyHandler)
					}
				}
			}
			app.startupProcess()
			routes, filter := routerTestBucket(app, MethodGet, tc.path[:3])
			require.Equal(t, []uint8{tc.sigSeg, tc.leadSeg, tc.lead}, []uint8{filter.sigSeg, filter.leadSeg, filter.lead})
			if tc.runs == nil {
				tc.runs = []segmentRun{{tc.listSeg, tc.listSeg + 1}}
			}
			require.Equal(t, tc.runs, append([]segmentRun{filter.run}, filter.moreRuns...))

			run, longest := 0, 0
			for _, slot := range filter.slots {
				run++
				if slot.key == segOpen {
					run = 0
				}
				longest = max(longest, run)
			}
			require.Less(t, longest, 20, "the keys spread over the slots")

			most := 0
			for i := range tc.n {
				path := fill(tc.path, i)
				c := app.AcquireCtx(routerTestRequestCtx(MethodGet, path)).(*DefaultCtx) //nolint:errcheck,forcetypeassert // default app returns DefaultCtx
				require.Positive(t, c.nextCandidate(filter, 0, sigMiddleware), "a scan for an endpoint passes over the middleware")
				through, once := 0, *filter // a copy that ends for a scan which comes back to a route it has passed
				once.routes = slices.Clone(filter.routes)
				for i := c.nextCandidate(&once, 0, 0); i < len(routes); i = c.nextCandidate(&once, i+1, 0) {
					through++
					copy(once.routes[:i], slices.Repeat(once.routes[len(routes):], i))
				}
				most = max(most, through)

				onTheWay := 0
				_, at := c.askFilter(filter)
				for ; int(at) < len(routes); at = filter.routes[at].next {
					onTheWay++
				}
				for at := c.scan.byLead; filter.lead != 0 && int(at) < len(routes); at = filter.routes[at].next {
					onTheWay++
				}
				for at := filter.routes[0].open; int(at) < len(routes); at = filter.routes[at+1].open {
					onTheWay++
				}
				require.LessOrEqual(t, onTheWay, tc.through+max(tc.n/4, 12), path)
				app.ReleaseCtx(c)
			}
			require.Equal(t, tc.through, most)
		})
	}
}

// The first resource behind the middleware, a list and an item, is reached without a scan: as Next goes on, and as the
// lookahead starts.
func Test_BucketFilter_FirstResource(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error { return c.Next() })
	for i := range filterMinBucket {
		app.Get("/api/v1/res"+strconv.Itoa(i), testEmptyHandler)
		app.Get("/api/v1/res"+strconv.Itoa(i)+"/:id", testEmptyHandler)
	}
	app.Post("/api/v1/res0", testEmptyHandler)
	app.Use("/api/v1/res0", func(c Ctx) error { return c.Next() })
	app.Post("/api/v1/res0/:id", testEmptyHandler)
	for i := range filterMinBucket {
		app.Post("/api/v1/other"+strconv.Itoa(i), testEmptyHandler)
		app.Put("/api/v1/res0/:id/"+string(rune('a'+i)), testEmptyHandler)
	}
	app.startupProcess()
	for _, tc := range []struct {
		method, path   string
		next, endpoint int // the positions a hop from the first endpoint and one for an endpoint lead to
		scans          bool
	}{
		{method: MethodGet, path: "/api/v1/res0", next: 1, endpoint: 1},
		{method: MethodGet, path: "/api/v1/res0/42", next: 2, endpoint: 2},
		{method: MethodGet, path: "/api/v1/res1", next: 3, endpoint: 3, scans: true},
		{method: MethodGet, path: "/api/v1/res1/42", next: 4, endpoint: 4, scans: true},
		{method: MethodPost, path: "/api/v1/res0", next: 1, endpoint: 1},
		{method: MethodPost, path: "/api/v1/res0/42", next: 2, endpoint: 3, scans: true},  // a middleware is in between
		{method: MethodPut, path: "/api/v1/res0/42/b", next: 1, endpoint: 3, scans: true}, // its constant is not all that tells the first one apart
	} {
		c := app.AcquireCtx(routerTestRequestCtx(tc.method, tc.path)).(*DefaultCtx) //nolint:errcheck,forcetypeassert // default app returns DefaultCtx
		filter := c.bucketIn(app.tree).filter
		require.Equal(t, tc.next, c.nextCandidate(filter, 1, 0), "%s %s", tc.method, tc.path)
		require.Equal(t, tc.scans, c.scan.filter != nil, "%s %s", tc.method, tc.path)
		c.scan.filter = nil
		require.Equal(t, tc.endpoint, c.nextCandidate(filter, 0, sigMiddleware), "%s %s", tc.method, tc.path)
		require.Equal(t, tc.scans, c.scan.filter != nil, "%s %s", tc.method, tc.path)
		app.ReleaseCtx(c)
	}
}

// Test_BucketFilter_NotStale compares every filter with one built anew from its bucket, after each way an app gains,
// loses or rewrites routes. Methods that hold the same routes share a filter, and only those.
func Test_BucketFilter_NotStale(t *testing.T) {
	t.Parallel()
	handler := func(c Ctx) error { return c.Next() }
	app := New()
	for i := range filterMinBucket {
		app.Get("/api/v1/r"+strconv.Itoa(i)+"/:id", handler)
		app.Post("/api/v1/s"+strconv.Itoa(i), handler)
	}
	app.Use("/api", handler)
	app.Group("/api/v1/grp", handler).Get("/:x/y", handler)
	sub := New()
	for i := range filterMinBucket {
		sub.Get("/m"+strconv.Itoa(i)+"/:id", handler)
	}
	app.Use("/api/v1/mounted", sub)
	check := func(stage string, shared bool) {
		filters := make(map[string]*bucketFilter)
		for _, method := range app.config.RequestMethods {
			routes, filter := routerTestBucket(app, method, "/ap")
			require.Equal(t, (&filterBuilder{}).build(routes, nil), filter, "%s: %s", stage, method)
			filters[method] = filter
		}
		require.NotNil(t, filters[MethodGet], stage)
		require.Equal(t, shared, filters[MethodGet] == filters[MethodHead], stage)
		require.NotSame(t, filters[MethodHead], filters[MethodPost], stage)
	}

	app.startupProcess()
	check("after startup", true)
	app.Get("/api/v1/late/:id", handler)
	app.RemoveRoute("/api/v1/s0")
	_ = app.RebuildTree()
	check("after runtime registration", true)
	app.Head("/api/v1/head", handler)
	_ = app.RebuildTree()
	check("with a route of its own for HEAD", false)
}

// Two methods with the same patterns do not share a filter if a route of the one is a middleware of the other, nor do
// two whose leads differ only ahead of the end.
func Test_BucketFilter_NotSharedAcrossKinds(t *testing.T) {
	t.Parallel()
	app := New()
	for i := range filterMinBucket {
		app.Get("/api/a"+strconv.Itoa(i)+"res-:id", testEmptyHandler)
		app.Post("/api/b"+strconv.Itoa(i)+"res-:id", testEmptyHandler)
	}
	resp := apptest.Do(t, app, apptest.Req(MethodPost, "/api/b1res-7"))
	require.Equal(t, StatusOK, resp.StatusCode)

	app = New()
	for i := range filterMinBucket {
		app.Add([]string{MethodGet, MethodPost}, "/api/r"+strconv.Itoa(i), testEmptyHandler)
	}
	app.Get("/api/x/*", testEmptyHandler)
	app.Use("/api/x/*", func(c Ctx) error { return c.Next() })
	app.Post("/api/x/*", testEmptyHandler)
	resp = apptest.Do(t, app, apptest.Req(MethodPatch, "/api/x/1"))
	require.Equal(t, "GET, HEAD, POST", resp.Header.Get(HeaderAllow))
}

// Neither middleware that runs for every path makes a bucket worth a filter, nor do routes that no segment tells apart.
func Test_BucketFilter_CountsWhatItCanRuleOut(t *testing.T) {
	t.Parallel()
	app := New()
	for i := range filterMinBucket {
		app.Use(func(c Ctx) error { return c.Next() })
		app.Get("/r"+strconv.Itoa(i), testEmptyHandler)
		app.Post("/api/:p"+strconv.Itoa(i), testEmptyHandler)
		app.Post("/api/:p"+strconv.Itoa(i)+"/:id", testEmptyHandler)
	}
	app.Get("/api/v1", testEmptyHandler)
	app.startupProcess()
	for method, n := range map[string]int{MethodGet: filterMinBucket + 1, MethodPost: 3 * filterMinBucket} {
		routes, filter := routerTestBucket(app, method, "/ap")
		require.Len(t, routes, n)
		require.Nil(t, filter, method)
	}
}

// Two methods share a filter if their routes have the same patterns. The same hash of each segment is not enough, as the
// lists can go by a hash of several.
func Test_BucketFilter_SharedByPattern(t *testing.T) {
	t.Parallel()
	key := func(segment string) segKey {
		return hashSegment(append([]byte(segment), make([]byte, swar.WordLen)...), 0, len(segment))
	}
	twin := ""
	for i := 0; key(twin) != key("act9"); i++ {
		twin = "twin" + strconv.Itoa(i)
	}
	app := New()
	for i := range 100 {
		path := "/api/v" + strconv.Itoa(i/10) + "/act" + strconv.Itoa(i%10)
		app.Get(path, testEmptyHandler)
		if i == 99 {
			path = "/api/v9/" + twin
		}
		app.Post(path, testEmptyHandler)
		app.Put(path, testEmptyHandler)
	}
	apptest.Expect(t, app, apptest.Req(MethodPost, "/api/v9/"+twin), StatusOK)
	_, get := routerTestBucket(app, MethodGet, "/ap")
	_, post := routerTestBucket(app, MethodPost, "/ap")
	_, put := routerTestBucket(app, MethodPut, "/ap")
	require.NotSame(t, get, post)
	require.Same(t, post, put)
}

// Routes behind a long shared prefix are told apart as well.
func Test_BucketFilter_DeepPrefix(t *testing.T) {
	t.Parallel()
	app := New()
	for i := range filterMinBucket {
		app.Get("/api/v1/orgs/:org/teams/:team/projects/:project/r"+strconv.Itoa(i), testEmptyHandler)
	}
	app.startupProcess()
	_, filter := routerTestBucket(app, MethodGet, "/ap")
	require.NotNil(t, filter)
	require.Equal(t, segmentRun{8, 9}, filter.run)
}

// countingConstraint refuses every value and counts how often it is asked.
type countingConstraint struct{ calls *int }

func (countingConstraint) Name() string { return "counting" }

func (c countingConstraint) Execute(string, ...string) bool {
	*c.calls++
	return false
}

// The SkipUnmatchedRoutes lookahead matches a route of a filtered bucket once.
func Test_BucketFilter_LookaheadMatchesOnce(t *testing.T) {
	t.Parallel()
	calls := 0
	app := New(Config{SkipUnmatchedRoutes: true, DisableHeadAutoRegister: true})
	app.RegisterCustomConstraint(countingConstraint{calls: &calls})
	app.Use(func(c Ctx) error { return c.Next() })
	for i := range filterMinBucket {
		app.Get("/api/v1/res"+strconv.Itoa(i)+"/:id<counting>", testEmptyHandler)
	}
	for i := range filterMinBucket {
		calls = 0
		apptest.Expect(t, app, "/api/v1/res"+strconv.Itoa(i)+"/42", StatusNotFound)
		require.Equal(t, 1, calls, "res%d", i)
	}
}

// sharedPrefixApp returns an app with an API of 100 resources under one prefix,
// whose routes all share a tree bucket, behind a middleware.
func sharedPrefixApp(prefix string, cfg ...Config) *App {
	app := New(cfg...)
	app.Use(func(c Ctx) error { return c.Next() })
	for i := range 100 {
		res := prefix + "/res" + strconv.Itoa(i)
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
		app := sharedPrefixApp("/api/v1", Config{SkipUnmatchedRoutes: skip})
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

// Benchmark_Router_SharedParam has a parameter ahead of the segment that tells the routes apart.
func Benchmark_Router_SharedParam(b *testing.B) {
	app := sharedPrefixApp("/orgs/:org")
	for _, res := range []string{"res0", "res99", "missing"} {
		b.Run(res, func(b *testing.B) {
			appHandler, c := routerBenchHandler(app, MethodGet, "/orgs/acme/"+res+"/42")
			b.ReportAllocs()
			for b.Loop() {
				appHandler(c)
			}
		})
	}
}

// Benchmark_Router_ThreeSegments has the routes differ in three path segments, of which none tells many apart.
func Benchmark_Router_ThreeSegments(b *testing.B) {
	app := New()
	for i := range 1000 {
		app.Get("/api/v"+strconv.Itoa(i/100)+"/res"+strconv.Itoa(i/10%10)+"/act"+strconv.Itoa(i%10), testEmptyHandler)
	}
	for _, last := range []string{"act9", "nope"} {
		b.Run(last, func(b *testing.B) {
			appHandler, c := routerBenchHandler(app, MethodGet, "/api/v9/res9/"+last)
			b.ReportAllocs()
			for b.Loop() {
				appHandler(c)
			}
		})
	}
}

// Benchmark_Router_DeepPrefix has the routes differ in their ninth path segment.
func Benchmark_Router_DeepPrefix(b *testing.B) {
	app := sharedPrefixApp("/api/v1/orgs/:org/teams/:team/projects/:project")
	appHandler, c := routerBenchHandler(app, MethodGet, "/api/v1/orgs/a/teams/b/projects/c/res99/42")
	b.ReportAllocs()
	for b.Loop() {
		appHandler(c)
	}
}
