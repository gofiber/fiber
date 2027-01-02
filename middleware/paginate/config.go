package paginate

import (
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
)

const defaultOffsetKey = "offset"

// Config defines the config for the pagination middleware.
type Config struct {
	// Next defines a function to skip this middleware when returned true.
	Next func(c fiber.Ctx) bool

	// LinkPrefix returns an absolute URL that the Link header and
	// PageInfo.RequestLinks put before the request's path and query, for
	// clients that do not resolve relative references: "https://api.example.com",
	// or "https://example.com/api" behind a proxy or an http.StripPrefix that
	// takes /api off the path, where "/api" alone will do as well. Return a URL
	// you trust, not one built from the request's Host header. A trailing slash
	// is ignored.
	//
	// Optional. Default: nil, which makes the targets references relative to
	// the request's URL (RFC 8288 Section 3.1).
	LinkPrefix func(c fiber.Ctx) string

	// PageKey is the query string key for page number.
	//
	// Optional. Default: "page"
	PageKey string

	// LimitKey is the query string key for limit.
	//
	// Optional. Default: "limit"
	LimitKey string

	// SortKey is the query string key for sort.
	//
	// Optional. Default: ""
	SortKey string

	// DefaultSort is the default sort field.
	//
	// Optional. Default: "id"
	DefaultSort string

	// CursorKey is the query string key for cursor-based pagination.
	//
	// Optional. Default: "cursor"
	CursorKey string

	// OffsetKey is the query string key for offset.
	//
	// Optional. Default: "offset"
	OffsetKey string

	// CursorParam is an optional alias for the cursor query key.
	//
	// Optional. Default: ""
	CursorParam string

	// PreviousCursorKey is the query string key for a cursor that pages
	// backward, such as "before": the page holds the items just before the
	// cursor's position, and PageInfo.Backward is set. SetPreviousCursor and
	// PreviousCursorURL make the cursor and the link a client sends it with.
	// It must differ from the other query keys, and a request that
	// carries both a forward and a backward cursor is answered 400.
	//
	// Optional. Default: "", which disables backward cursors.
	PreviousCursorKey string

	// CursorSecret signs the cursor tokens SetNextCursor and SetPreviousCursor
	// make with HMAC-SHA256, and the middleware answers 400 to a cursor whose
	// signature does not match, so a client can neither forge a cursor nor
	// change the values in one. The values stay readable: a signed cursor is
	// not encrypted. Nor is it bound to a user or a route: it is valid wherever
	// the same secret is used, so take the user's scope from the request. It
	// must hold at least 32 bytes from a secure random source; changing it
	// ends the cursors clients hold.
	//
	// Optional. Default: nil, which leaves cursors unsigned.
	CursorSecret []byte

	// AllowedSorts is the list of allowed sort fields.
	//
	// Optional. Default: nil
	AllowedSorts []string

	// DefaultPage is the default page number.
	//
	// Optional. Default: 1
	DefaultPage int

	// DefaultLimit is the default items per page.
	//
	// Optional. Default: 10
	DefaultLimit int

	// MaxLimit is the maximum items per page.
	//
	// Optional. Default: 100
	MaxLimit int

	// Strict answers 400 Bad Request, instead of using the defaults, for a
	// page, limit or offset that is not an integer, a page or limit below 1, a
	// limit above MaxLimit, a negative offset, and a sort element that names no
	// field of AllowedSorts. An empty value counts as absent.
	//
	// Optional. Default: false
	Strict bool

	// LinkHeader adds the links of the page to the response's Link header
	// (RFC 8288) after the handler returned without an error and with a 2xx
	// status, from the total or the next cursor the handler set. A handler that
	// sends the response itself, with c.End() for example, calls
	// PageInfo.SetLinkHeader before.
	//
	// Optional. Default: false
	LinkHeader bool
}

// ConfigDefault is the default config.
var ConfigDefault = Config{
	Next:         nil,
	PageKey:      "page",
	DefaultPage:  1,
	LimitKey:     "limit",
	DefaultLimit: 10,
	MaxLimit:     DefaultMaxLimit,
	DefaultSort:  "id",
	OffsetKey:    defaultOffsetKey,
	CursorKey:    "cursor",
}

func configDefault(config ...Config) Config {
	// ConfigDefault is exported and can be changed, so it goes through the
	// same checks as a config passed in.
	if len(config) < 1 {
		config = []Config{ConfigDefault}
	}

	cfg := config[0]

	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}
	if cfg.PageKey == "" {
		cfg.PageKey = ConfigDefault.PageKey
	}
	if cfg.DefaultLimit < 1 {
		cfg.DefaultLimit = ConfigDefault.DefaultLimit
	}
	if cfg.LimitKey == "" {
		cfg.LimitKey = ConfigDefault.LimitKey
	}
	if cfg.DefaultPage < 1 {
		cfg.DefaultPage = ConfigDefault.DefaultPage
	}
	if cfg.CursorKey == "" {
		cfg.CursorKey = ConfigDefault.CursorKey
	}
	if cfg.DefaultSort == "" {
		cfg.DefaultSort = ConfigDefault.DefaultSort
	}
	if cfg.OffsetKey == "" {
		cfg.OffsetKey = ConfigDefault.OffsetKey
	}
	if cfg.MaxLimit < 1 {
		cfg.MaxLimit = ConfigDefault.MaxLimit
	}
	if cfg.DefaultLimit > cfg.MaxLimit {
		cfg.DefaultLimit = cfg.MaxLimit
	}
	if len(cfg.AllowedSorts) > 0 && !slices.Contains(cfg.AllowedSorts, cfg.DefaultSort) {
		cfg.DefaultSort = cfg.AllowedSorts[0]
	}
	// Only nil leaves cursors unsigned: an empty secret is one that failed to
	// load, such as []byte(os.Getenv(name)) with the variable unset.
	if cfg.CursorSecret != nil && len(cfg.CursorSecret) < minCursorSecretLen {
		panic("paginate: CursorSecret must hold at least 32 bytes")
	}
	// The config keeps its own copy, which the caller cannot change later.
	cfg.CursorSecret = slices.Clone(cfg.CursorSecret)
	if previous := cfg.PreviousCursorKey; previous != "" &&
		slices.Contains([]string{cfg.CursorKey, cfg.CursorParam, cfg.PageKey, cfg.LimitKey, cfg.OffsetKey, cfg.SortKey}, previous) {
		panic("paginate: PreviousCursorKey must differ from the other query keys")
	}

	return cfg
}

// parameters describes the query parameters the middleware reads, for the OpenAPI middleware. The schemas only have
// bounds with Strict, because otherwise the middleware replaces a value that is out of bounds instead of refusing it.
func (cfg *Config) parameters() []handlerinfo.Parameter {
	number := func(name, description string, value, least int) handlerinfo.Parameter {
		schema := map[string]any{"type": "integer", "default": value}
		if cfg.Strict {
			schema["minimum"] = least
		}
		return handlerinfo.Parameter{Name: name, Description: description, Schema: schema}
	}
	text := func(name, description string) handlerinfo.Parameter {
		return handlerinfo.Parameter{Name: name, Description: description, Schema: map[string]any{"type": "string"}}
	}
	limit := number(cfg.LimitKey, "The number of items per page, up to "+strconv.Itoa(cfg.MaxLimit), cfg.DefaultLimit, 1)
	if cfg.Strict {
		limit.Schema["maximum"] = cfg.MaxLimit
	}
	parameters := []handlerinfo.Parameter{
		number(cfg.PageKey, "The number of the page to return", cfg.DefaultPage, 1),
		limit,
		number(cfg.OffsetKey, "The number of items to skip. If it is above 0, "+cfg.PageKey+" is ignored.", 0, 0),
		text(cfg.CursorKey, "The cursor of the page to return, from an earlier response. If it is set, "+cfg.PageKey+" and "+cfg.OffsetKey+" are ignored."),
	}
	if cfg.CursorParam != "" && cfg.CursorParam != cfg.CursorKey {
		parameters = append(parameters, text(cfg.CursorParam, "Another name for "+cfg.CursorKey))
	}
	if cfg.PreviousCursorKey != "" {
		parameters = append(parameters, text(cfg.PreviousCursorKey, "A cursor from an earlier response, to return the page before it. It cannot be combined with "+cfg.CursorKey+"."))
	}
	if cfg.SortKey != "" && len(cfg.AllowedSorts) > 0 {
		order := text(cfg.SortKey, "The fields to sort by, separated by commas, with a - in front of a field for descending order. Allowed: "+strings.Join(cfg.AllowedSorts, ", "))
		order.Schema["default"] = cfg.DefaultSort
		parameters = append(parameters, order)
	}
	return parameters
}
