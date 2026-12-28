package paginate

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// --- Config tests ---

// Test_ConfigDefault covers the config New runs with: the documented defaults,
// filled in for what a config leaves out or sets out of range.
func Test_ConfigDefault(t *testing.T) {
	t.Parallel()
	// defaults spells ConfigDefault out, so a change to it fails here.
	defaults := Config{
		PageKey: "page", DefaultPage: 1, LimitKey: "limit", DefaultLimit: 10, MaxLimit: DefaultMaxLimit,
		DefaultSort: "id", OffsetKey: "offset", CursorKey: "cursor",
	}
	override, cursor, maxLimit := defaults, defaults, defaults
	override.PageKey, override.LimitKey, override.DefaultPage, override.DefaultLimit = "p", "l", 5, 50
	cursor.CursorKey, cursor.CursorParam = "after", "starting_after"
	maxLimit.MaxLimit = 50
	clamped := maxLimit
	clamped.DefaultLimit = 50
	sorts := defaults
	sorts.DefaultSort, sorts.AllowedSorts = "name", []string{"name", "date"}

	for _, tc := range []struct {
		name string
		cfg  []Config
		want Config
	}{
		{"no config", nil, defaults},
		{"override", []Config{{PageKey: "p", LimitKey: "l", DefaultPage: 5, DefaultLimit: 50}}, override},
		{"override cursor key", []Config{{CursorKey: "after", CursorParam: "starting_after"}}, cursor},
		{"negative defaults", []Config{{DefaultPage: -1, DefaultLimit: -1}}, defaults},
		{"zero MaxLimit is normalized", []Config{{MaxLimit: 0}}, defaults},
		{"MaxLimit is kept", []Config{{MaxLimit: 50}}, maxLimit},
		{"DefaultLimit above MaxLimit is clamped", []Config{{DefaultLimit: 100, MaxLimit: 50}}, clamped},
		{"DefaultSort outside AllowedSorts falls back to the first allowed", []Config{{DefaultSort: "id", AllowedSorts: []string{"name", "date"}}}, sorts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, configDefault(tc.cfg...))
		})
	}
}

// --- PageInfo tests ---

func Test_SortOrderFromString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected SortOrder
	}{
		{"asc", ASC},
		{"desc", DESC},
		{"DESC", DESC},
		{"Desc", DESC},
		{"invalid", ASC},
		{"", ASC},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, SortOrderFromString(tt.input))
		})
	}
}

func Test_PageInfoStart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		pageInfo PageInfo
		expected int
	}{
		{"Page 1, limit 10", PageInfo{Page: 1, Limit: 10}, 0},
		{"Page 1, limit 1", PageInfo{Page: 1, Limit: 1}, 0},
		{"Page 2, limit 10", PageInfo{Page: 2, Limit: 10}, 10},
		{"Page 2, limit 1", PageInfo{Page: 2, Limit: 1}, 1},
		{"Page 3, limit 20", PageInfo{Page: 3, Limit: 20}, 40},
		{"With offset", PageInfo{Page: 2, Limit: 10, Offset: 25}, 25},
		{"Zero page", PageInfo{Page: 0, Limit: 10}, 0},
		// In cursor mode, Page is 0 (not set). Start() should return 0, not negative.
		{"Cursor mode", PageInfo{Page: 0, Limit: 20}, 0},
		{"Overflow clamps to MaxInt", PageInfo{Page: int(^uint(0) >> 1), Limit: 100}, int(^uint(0) >> 1)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, tt.pageInfo.Start())
		})
	}
}

func Test_PageInfoSortBy(t *testing.T) {
	t.Parallel()
	p := NewPageInfo(1, 10, 0, nil)
	p.SortBy("name", ASC).SortBy("date", DESC)

	require.Len(t, p.Sort, 2)
	require.Equal(t, "name", p.Sort[0].Field)
	require.Equal(t, ASC, p.Sort[0].Order)
	require.Equal(t, "date", p.Sort[1].Field)
	require.Equal(t, DESC, p.Sort[1].Order)
}

// Test_PageInfoPageURLs covers the next and previous page links, with the
// default query keys and with custom ones.
func Test_PageInfoPageURLs(t *testing.T) {
	t.Parallel()
	const users, items = "https://example.com/users", "https://example.com/items"
	const filtered = users + "?filter=active"
	capped := "/items?limit=10&page=" + strconv.Itoa(math.MaxInt)
	cappedOffset := "/items?limit=10&offset=" + strconv.Itoa(math.MaxInt)
	next, prev := (*PageInfo).NextPageURL, (*PageInfo).PreviousPageURL
	nextWithKeys := func(p *PageInfo, base string) string { return p.NextPageURLWithKeys(base, "p", "per_page") }
	prevWithKeys := func(p *PageInfo, base string) string { return p.PreviousPageURLWithKeys(base, "p", "size") }

	for _, tc := range []struct {
		pageURL    func(*PageInfo, string) string
		name, base string
		expected   string
		pageInfo   PageInfo
	}{
		{next, "Next, middle page", users, users + "?limit=10&page=3", PageInfo{Page: 2, Limit: 10}},
		{next, "Next, first page", users, users + "?limit=20&page=2", PageInfo{Page: 1, Limit: 20}},
		{prev, "Previous, middle page", users, users + "?limit=10&page=1", PageInfo{Page: 2, Limit: 10}},
		{prev, "Previous, first page returns empty", users, "", PageInfo{Page: 1, Limit: 20}},
		{next, "Next keeps the query", filtered, filtered + "&limit=10&page=3", PageInfo{Page: 2, Limit: 10}},
		{prev, "Previous keeps the query", filtered, filtered + "&limit=10&page=2", PageInfo{Page: 3, Limit: 10}},
		{
			next, "Next keeps pairs with ';' or a stray '%'", "/items?filter=a;b&q=100%",
			"/items?filter=a%3Bb&limit=10&page=3&q=100%25",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps a stray '%' in the path and the fragment", "/files/100%?page=2#50%",
			"/files/100%?limit=10&page=3#50%",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps a stray '%' in the path without a query", "/files/100%",
			"/files/100%?limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			prev, "Previous keeps a stray '%' in the path", "/files/100%?page=2",
			"/files/100%?limit=10&page=1",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next escapes bytes a URL may not hold", "/ü/a\"<b>?x=1#ü",
			"/%C3%BC/a%22%3Cb%3E?limit=10&page=3&x=1#%C3%BC",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			// /\evil.example would lead a browser to that host
			next, "Next escapes a backslash", "/\\evil.example/items?page=2",
			"/%5Cevil.example/items?limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps an escaped path as it is", "/a%20b/c%2Fd?page=2",
			"/a%20b/c%2Fd?limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps a fragment without a query", "/items#top",
			"/items?limit=10&page=3#top",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next treats a '?' after '#' as part of the fragment", "/items#a?page=9",
			"/items?limit=10&page=3#a?page=9",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next with an empty query", "/items?",
			"/items?limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps repeated keys in order", "/items?tag=b&tag=a&page=2",
			"/items?limit=10&page=3&tag=b&tag=a",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps a key without a value", "/items?debug&page=2",
			"/items?debug=&limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next decodes '+' and escapes like c.Query", "/items?q=a+b%26c&page=2",
			"/items?limit=10&page=3&q=a+b%26c",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next replaces a repeated page key", "/items?page=1&page=2",
			"/items?limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			prev, "Previous keeps pairs with ';' or a stray '%'", "/items?filter=a;b&q=100%&page=2",
			"/items?filter=a%3Bb&limit=10&page=1&q=100%25",
			PageInfo{Page: 2, Limit: 10},
		},
		{next, "Next does not overflow", "/items", capped, PageInfo{Page: math.MaxInt, Limit: 10}},
		{next, "Next offset does not overflow", "/items", cappedOffset, PageInfo{Offset: math.MaxInt - 5, Limit: 10}},
		{nextWithKeys, "Next with keys", users, users + "?p=3&per_page=10", PageInfo{Page: 2, Limit: 10}},
		{
			nextWithKeys, "Next offset with keys", items, items + "?per_page=10&skip=35",
			PageInfo{config: &Config{OffsetKey: "skip"}, Offset: 25, Limit: 10},
		},
		{prevWithKeys, "Previous with keys", items, items + "?p=2&size=15", PageInfo{Page: 3, Limit: 15}},
		{
			prev, "Previous offset reaches zero", items + "?page=3&offset=5&filter=active",
			items + "?filter=active&limit=10&offset=0",
			PageInfo{Page: 3, Offset: 5, Limit: 10},
		},
		{
			prevWithKeys, "Previous offset with keys reaches zero", items + "?p=3&skip=10&filter=active",
			items + "?filter=active&size=15&skip=0",
			PageInfo{config: &Config{OffsetKey: "skip"}, Page: 3, Offset: 10, Limit: 15},
		},
		{prevWithKeys, "Previous with keys, first page returns empty", items, "", PageInfo{Page: 1, Limit: 15}},
		{next, "Next keeps a base URL that url.Parse rejects", "http://[::1", "http://[::1?limit=10&page=3", PageInfo{Page: 2, Limit: 10}},
		{
			next, "Next keeps a value holding a semicolon", "/items?filter=a;b&page=2",
			"/items?filter=a%3Bb&limit=10&page=3",
			PageInfo{Page: 2, Limit: 10},
		},
		{
			next, "Next keeps a percent sign that starts no escape", "/items?q=100%&page=2",
			"/items?limit=10&page=3&q=100%25",
			PageInfo{Page: 2, Limit: 10},
		},
		{next, "Next replaces an encoded page key", "/items?p%61ge=2&x=1", "/items?limit=10&page=3&x=1", PageInfo{Page: 2, Limit: 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.expected, tc.pageURL(&tc.pageInfo, tc.base))
		})
	}
}

// Test_parseQuery covers how the URL helpers read the query of a base URL: as
// fasthttp reads the request's, so a link keeps every parameter the middleware
// and the handler saw.
func Test_parseQuery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		want url.Values
		raw  string
	}{
		{url.Values{"filter": {"a;b"}}, "filter=a;b"},
		{url.Values{"q": {"100%"}}, "q=100%"},
		{url.Values{"q": {"%zz"}, "x": {"A"}}, "q=%zz&x=%41"},
		{url.Values{"a b": {"c d"}}, "a+b=c+d"},
		{url.Values{"flag": {""}, "x": {"1"}}, "flag&x=1"},
		{url.Values{"": {"v"}}, "=v"},
		{url.Values{"x": {"1"}}, "&&x=1&"},
		{url.Values{"k": {"1", "2"}}, "k=1&k=2"},
		{url.Values{"page": {"2"}}, "p%61ge=2"},
		{url.Values{}, ""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, parseQuery(tc.raw))
		})
	}
}

// Test_PaginatePageLinksKeepQuery follows a next page link back through the
// app: the handler must read the same parameters from it as from the request
// it was made for, whatever they hold.
func Test_PaginatePageLinksKeepQuery(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/items", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		c.Set("X-Next", info.NextPageURL(c.OriginalURL()))
		values := []string{c.Query("filter"), c.Query("q"), c.Query("name"), strconv.Itoa(info.Page)}
		return c.SendString(strings.Join(values, "|"))
	})

	const target = "/items?filter=a;b&q=100%&name=caf%C3%A9&page=2"
	resp := apptest.ExpectBody(t, app, target, fiber.StatusOK, "a;b|100%|café|2")
	apptest.ExpectBody(t, app, resp.Header.Get("X-Next"), fiber.StatusOK, "a;b|100%|café|3")
}

func Test_encodeQueryValues(t *testing.T) {
	t.Parallel()
	cases := []url.Values{
		{},
		{"a": {"1"}},
		{"filter": {"active"}, "page": {"2"}, "limit": {"10"}},
		{"q": {"a b+c&d=e", "second value"}, "sp ace": {"100%"}},
		{"unicode": {"héllo wörld"}, "reserved": {";/?:@&=+$,#[]"}},
		{"empty": {""}, "multi": {"", "x", ""}},
	}
	for _, q := range cases {
		require.Equal(t, q.Encode(), encodeQueryValues(q))
	}
}

func Test_PageInfoCursorFields(t *testing.T) {
	t.Parallel()
	p := &PageInfo{Cursor: "abc123", HasMore: true, NextCursor: "def456"}

	require.Equal(t, "abc123", p.Cursor)
	require.True(t, p.HasMore)
	require.Equal(t, "def456", p.NextCursor)
}

func Test_CursorValuesRoundTrip(t *testing.T) {
	t.Parallel()
	original := map[string]any{"id": float64(42), "created_at": "2026-01-01T00:00:00Z"}

	p := &PageInfo{}
	require.NoError(t, p.SetNextCursor(original))

	require.True(t, p.HasMore)
	require.NotEmpty(t, p.NextCursor)

	p2 := &PageInfo{Cursor: p.NextCursor}
	decoded := p2.CursorValues()

	require.NotNil(t, decoded)
	require.InEpsilon(t, float64(42), decoded["id"], 0)
	require.Equal(t, "2026-01-01T00:00:00Z", decoded["created_at"])
}

// oversizedCursor returns a cursor longer than maxCursorLen that is otherwise
// valid, Base64 of a JSON object, so only the length limit can refuse it.
func oversizedCursor() string {
	data, err := json.Marshal(map[string]string{"id": strings.Repeat("a", maxCursorLen)})
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

// Test_CursorValuesUndecodable covers the cursors CursorValues cannot decode.
func Test_CursorValuesUndecodable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		cursor string
	}{
		{name: "empty cursor", cursor: ""},
		{name: "invalid base64", cursor: "not-valid-base64!!!"},
		{name: "valid base64 but invalid JSON", cursor: "bm90LWpzb24"},
		{name: "cursor longer than maxCursorLen", cursor: oversizedCursor()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &PageInfo{Cursor: tc.cursor}
			require.Nil(t, p.CursorValues())
		})
	}
}

// Test_NextCursorURL covers the next cursor link, with the default query keys
// and with custom ones, for a page with and without a next cursor.
func Test_NextCursorURL(t *testing.T) {
	t.Parallel()
	const users = "https://example.com/users"
	withKeys := func(p *PageInfo, base string) string { return p.NextCursorURLWithKeys(base, "after", "per_page") }

	for _, tc := range []struct {
		cursorURL  func(*PageInfo, string) string
		name, base string
		expected   string // %s stands for the next cursor
		hasMore    bool
	}{
		{(*PageInfo).NextCursorURL, "with HasMore", users, users + "?cursor=%s&limit=20", true},
		{(*PageInfo).NextCursorURL, "without HasMore", users, "", false},
		{withKeys, "with keys, has more", users, users + "?after=%s&per_page=20", true},
		{withKeys, "with keys, no more", users, "", false},
		{
			(*PageInfo).NextCursorURL, "drops the old cursor, the page and the offset",
			users + "?page=3&offset=20&cursor=old&filter=active", users + "?cursor=%s&filter=active&limit=20", true,
		},
		{
			withKeys, "with keys drops the default cursor key",
			users + "?cursor=old&page=3", users + "?after=%s&per_page=20", true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &PageInfo{Limit: 20}
			expected := tc.expected
			if tc.hasMore {
				require.NoError(t, p.SetNextCursor(map[string]any{"id": float64(42)}))
				expected = fmt.Sprintf(expected, p.NextCursor)
			}
			require.Equal(t, expected, tc.cursorURL(p, tc.base))
		})
	}
}

// Test_CursorValuesPreParsed covers a PageInfo whose cursor the middleware
// already decoded: CursorValues returns that data without decoding again.
func Test_CursorValuesPreParsed(t *testing.T) {
	t.Parallel()
	parsed := map[string]any{"id": float64(7)}
	p := &PageInfo{Cursor: "not-valid-base64!!!", cursorData: parsed}
	require.Equal(t, parsed, p.CursorValues())
}

// Test_SetNextCursorErrors covers the values SetNextCursor cannot turn into a
// cursor: it returns ErrCursorEncode and leaves NextCursor and HasMore unset.
func Test_SetNextCursorErrors(t *testing.T) {
	t.Parallel()
	errMarshal := errors.New("marshal failed")
	for _, tc := range []struct {
		pageInfo *PageInfo
		values   map[string]any
		wantErr  error
		name     string
	}{
		{
			name:     "marshal error",
			pageInfo: &PageInfo{jsonMarshal: func(any) ([]byte, error) { return nil, errMarshal }},
			values:   map[string]any{"id": float64(1)},
			wantErr:  errMarshal,
		},
		{
			name:     "token longer than maxCursorLen",
			pageInfo: &PageInfo{},
			values:   map[string]any{"id": strings.Repeat("a", maxCursorLen)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.pageInfo.SetNextCursor(tc.values)
			require.ErrorIs(t, err, ErrCursorEncode)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			require.Empty(t, tc.pageInfo.NextCursor)
			require.False(t, tc.pageInfo.HasMore)
		})
	}
}

func Test_SetNextCursorSetsFields(t *testing.T) {
	t.Parallel()
	p := &PageInfo{Limit: 10}
	require.NoError(t, p.SetNextCursor(map[string]any{"id": float64(1)}))
	require.True(t, p.HasMore)
	require.NotEmpty(t, p.NextCursor)
}

// --- Middleware handler tests ---

// paginateTestApp returns an app that runs New(cfg...) in front of GET /, which
// answers with the PageInfo the middleware stored on the request context as
// JSON, or with 400 when it stored none.
func paginateTestApp(cfg ...Config) *fiber.App {
	app := fiber.New()
	app.Use(New(cfg...))
	app.Get("/", pageInfoHandler)
	return app
}

// pageInfoHandler answers with the PageInfo on the request context as JSON, or
// with 400 when there is none.
func pageInfoHandler(c fiber.Ctx) error {
	pageInfo, ok := FromContext(c)
	if !ok {
		return fiber.ErrBadRequest
	}
	return c.JSON(pageInfo)
}

// paginateResponse is what Test_PaginateWithQueries' handler derives from the
// PageInfo, including the page links it builds from the request's base URL.
type paginateResponse struct {
	NextPageURL     string      `json:"next_page_url"`
	PreviousPageURL string      `json:"prev_page_url"`
	Sort            []SortField `json:"sort"`
	Page            int         `json:"page"`
	Limit           int         `json:"limit"`
	Offset          int         `json:"offset"`
	Start           int         `json:"start"`
}

func Test_PaginateWithQueries(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	app.Use(New(Config{DefaultSort: "id"}))

	app.Get("/", func(c fiber.Ctx) error {
		pageInfo, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}

		return c.JSON(paginateResponse{
			Page:            pageInfo.Page,
			Limit:           pageInfo.Limit,
			Offset:          pageInfo.Offset,
			Start:           pageInfo.Start(),
			Sort:            pageInfo.Sort,
			NextPageURL:     pageInfo.NextPageURL(c.BaseURL()),
			PreviousPageURL: pageInfo.PreviousPageURL(c.BaseURL()),
		})
	})

	resp := apptest.Expect(t, app, "/?page=2&limit=20", fiber.StatusOK)
	var body paginateResponse
	require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, resp), &body))

	require.Equal(t, 2, body.Page)
	require.Equal(t, 20, body.Limit)
	require.Equal(t, 0, body.Offset)
	require.Equal(t, 20, body.Start)
	require.Equal(t, "http://example.com?limit=20&page=3", body.NextPageURL)
	require.Equal(t, "http://example.com?limit=20&page=1", body.PreviousPageURL)
	require.Equal(t, []SortField{{Field: "id", Order: ASC}}, body.Sort)
}

func Test_PaginatePageURLs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, target, wantNext, wantPrevious string
		start, nextStart, previousStart      string
		config                               Config
	}{
		{
			"offset", "/items?offset=25&limit=10&filter=active",
			"/items?filter=active&limit=10&offset=35", "/items?filter=active&limit=10&offset=15",
			"25", "35", "15",
			Config{},
		},
		{
			"offset and custom keys", "/items?skip=25&p=3&size=10&filter=active",
			"/items?filter=active&p=3&size=10&skip=35", "/items?filter=active&p=3&size=10&skip=15",
			"25", "35", "15",
			Config{OffsetKey: "skip", PageKey: "p", LimitKey: "size"},
		},
		{
			"offset reaching zero and custom keys", "/items?skip=5&p=3&size=10",
			"/items?p=3&size=10&skip=15", "/items?size=10&skip=0",
			"5", "15", "0",
			Config{OffsetKey: "skip", PageKey: "p", LimitKey: "size"},
		},
		{
			"offset reaching zero and custom default page", "/items?offset=5&page=3&limit=10",
			"/items?limit=10&offset=15&page=3", "/items?limit=10&page=1",
			"5", "15", "0",
			Config{DefaultPage: 2},
		},
		{
			"page and custom keys", "/items?p=2&size=5",
			"/items?p=3&size=5", "/items?p=1&size=5",
			"5", "10", "0",
			Config{PageKey: "p", LimitKey: "size"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(tc.config))
			app.Get("/items", func(c fiber.Ctx) error {
				info, ok := FromContext(c)
				if !ok {
					return fiber.ErrBadRequest
				}
				c.Set("X-Next-Page", info.NextPageURL(c.OriginalURL()))
				c.Set("X-Previous-Page", info.PreviousPageURL(c.OriginalURL()))
				return c.SendString(strconv.Itoa(info.Start()))
			})

			first := apptest.ExpectBody(t, app, tc.target, fiber.StatusOK, tc.start)
			next := first.Header.Get("X-Next-Page")
			previous := first.Header.Get("X-Previous-Page")
			require.Equal(t, tc.wantPrevious, previous)
			require.Equal(t, tc.wantNext, next)
			apptest.ExpectBody(t, app, next, fiber.StatusOK, tc.nextStart)
			apptest.ExpectBody(t, app, previous, fiber.StatusOK, tc.previousStart)
		})
	}
}

// cursorFor returns the cursor token of {"id": id}, as SetNextCursor makes it.
func cursorFor(id int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(`{"id":` + strconv.Itoa(id) + `}`))
}

// Test_PaginateCursorLinksAdvance follows the next cursor link a handler builds
// back through the app: each request must read the cursor the link carries, so
// the position moves on, also with renamed keys and a first request through the
// CursorParam alias, whose old cursor the link must not carry along.
func Test_PaginateCursorLinksAdvance(t *testing.T) {
	t.Parallel()
	renamed := Config{CursorKey: "after", LimitKey: "size", CursorParam: "starting_after"}
	for _, tc := range []struct {
		name, first, cursorKey, limitKey string
		cfg                              Config
		firstID                          int // id of the first next cursor
	}{
		{"default keys", "/?limit=5&page=3&offset=20", "cursor", "limit", Config{}, 1},
		{"custom keys through the alias", "/?starting_after=" + cursorFor(0) + "&size=5&page=3", "after", "size", renamed, 1},
		{
			"key wins over the alias", "/?after=" + cursorFor(7) + "&starting_after=" + cursorFor(1) + "&size=5",
			"after", "size", renamed, 8,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(tc.cfg))
			app.Get("/", func(c fiber.Ctx) error {
				info, ok := FromContext(c)
				if !ok {
					return fiber.ErrBadRequest
				}
				id, ok := info.CursorValues()["id"].(float64)
				if !ok {
					id = 0
				}
				if err := info.SetNextCursor(map[string]any{"id": int(id) + 1}); err != nil {
					return err
				}
				c.Set("X-Next", info.NextCursorURL(c.OriginalURL()))
				return c.SendString(strconv.Itoa(int(id) + 1))
			})

			target := tc.first
			for want := tc.firstID; want < tc.firstID+3; want++ {
				resp := apptest.ExpectBody(t, app, target, fiber.StatusOK, strconv.Itoa(want))
				target = resp.Header.Get("X-Next")
				link, err := url.Parse(target)
				require.NoError(t, err)
				q := link.Query()
				require.Equal(t, []string{cursorFor(want)}, q[tc.cursorKey], target)
				require.Equal(t, []string{"5"}, q[tc.limitKey], target)
				require.Len(t, q, 2, target)
			}
		})
	}
}

// Test_PaginateRequests covers what the middleware reads from the query (page,
// limit, offset, sort and cursor), the configuration that renames, defaults or
// bounds those parameters and the PageInfo a handler then finds on the request
// context.
func Test_PaginateRequests(t *testing.T) {
	t.Parallel()
	idAsc := []SortField{{Field: "id", Order: ASC}}
	nameAsc := []SortField{{Field: "name", Order: ASC}}
	nameThenDateDesc := []SortField{{Field: "name", Order: ASC}, {Field: "date", Order: DESC}}
	nameThenIDDesc := []SortField{{Field: "name", Order: ASC}, {Field: "id", Order: DESC}}
	cursor42 := base64.RawURLEncoding.EncodeToString([]byte(`{"id":42}`))
	cursor1 := base64.RawURLEncoding.EncodeToString([]byte(`{"id":1}`))
	byID := []Config{{DefaultSort: "id"}}
	edge := []Config{{DefaultSort: "id", DefaultLimit: 10}}
	maxed := []Config{{DefaultSort: "id", DefaultLimit: 10, MaxLimit: 50}}
	sorted := []Config{{SortKey: "sort", DefaultSort: "id", AllowedSorts: []string{"id", "name", "date"}}}

	for _, tc := range []struct {
		name   string
		target string
		cfg    []Config // none: the middleware is created without a config
		want   PageInfo
		start  int // want.Start()
	}{
		{"offset", "/?offset=20&limit=20", nil, PageInfo{Page: 1, Limit: 20, Offset: 20, Sort: idAsc}, 20},
		{"defaults when no queries", "/", nil, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"defaults when no page", "/?limit=20", nil, PageInfo{Page: 1, Limit: 20, Sort: idAsc}, 0},
		{"defaults when no limit", "/?page=2", nil, PageInfo{Page: 2, Limit: 10, Sort: idAsc}, 10},
		{
			"config default page and default limit", "/",
			[]Config{{DefaultPage: 100, DefaultLimit: DefaultMaxLimit, DefaultSort: "name"}},
			PageInfo{Page: 100, Limit: DefaultMaxLimit, Sort: nameAsc},
			9900,
		},
		{
			"config page key and limit key", "/?site=2&size=5",
			[]Config{{PageKey: "site", LimitKey: "size", DefaultSort: "id"}},
			PageInfo{Page: 2, Limit: 5, Sort: idAsc},
			5,
		},
		{
			"negative default page and default limit values", "/",
			[]Config{{DefaultPage: -1, DefaultLimit: -1, DefaultSort: "id"}},
			PageInfo{Page: 1, Limit: 10, Sort: idAsc},
			0,
		},
		{"Negative page", "/?page=-1", edge, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"Page zero", "/?page=0", edge, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"Negative limit", "/?limit=-10", edge, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"Limit zero", "/?limit=0", edge, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"Limit exceeds max", "/?limit=200", edge, PageInfo{Page: 1, Limit: DefaultMaxLimit, Sort: idAsc}, 0},
		{"Limit within custom max", "/?limit=40", maxed, PageInfo{Page: 1, Limit: 40, Sort: idAsc}, 0},
		{"Limit exceeds custom max", "/?limit=200", maxed, PageInfo{Page: 1, Limit: 50, Sort: idAsc}, 0},
		{"Default Sort", "/", sorted, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"Single Sort", "/?sort=name", sorted, PageInfo{Page: 1, Limit: 10, Sort: nameAsc}, 0},
		{"Multiple Sort", "/?sort=name,-date", sorted, PageInfo{Page: 1, Limit: 10, Sort: nameThenDateDesc}, 0},
		{"Invalid Sort", "/?sort=invalid", sorted, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{"no cursor falls back to page mode", "/?page=3&limit=15", byID, PageInfo{Page: 3, Limit: 15, Sort: idAsc}, 30},
		{
			"cursor with limit", "/?cursor=" + cursor42 + "&limit=20", byID,
			PageInfo{Cursor: cursor42, Limit: 20, Sort: idAsc},
			0,
		},
		{
			"cursor takes priority over page", "/?cursor=" + cursor42 + "&page=5&limit=10", nil,
			PageInfo{Cursor: cursor42, Limit: 10, Sort: idAsc}, // no Page
			0,
		},
		{"empty cursor is the first page", "/?cursor=&limit=10", nil, PageInfo{Page: 1, Limit: 10, Sort: idAsc}, 0},
		{
			"cursor with sort", "/?cursor=" + cursor42 + "&sort=name,-id",
			[]Config{{SortKey: "sort", DefaultSort: "id", AllowedSorts: []string{"id", "name"}}},
			PageInfo{Cursor: cursor42, Limit: 10, Sort: nameThenIDDesc},
			0,
		},
		{
			"cursor with custom key", "/?after=" + cursor1,
			[]Config{{CursorKey: "after"}},
			PageInfo{Cursor: cursor1, Limit: 10, Sort: idAsc},
			0,
		},
		{
			"cursor with param alias", "/?starting_after=" + cursor1,
			[]Config{{CursorParam: "starting_after"}},
			PageInfo{Cursor: cursor1, Limit: 10, Sort: idAsc},
			0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, paginateTestApp(tc.cfg...), tc.target, fiber.StatusOK)
			var got PageInfo
			require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, resp), &got))
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.start, got.Start())
		})
	}
}

// Test_PaginateBadRequest covers the requests a handler finds no PageInfo for,
// because the middleware did not run, and the cursors the middleware refuses.
func Test_PaginateBadRequest(t *testing.T) {
	t.Parallel()
	notJSON := base64.RawURLEncoding.EncodeToString([]byte("not-json"))
	withoutNew := fiber.New()
	withoutNew.Get("/", pageInfoHandler)

	for _, tc := range []struct {
		app    *fiber.App
		name   string
		target string
	}{
		{withoutNew, "FromContext without New", "/"},
		{paginateTestApp(Config{Next: func(_ fiber.Ctx) bool { return true }}), "Next skips the middleware", "/"},
		{paginateTestApp(), "Invalid base64 cursor", "/?cursor=not-valid!!!"},
		{paginateTestApp(), "Valid base64 cursor but invalid JSON", "/?cursor=" + notJSON},
		{paginateTestApp(), "Cursor longer than maxCursorLen", "/?cursor=" + oversizedCursor()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			apptest.Expect(t, tc.app, tc.target, fiber.StatusBadRequest)
		})
	}
}

// Test_PaginateBackwardCursor covers a cursor that comes through
// PreviousCursorKey, and one that comes with a forward cursor beside it.
func Test_PaginateBackwardCursor(t *testing.T) {
	t.Parallel()
	idAsc := []SortField{{Field: "id", Order: ASC}}
	before := []Config{{PreviousCursorKey: "before", CursorParam: "starting_after"}}
	for _, tc := range []struct {
		name, target string
		cfg          []Config
		want         PageInfo
	}{
		{
			"backward cursor", "/?before=" + cursorFor(5), before,
			PageInfo{Cursor: cursorFor(5), Backward: true, Limit: 10, Sort: idAsc},
		},
		{"empty backward cursor is the first page", "/?before=", before, PageInfo{Page: 1, Limit: 10, Sort: idAsc}},
		{"key not configured", "/?before=junk", nil, PageInfo{Page: 1, Limit: 10, Sort: idAsc}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, paginateTestApp(tc.cfg...), tc.target, fiber.StatusOK)
			var got PageInfo
			require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, resp), &got))
			require.Equal(t, tc.want, got)
		})
	}

	for _, target := range []string{
		"/?cursor=" + cursorFor(1) + "&before=" + cursorFor(5),
		"/?starting_after=" + cursorFor(1) + "&before=" + cursorFor(5),
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, paginateTestApp(before...), target, fiber.StatusBadRequest, "conflicting cursors")
		})
	}
}

// Test_PreviousCursorURL covers the previous cursor link, with the configured
// keys and with custom ones.
func Test_PreviousCursorURL(t *testing.T) {
	t.Parallel()
	withKey := configDefault(Config{PreviousCursorKey: "before", CursorParam: "starting_after"})
	withoutKey := configDefault()
	withKeys := func(p *PageInfo, base string) string {
		return p.PreviousCursorURLWithKeys(base, "ending_before", "per_page")
	}
	for _, tc := range []struct {
		cursorURL  func(*PageInfo, string) string
		config     *Config
		name, base string
		expected   string // %s stands for the previous cursor
		set        bool
	}{
		{
			(*PageInfo).PreviousCursorURL, &withKey, "drops the other cursors, the page and the offset",
			"/items?cursor=old&page=2&offset=5&starting_after=x&filter=a", "/items?before=%s&filter=a&limit=20", true,
		},
		{(*PageInfo).PreviousCursorURL, &withKey, "without a previous cursor", "/items", "", false},
		{(*PageInfo).PreviousCursorURL, &withoutKey, "key not configured", "/items", "", true},
		{(*PageInfo).PreviousCursorURL, nil, "no config", "/items", "", true},
		{withKeys, nil, "with keys", "/items?cursor=old", "/items?ending_before=%s&per_page=20", true},
		{withKeys, nil, "with keys, without a previous cursor", "/items", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &PageInfo{Limit: 20, config: tc.config}
			expected := tc.expected
			if tc.set {
				require.NoError(t, p.SetPreviousCursor(map[string]any{"id": float64(7)}))
				require.NotEmpty(t, p.PreviousCursor)
				if expected != "" {
					expected = fmt.Sprintf(expected, p.PreviousCursor)
				}
			}
			require.Equal(t, expected, tc.cursorURL(p, tc.base))
		})
	}
}

// Test_SetPreviousCursorErrors covers the values SetPreviousCursor cannot turn
// into a cursor: it returns ErrCursorEncode and leaves PreviousCursor unset.
func Test_SetPreviousCursorErrors(t *testing.T) {
	t.Parallel()
	errMarshal := errors.New("marshal failed")
	p := &PageInfo{jsonMarshal: func(any) ([]byte, error) { return nil, errMarshal }}
	err := p.SetPreviousCursor(map[string]any{"id": float64(1)})
	require.ErrorIs(t, err, ErrCursorEncode)
	require.ErrorIs(t, err, errMarshal)
	require.Empty(t, p.PreviousCursor)

	p = &PageInfo{}
	require.ErrorIs(t, p.SetPreviousCursor(map[string]any{"id": strings.Repeat("a", maxCursorLen)}), ErrCursorEncode)
	require.Empty(t, p.PreviousCursor)
}

// Test_NewChecksConfigDefault runs serially because it changes ConfigDefault,
// which New reads when it gets no config: a secret or key set there is checked
// as one passed to New is.
// conventions:ignore parallel: changes the package-global ConfigDefault
func Test_NewChecksConfigDefault(t *testing.T) {
	saved := ConfigDefault
	t.Cleanup(func() { ConfigDefault = saved })
	for _, secret := range [][]byte{[]byte(""), make([]byte, 31)} {
		ConfigDefault.CursorSecret = secret
		require.Panics(t, func() { New() })
	}
	ConfigDefault.CursorSecret = nil
	ConfigDefault.PreviousCursorKey = ConfigDefault.CursorKey
	require.Panics(t, func() { New() })
}

// Test_ConfigDefaultPanics covers the configs New refuses: a PreviousCursorKey
// the middleware already reads another query value from.
func Test_ConfigDefaultPanics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"PreviousCursorKey is CursorKey", Config{PreviousCursorKey: "cursor"}},
		{"PreviousCursorKey is CursorParam", Config{PreviousCursorKey: "after", CursorParam: "after"}},
		{"PreviousCursorKey is PageKey", Config{PreviousCursorKey: "page"}},
		{"PreviousCursorKey is LimitKey", Config{PreviousCursorKey: "limit"}},
		{"PreviousCursorKey is OffsetKey", Config{PreviousCursorKey: "offset"}},
		{"PreviousCursorKey is SortKey", Config{PreviousCursorKey: "sort", SortKey: "sort"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Panics(t, func() { New(tc.cfg) })
		})
	}
}

// Test_PaginateStrictRejects covers the requests Strict answers with 400 Bad
// Request, where the middleware would otherwise use the defaults.
func Test_PaginateStrictRejects(t *testing.T) {
	t.Parallel()
	strict := Config{Strict: true, SortKey: "sort", AllowedSorts: []string{"id", "name"}}
	for _, tc := range []struct {
		target, want string
		cfg          Config
	}{
		{"/?page=abc", "invalid page", strict},
		{"/?page=0", "invalid page", strict},
		{"/?page=-1", "invalid page", strict},
		{"/?page=1.5", "invalid page", strict},
		{"/?page=99999999999999999999", "invalid page", strict},
		{"/?limit=0", "invalid limit", strict},
		{"/?limit=101", "invalid limit", strict},
		{"/?limit=x", "invalid limit", strict},
		{"/?offset=-1", "invalid offset", strict},
		{"/?offset=y", "invalid offset", strict},
		{"/?sort=email", "invalid sort", strict},
		{"/?sort=-", "invalid sort", strict},
		{"/?sort=name,email", "invalid sort", strict},
		{"/?sort=id", "invalid sort", Config{Strict: true, SortKey: "sort"}},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, paginateTestApp(tc.cfg), tc.target, fiber.StatusBadRequest, tc.want)
		})
	}
}

// Test_PaginateStrictAccepts covers the requests Strict lets through: empty
// values count as absent, a repeated sort field is merged, and a cursor
// request ignores the page.
func Test_PaginateStrictAccepts(t *testing.T) {
	t.Parallel()
	strict := Config{Strict: true, SortKey: "sort", AllowedSorts: []string{"id", "name"}}
	idAsc := []SortField{{Field: "id", Order: ASC}}
	for _, tc := range []struct {
		target string
		want   PageInfo
	}{
		{"/?page=&limit=&offset=", PageInfo{Page: 1, Limit: 10, Sort: idAsc}},
		{"/?page=2&limit=100&offset=5", PageInfo{Page: 2, Limit: 100, Offset: 5, Sort: idAsc}},
		{"/?sort=name,-name", PageInfo{Page: 1, Limit: 10, Sort: []SortField{{Field: "name", Order: ASC}}}},
		{"/?cursor=" + cursorFor(1) + "&page=abc", PageInfo{Cursor: cursorFor(1), Limit: 10, Sort: idAsc}},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, paginateTestApp(strict), tc.target, fiber.StatusOK)
			var got PageInfo
			require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, resp), &got))
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_ParseSortQuery covers the sort fields a query gives and whether each of
// its elements names an allowed field, which Strict requires.
func Test_ParseSortQuery(t *testing.T) {
	t.Parallel()
	all := []string{"id", "name", "date"}
	idAsc := []SortField{{Field: "id", Order: ASC}}
	nameAsc := []SortField{{Field: "name", Order: ASC}}
	tests := []struct {
		name         string
		query        string
		defaultSort  string
		allowedSorts []string
		expected     []SortField
		valid        bool
	}{
		{"Empty query", "", "id", all, idAsc, true},
		{"Single allowed field", "name", "id", all, nameAsc, true},
		{
			"Multiple fields with mixed order", "name,-date,id", "id", all,
			[]SortField{{Field: "name", Order: ASC}, {Field: "date", Order: DESC}, {Field: "id", Order: ASC}},
			true,
		},
		{"Disallowed field", "email,name", "id", all, nameAsc, false},
		{"All disallowed fields", "email,phone", "id", all, idAsc, false},
		{"Nil AllowedSorts falls back to default sort", "email,-phone", "id", nil, idAsc, false},
		{"Empty AllowedSorts falls back to default sort", "email,-phone", "id", []string{}, idAsc, false},
		{"Bare dash is skipped", "-", "id", nil, idAsc, false},
		{"Dash in comma list is skipped", "name,-,email", "id", nil, idAsc, false},
		{"Bare dash beside an allowed field", "name,-", "id", all, nameAsc, false},
		{"Empty elements are no fields", " , ,", "id", nil, idAsc, true},
		{"Repeated field counts once", "name,name,-name", "id", all, nameAsc, true},
		{
			"First direction of a repeated field wins", "-name,name", "id", all,
			[]SortField{{Field: "name", Order: DESC}},
			true,
		},
		{
			"Repeated field keeps its first place", "name,date,name", "id", all,
			[]SortField{{Field: "name", Order: ASC}, {Field: "date", Order: ASC}},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result, valid := parseSortQuery(tt.query, tt.allowedSorts, tt.defaultSort)
			require.Equal(t, tt.expected, result)
			require.Equal(t, tt.valid, valid)
		})
	}
}

func Test_Paginate_EmptySortKey_IgnoresQuery(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{AllowedSorts: []string{"name", "id"}, DefaultSort: "id"}))
	app.Get("/", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return c.SendString("missing")
		}
		return c.SendString(strconv.Itoa(len(info.Sort)) + " " + info.Sort[0].Field + " " + string(info.Sort[0].Order))
	})

	for _, target := range []string{"/", "/?=-name"} {
		resp := apptest.Do(t, app, target)
		body := apptest.Body(t, resp)
		require.Equal(t, "1 id asc", body, "GET %s must use the default sort", target)
	}
}

// --- Benchmarks ---

// benchApp returns an app that runs New(cfg...) in front of GET /, which
// answers with the PageInfo as JSON.
func benchApp(cfg ...Config) *fiber.App {
	app := fiber.New()
	app.Use(New(cfg...))
	app.Get("/", func(c fiber.Ctx) error {
		pageInfo, _ := FromContext(c)
		return c.JSON(pageInfo)
	})
	return app
}

func Benchmark_PaginateMiddleware(b *testing.B) {
	app := benchApp()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/?page=2&limit=20&sort=name,-date", http.NoBody)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 0})
		if err != nil {
			b.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck // close error not relevant in tests
	}
}

func Benchmark_PaginateMiddlewareWithCustomConfig(b *testing.B) {
	app := benchApp(Config{
		PageKey:      "p",
		LimitKey:     "l",
		SortKey:      "s",
		DefaultPage:  1,
		DefaultLimit: 30,
		DefaultSort:  "id",
		AllowedSorts: []string{"id", "name", "date"},
	})

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/?p=3&l=25&s=name,-id", http.NoBody)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 0})
		if err != nil {
			b.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck // close error not relevant in tests
	}
}

func Benchmark_PaginateCursorMiddleware(b *testing.B) {
	app := benchApp(Config{SortKey: "sort", DefaultSort: "id", AllowedSorts: []string{"id", "name", "date"}})

	cursorJSON := `{"id":42,"created_at":"2026-01-01T00:00:00Z"}`
	cursor := base64.RawURLEncoding.EncodeToString([]byte(cursorJSON))

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/?cursor="+cursor+"&limit=20&sort=name,-id", http.NoBody)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 0})
		if err != nil {
			b.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck // close error not relevant in tests
	}
}

// Test_PageInfo_KeptPastTheRequest reads a PageInfo after the next request wrote over the memory of its query.
func Test_PageInfo_KeptPastTheRequest(t *testing.T) {
	t.Parallel()
	var pages []*PageInfo
	app := fiber.New()
	app.Get("/", New(Config{SortKey: "sort", AllowedSorts: []string{"name", "date"}}), func(c fiber.Ctx) error {
		page, _ := FromContext(c)
		pages = append(pages, page)
		return nil
	})
	cursors := []string{base64.RawURLEncoding.EncodeToString([]byte(`{"id":1}`)), base64.RawURLEncoding.EncodeToString([]byte(`{"id":2}`))}
	fctx := new(fasthttp.RequestCtx)
	for i, sort := range []string{"name", "date"} {
		fctx.ResetUserValues()
		fctx.Request.Reset()
		fctx.Request.SetRequestURI("/?sort=" + sort + "&cursor=" + cursors[i])
		app.Handler()(fctx)
	}
	require.Len(t, pages, 2)
	require.Equal(t, cursors[0], pages[0].Cursor)
	require.Equal(t, []SortField{{Field: "name", Order: ASC}}, pages[0].Sort)
}

// A handler timeout.New gave up on still owns the response, also when a middleware in between answers its error.
func Test_Paginate_LeavesTimedOutResponse(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{LinkHeader: true}), func(c fiber.Ctx) error {
		_ = c.Next() //nolint:errcheck // the point of the test: the error does not reach the middleware in front
		return nil
	})
	ctxCh, release := make(chan fiber.Ctx, 1), make(chan struct{})
	defer close(release)
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		pageInfo, ok := FromContext(c)
		if ok {
			pageInfo.SetTotal(100)
		}
		err := c.SendString("partial")
		ctxCh <- c
		<-release
		return err
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	require.Empty(t, (<-ctxCh).GetRespHeader(fiber.HeaderLink), "the timed-out handler still owns the response")
}
