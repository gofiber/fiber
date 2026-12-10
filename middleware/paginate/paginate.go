package paginate

import (
	"encoding/base64"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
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

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		appCfg := c.App().Config()

		limit := fiber.Query(c, cfg.LimitKey, cfg.DefaultLimit)
		if limit < 1 {
			limit = cfg.DefaultLimit
		}
		if limit > cfg.MaxLimit {
			limit = cfg.MaxLimit
		}

		// Without a SortKey the query is not consulted: c.Query("") would read a nameless parameter.
		sortQuery := ""
		if cfg.SortKey != "" {
			sortQuery = c.Query(cfg.SortKey)
		}
		sorts := parseSortQuery(sortQuery, cfg.AllowedSorts, cfg.DefaultSort)

		cursorRaw := c.Query(cfg.CursorKey)
		if cursorRaw == "" && cfg.CursorParam != "" {
			cursorRaw = c.Query(cfg.CursorParam)
		}

		if cursorRaw != "" {
			if len(cursorRaw) > maxCursorLen {
				return fiber.NewError(fiber.StatusBadRequest, "cursor too long")
			}

			data, err := base64.RawURLEncoding.DecodeString(cursorRaw)
			if err != nil {
				return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
			}
			var obj map[string]any
			if err := appCfg.JSONDecoder(data, &obj); err != nil {
				return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
			}

			pageInfo := &PageInfo{
				Limit:         limit,
				Sort:          sorts,
				Cursor:        cursorRaw,
				cursorData:    obj,
				config:        &cfg,
				jsonMarshal:   appCfg.JSONEncoder,
				jsonUnmarshal: appCfg.JSONDecoder,
			}
			return run(c, &cfg, pageInfo)
		}

		page := max(fiber.Query(c, cfg.PageKey, cfg.DefaultPage), 1)
		offset := max(fiber.Query(c, cfg.OffsetKey, 0), 0)

		pageInfo := NewPageInfo(page, limit, offset, sorts)
		pageInfo.config = &cfg
		pageInfo.jsonMarshal = appCfg.JSONEncoder
		pageInfo.jsonUnmarshal = appCfg.JSONDecoder
		return run(c, &cfg, pageInfo)
	}
}

// run stores pageInfo on the request, calls the rest of the chain and, with
// LinkHeader, adds the links of the page to a successful response.
func run(c fiber.Ctx, cfg *Config, pageInfo *PageInfo) error {
	fiber.StoreInContext(c, pageInfoKey, pageInfo)
	if !cfg.LinkHeader {
		return c.Next()
	}
	if err := c.Next(); err != nil {
		return err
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

func parseSortQuery(query string, allowedSorts []string, defaultSort string) []SortField {
	if query == "" || len(allowedSorts) == 0 {
		return []SortField{{Field: defaultSort, Order: ASC}}
	}

	// One comma-separated element per sort field, and each allowed field
	// counts once, so both bound the result; counting is allocation-free,
	// unlike the []string that strings.Split materialized for the same number
	// on every request.
	sortFields := make([]SortField, 0, min(strings.Count(query, ",")+1, len(allowedSorts)))

	// SplitTrimSeq walks the elements of an HTTP list field (RFC 9110
	// Section 5.6.1) in place: already trimmed, empty elements skipped.
	for field := range utils.SplitTrimSeq(query, ',') {
		order := ASC
		if field[0] == '-' {
			order = DESC
			field = utils.TrimSpace(field[1:])
			if field == "" {
				continue
			}
		}
		// A field named again would sort by a key the first one already
		// ordered by, and repeating it makes the list as long as the URL.
		if slices.Contains(allowedSorts, field) && !hasSortField(sortFields, field) {
			sortFields = append(sortFields, SortField{Field: field, Order: order})
		}
	}

	if len(sortFields) == 0 {
		return []SortField{{Field: defaultSort, Order: ASC}}
	}

	return sortFields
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
