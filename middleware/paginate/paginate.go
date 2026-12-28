package paginate

import (
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
)

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

const (
	pageInfoKey contextKey = iota
)

// DefaultMaxLimit is the default maximum limit allowed.
const DefaultMaxLimit = 100

// maxCursorLen is the maximum allowed cursor string length.
const maxCursorLen = 2048

// New creates a new pagination middleware handler.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)

	return handlerinfo.Describe(func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		appCfg := c.App().Config()

		limit, ok := queryInt(c, cfg.LimitKey, cfg.DefaultLimit)
		if cfg.Strict && (!ok || limit < 1 || limit > cfg.MaxLimit) {
			return fiber.NewError(fiber.StatusBadRequest, "invalid limit")
		}
		if limit < 1 {
			limit = cfg.DefaultLimit
		}
		limit = min(limit, cfg.MaxLimit)

		// Without a SortKey the query is not consulted: c.Query("") would read a nameless parameter.
		sortQuery := ""
		if cfg.SortKey != "" {
			sortQuery = strings.Clone(c.Query(cfg.SortKey))
		}
		sorts, ok := parseSortQuery(sortQuery, cfg.AllowedSorts, cfg.DefaultSort)
		if cfg.Strict && !ok {
			return fiber.NewError(fiber.StatusBadRequest, "invalid sort")
		}

		cursorRaw := c.Query(cfg.CursorKey)
		if cursorRaw == "" && cfg.CursorParam != "" {
			cursorRaw = c.Query(cfg.CursorParam)
		}
		direction := cursorNext
		if cfg.PreviousCursorKey != "" {
			if previous := c.Query(cfg.PreviousCursorKey); previous != "" {
				// Which way to page would be a guess.
				if cursorRaw != "" {
					return fiber.NewError(fiber.StatusBadRequest, "conflicting cursors")
				}
				cursorRaw, direction = previous, cursorPrevious
			}
		}

		if cursorRaw != "" {
			if len(cursorRaw) > maxCursorLen {
				return fiber.NewError(fiber.StatusBadRequest, "cursor too long")
			}

			obj, err := decodeCursor(cursorRaw, appCfg.JSONDecoder, cfg.CursorSecret, direction)
			if err != nil {
				return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
			}

			pageInfo := &PageInfo{
				Limit:         limit,
				Sort:          sorts,
				Cursor:        strings.Clone(cursorRaw),
				Backward:      direction == cursorPrevious,
				cursorData:    obj,
				config:        &cfg,
				jsonMarshal:   appCfg.JSONEncoder,
				jsonUnmarshal: appCfg.JSONDecoder,
			}
			return run(c, &cfg, pageInfo)
		}

		page, ok := queryInt(c, cfg.PageKey, cfg.DefaultPage)
		if cfg.Strict && (!ok || page < 1) {
			return fiber.NewError(fiber.StatusBadRequest, "invalid page")
		}
		offset, ok := queryInt(c, cfg.OffsetKey, 0)
		if cfg.Strict && (!ok || offset < 0) {
			return fiber.NewError(fiber.StatusBadRequest, "invalid offset")
		}

		pageInfo := NewPageInfo(max(page, 1), limit, max(offset, 0), sorts)
		pageInfo.config = &cfg
		pageInfo.jsonMarshal = appCfg.JSONEncoder
		pageInfo.jsonUnmarshal = appCfg.JSONDecoder
		return run(c, &cfg, pageInfo)
	}, &handlerinfo.Info{Parameters: cfg.parameters(), Links: cfg.LinkHeader})
}

// run stores pageInfo on the request, calls the rest of the chain and, with
// LinkHeader, adds the links of the page to a successful response.
func run(c fiber.Ctx, cfg *Config, pageInfo *PageInfo) error {
	fiber.StoreInContext(c, pageInfoKey, pageInfo)
	if !cfg.LinkHeader {
		return c.Next()
	}
	run := wiretarget.TimeoutRunOf(c.RequestCtx())
	if err := c.Next(); err != nil {
		return err
	}
	// A handler timeout.New gave up on may still write the response; IsAbandoned orders the read.
	if run.GaveUp(c.IsAbandoned(), c.RequestCtx()) {
		return nil
	}
	if status := c.Response().StatusCode(); status < fiber.StatusOK || status >= fiber.StatusMultipleChoices {
		return nil
	}
	// A request that restarted routing ran the middleware again, and that run
	// stored the PageInfo the handler saw and writes its links.
	if current, ok := FromContext(c); ok && current == pageInfo {
		pageInfo.SetLinkHeader(c)
	}
	return nil
}

// FromContext returns the PageInfo from the request context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
// Returns nil and false if no PageInfo is stored.
func FromContext(ctx any) (*PageInfo, bool) {
	return fiber.ValueFromContext[*PageInfo](ctx, pageInfoKey)
}

// queryInt returns the integer query parameter key, or def when it is absent
// or empty. It reports false, with def, when the value is not an integer that
// fits an int, where fiber.Query would quietly return def.
func queryInt(c fiber.Ctx, key string, def int) (int, bool) {
	raw := c.RequestCtx().QueryArgs().Peek(key)
	if len(raw) == 0 {
		return def, true
	}
	n, err := utils.ParseNativeInt(raw)
	if err != nil {
		return def, false
	}
	return n, true
}

// parseSortQuery returns the sort fields the query names that AllowedSorts
// holds, or the default sort when it names none. It reports false when an
// element names no allowed field, which Strict refuses.
func parseSortQuery(query string, allowedSorts []string, defaultSort string) ([]SortField, bool) {
	if query == "" {
		return []SortField{{Field: defaultSort, Order: ASC}}, true
	}

	// One comma-separated element per sort field, and each allowed field
	// counts once, so both bound the result; counting is allocation-free,
	// unlike the []string that strings.Split materialized for the same number
	// on every request.
	sortFields := make([]SortField, 0, min(strings.Count(query, ",")+1, len(allowedSorts)))

	// SplitTrimSeq walks the elements of an HTTP list field (RFC 9110
	// Section 5.6.1) in place: already trimmed, empty elements skipped.
	valid := true
	for field := range utils.SplitTrimSeq(query, ',') {
		order := ASC
		if field[0] == '-' {
			order = DESC
			field = utils.TrimSpace(field[1:])
		}
		if field == "" || !slices.Contains(allowedSorts, field) {
			valid = false
			continue
		}
		// A field named again would sort by a key the first one already
		// ordered by, and repeating it makes the list as long as the URL.
		if !hasSortField(sortFields, field) {
			sortFields = append(sortFields, SortField{Field: field, Order: order})
		}
	}

	if len(sortFields) == 0 {
		return []SortField{{Field: defaultSort, Order: ASC}}, valid
	}

	return sortFields, valid
}

// hasSortField reports whether fields already sorts by field.
func hasSortField(fields []SortField, field string) bool {
	for _, f := range fields {
		if f.Field == field {
			return true
		}
	}
	return false
}
