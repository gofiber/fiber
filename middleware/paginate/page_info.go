package paginate

import (
	"errors"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// ErrCursorEncode is returned when cursor values cannot be encoded.
var ErrCursorEncode = errors.New("paginate: failed to encode cursor values")

// SortOrder represents sort order.
type SortOrder string

const (
	ASC  SortOrder = "asc"
	DESC SortOrder = "desc"
)

// SortField represents a sort field with direction.
type SortField struct {
	Field string    `json:"field"`
	Order SortOrder `json:"order"`
}

// SortOrderFromString returns a SortOrder from a string (case-insensitive).
func SortOrderFromString(s string) SortOrder {
	if utils.EqualFold(s, "desc") {
		return DESC
	}
	return ASC
}

// PageInfo contains pagination information.
type PageInfo struct {
	cursorData    map[string]any
	jsonMarshal   utils.JSONMarshal
	jsonUnmarshal utils.JSONUnmarshal
	config        *Config
	// Total is the number of items in all pages, set by SetTotal. It is nil
	// while unknown, so a known total of zero is still written to the JSON.
	Total      *int   `json:"total,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"`
	// PreviousCursor is the cursor of the previous page, set by
	// SetPreviousCursor.
	PreviousCursor string      `json:"previous_cursor,omitempty"`
	Sort           []SortField `json:"sort"`
	Page           int         `json:"page"`
	Limit          int         `json:"limit"`
	Offset         int         `json:"offset"`
	HasMore        bool        `json:"has_more,omitempty"`
	// Backward is set when Cursor came through Config.PreviousCursorKey: the
	// page holds the items just before the cursor's position.
	Backward bool `json:"backward,omitempty"`
	// linked is set once SetLinkHeader wrote the links of this page.
	linked bool
}

// NewPageInfo creates a new PageInfo.
func NewPageInfo(page, limit, offset int, sort []SortField) *PageInfo {
	return &PageInfo{
		Page:   page,
		Limit:  limit,
		Offset: offset,
		Sort:   sort,
	}
}

// Start returns the start index based on page/limit or offset.
func (p *PageInfo) Start() int {
	if p.Offset > 0 {
		return p.Offset
	}
	if p.Page < 1 || p.Limit < 1 {
		return 0
	}

	const maxInt = int(^uint(0) >> 1)
	if p.Page-1 > maxInt/p.Limit {
		return maxInt
	}

	return (p.Page - 1) * p.Limit
}

// SetTotal records the number of items in all pages, which decides whether a
// next page exists and makes the last one known. A negative total counts as
// zero.
func (p *PageInfo) SetTotal(total int) {
	total = max(total, 0)
	p.Total = &total
}

// TotalPages returns the number of pages the total fills at the page's limit,
// at least 1, or 0 while the total is unknown or the limit is below 1.
func (p *PageInfo) TotalPages() int {
	if p.Total == nil || p.Limit < 1 {
		return 0
	}
	// Written so that a total near math.MaxInt cannot overflow.
	return max(*p.Total/p.Limit+min(*p.Total%p.Limit, 1), 1)
}

// SortBy adds a sort field. Chainable.
func (p *PageInfo) SortBy(field string, order SortOrder) *PageInfo {
	p.Sort = append(p.Sort, SortField{Field: field, Order: order})
	return p
}

// NextPageURLWithKeys returns the URL for the next page using custom query keys.
// A positive offset advances by Limit using the middleware's OffsetKey.
func (p *PageInfo) NextPageURLWithKeys(baseURL, pageKey, limitKey string) string {
	key, next := pageKey, p.Page
	if p.Offset > 0 {
		key = defaultOffsetKey
		if p.config != nil {
			key = p.config.OffsetKey
		}
		next = p.Offset + min(max(p.Limit, 0), math.MaxInt-p.Offset)
	} else if next < math.MaxInt {
		next++
	}
	limit := utils.FormatInt(int64(p.Limit))
	return buildPaginationURL(baseURL, nil, key, utils.FormatInt(int64(next)), limitKey, limit)
}

// NextPageURL returns the URL for the next page using the configured query keys.
func (p *PageInfo) NextPageURL(baseURL string) string {
	if p.config != nil {
		return p.NextPageURLWithKeys(baseURL, p.config.PageKey, p.config.LimitKey)
	}
	return p.NextPageURLWithKeys(baseURL, "page", "limit")
}

// PreviousPageURLWithKeys returns the URL for the previous page using custom query keys.
// A positive offset decreases by Limit, down to zero. In page mode, page 1 has no previous URL.
func (p *PageInfo) PreviousPageURLWithKeys(baseURL, pageKey, limitKey string) string {
	if p.Offset > 0 {
		limit := utils.FormatInt(int64(p.Limit))
		offsetKey := defaultOffsetKey
		if p.config != nil {
			offsetKey = p.config.OffsetKey
		}
		previous := max(p.Offset-max(p.Limit, 0), 0)
		if previous > 0 {
			return buildPaginationURL(baseURL, nil, offsetKey, utils.FormatInt(int64(previous)), limitKey, limit)
		}
		return p.firstOffsetURL(baseURL, pageKey, limitKey, offsetKey)
	}
	if p.Page > 1 {
		previous := utils.FormatInt(int64(p.Page - 1))
		return buildPaginationURL(baseURL, nil, pageKey, previous, limitKey, utils.FormatInt(int64(p.Limit)))
	}
	return ""
}

// firstOffsetURL returns the URL of the first page for a page in offset mode.
// At offset zero, Start uses the page number, so the URL selects page 1 when
// the default page would otherwise skip the beginning, and offset 0 otherwise.
func (p *PageInfo) firstOffsetURL(baseURL, pageKey, limitKey, offsetKey string) string {
	limit := utils.FormatInt(int64(p.Limit))
	if p.config != nil && p.config.DefaultPage > 1 {
		return buildPaginationURL(baseURL, []string{offsetKey}, pageKey, "1", limitKey, limit)
	}
	return buildPaginationURL(baseURL, []string{pageKey}, offsetKey, "0", limitKey, limit)
}

// PreviousPageURL returns the URL for the previous page using the configured query keys.
func (p *PageInfo) PreviousPageURL(baseURL string) string {
	if p.config != nil {
		return p.PreviousPageURLWithKeys(baseURL, p.config.PageKey, p.config.LimitKey)
	}
	return p.PreviousPageURLWithKeys(baseURL, "page", "limit")
}

// NextCursorURLWithKeys returns the URL for the next cursor page using custom query keys.
// Returns empty string if HasMore is false. The link drops the other cursor
// keys and the page and offset keys, which a cursor request ignores: an old
// cursor left under another key the middleware reads would bring the client
// back to the same page.
func (p *PageInfo) NextCursorURLWithKeys(baseURL, cursorKey, limitKey string) string {
	if !p.HasMore {
		return ""
	}
	limit := utils.FormatInt(int64(p.Limit))
	return buildPaginationURL(baseURL, p.cursorStaleKeys(), cursorKey, p.NextCursor, limitKey, limit)
}

// NextCursorURL returns the URL for the next cursor page using the configured query keys.
// Returns empty string if HasMore is false.
func (p *PageInfo) NextCursorURL(baseURL string) string {
	if p.config != nil {
		return p.NextCursorURLWithKeys(baseURL, p.config.CursorKey, p.config.LimitKey)
	}
	return p.NextCursorURLWithKeys(baseURL, "cursor", "limit")
}

// PreviousCursorURLWithKeys returns the URL for the previous cursor page using
// custom query keys. Returns empty string if PreviousCursor is empty. Like
// NextCursorURLWithKeys, the link drops the other cursor keys and the page and
// offset keys.
func (p *PageInfo) PreviousCursorURLWithKeys(baseURL, cursorKey, limitKey string) string {
	if p.PreviousCursor == "" {
		return ""
	}
	limit := utils.FormatInt(int64(p.Limit))
	return buildPaginationURL(baseURL, p.cursorStaleKeys(), cursorKey, p.PreviousCursor, limitKey, limit)
}

// PreviousCursorURL returns the URL for the previous cursor page using the
// configured PreviousCursorKey and LimitKey. Returns empty string if
// PreviousCursor is empty or no PreviousCursorKey is configured, as the
// middleware would not read the cursor of such a link.
func (p *PageInfo) PreviousCursorURL(baseURL string) string {
	if p.config == nil || p.config.PreviousCursorKey == "" {
		return ""
	}
	return p.PreviousCursorURLWithKeys(baseURL, p.config.PreviousCursorKey, p.config.LimitKey)
}

// cursorStaleKeys returns the query keys a cursor link removes: those the
// middleware reads a cursor from, and the page and offset keys. Without a
// config they are the default keys.
func (p *PageInfo) cursorStaleKeys() []string {
	if p.config == nil {
		return []string{ConfigDefault.CursorKey, ConfigDefault.PageKey, defaultOffsetKey}
	}
	keys := []string{p.config.CursorKey, p.config.PageKey, p.config.OffsetKey}
	if p.config.CursorParam != "" {
		keys = append(keys, p.config.CursorParam)
	}
	if p.config.PreviousCursorKey != "" {
		keys = append(keys, p.config.PreviousCursorKey)
	}
	return keys
}

// buildPaginationURL returns baseURL with the query keys in remove deleted and
// each key and value pair of kv set, and the rest of the query kept.
func buildPaginationURL(baseURL string, remove []string, kv ...string) string {
	// Only the query is rebuilt. The path and the fragment keep their escapes:
	// url.Parse would reject a stray '%' in them, and the link would then point
	// back at the current page.
	rest, fragment := baseURL, ""
	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest, fragment = rest[:i], rest[i:]
	}
	path, rawQuery, _ := strings.Cut(rest, "?")
	q := parseQuery(rawQuery)
	for _, key := range remove {
		q.Del(key)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	return escapeURIBytes(path) + "?" + encodeQueryValues(q) + escapeURIBytes(fragment)
}

// escapeURIBytes percent-encodes the bytes a URI may not hold (controls, space,
// DEL, non-ASCII, '"', '<', '>') and '\', which a browser reads as '/'.
func escapeURIBytes(s string) string {
	const upperHex = "0123456789ABCDEF"
	var buf []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c > ' ' && c < 0x7f && c != '"' && c != '<' && c != '>' && c != '\\' {
			if buf != nil {
				buf = append(buf, c)
			}
			continue
		}
		if buf == nil {
			buf = append(make([]byte, 0, len(s)+8), s[:i]...)
		}
		buf = append(buf, '%', upperHex[c>>4], upperHex[c&0x0F])
	}
	if buf == nil {
		return s
	}
	return string(buf)
}

// parseQuery reads raw the way fasthttp reads the query of a request, which is
// where the middleware and the handler take the parameters from: pairs split
// on '&' alone, '+' is a space, and a '%' that starts no escape stays as it is.
// url.ParseQuery drops a pair holding ';' or such a '%', so a link built from
// it lost a filter the request carried.
func parseQuery(raw string) url.Values {
	q := url.Values{}
	if raw == "" {
		return q
	}
	args := fasthttp.AcquireArgs()
	args.Parse(raw)
	for k, v := range args.All() {
		key := string(k)
		q[key] = append(q[key], string(v))
	}
	fasthttp.ReleaseArgs(args)
	return q
}

// encodeQueryValues renders q exactly like url.Values.Encode — keys sorted,
// values in slice order — but escapes with utils.AppendQueryEscape into a
// single buffer instead of allocating an intermediate string per key and
// value the way the stdlib does.
func encodeQueryValues(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var buf []byte
	for _, k := range keys {
		for _, v := range q[k] {
			if len(buf) > 0 {
				buf = append(buf, '&')
			}
			buf = utils.AppendQueryEscape(buf, k)
			buf = append(buf, '=')
			buf = utils.AppendQueryEscape(buf, v)
		}
	}
	return utils.UnsafeString(buf)
}

// CursorValues returns the decoded cursor key-value map.
// If the cursor was parsed by the middleware, the pre-parsed data is returned.
// Otherwise it decodes the opaque cursor string.
// Returns nil if cursor is empty or invalid.
func (p *PageInfo) CursorValues() map[string]any {
	if p.cursorData != nil {
		return p.cursorData
	}

	if p.Cursor == "" {
		return nil
	}

	if len(p.Cursor) > maxCursorLen {
		return nil
	}

	direction := cursorNext
	if p.Backward {
		direction = cursorPrevious
	}
	values, err := decodeCursor(p.Cursor, p.jsonUnmarshal, p.cursorSecret(), direction)
	if err != nil {
		return nil
	}

	p.cursorData = values

	return values
}

// SetNextCursor encodes a key-value map into an opaque cursor token
// and sets both NextCursor and HasMore on the PageInfo.
func (p *PageInfo) SetNextCursor(values map[string]any) error {
	encoded, err := encodeCursor(values, p.jsonMarshal, p.cursorSecret(), cursorNext)
	if err != nil {
		return err
	}
	p.NextCursor = encoded
	p.HasMore = true
	return nil
}

// SetPreviousCursor encodes a key-value map into the opaque cursor token of
// the previous page and sets PreviousCursor on the PageInfo. A client sends
// it back with Config.PreviousCursorKey, which PreviousCursorURL builds the
// link with.
func (p *PageInfo) SetPreviousCursor(values map[string]any) error {
	encoded, err := encodeCursor(values, p.jsonMarshal, p.cursorSecret(), cursorPrevious)
	if err != nil {
		return err
	}
	p.PreviousCursor = encoded
	return nil
}

// cursorSecret returns the secret the middleware that made p signs cursors
// with, or nil.
func (p *PageInfo) cursorSecret() []byte {
	if p.config == nil {
		return nil
	}
	return p.config.CursorSecret
}
