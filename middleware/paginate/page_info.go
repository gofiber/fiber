package paginate

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	Cursor        string      `json:"cursor,omitempty"`
	NextCursor    string      `json:"next_cursor,omitempty"`
	Sort          []SortField `json:"sort"`
	Page          int         `json:"page"`
	Limit         int         `json:"limit"`
	Offset        int         `json:"offset"`
	HasMore       bool        `json:"has_more,omitempty"`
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
	return buildPaginationURL(baseURL, key, utils.FormatInt(int64(next)), limitKey, utils.FormatInt(int64(p.Limit)))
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
			return buildPaginationURL(baseURL, offsetKey, utils.FormatInt(int64(previous)), limitKey, limit)
		}
		// At zero, Start uses the page number. Select page 1 when the default
		// would otherwise skip the beginning.
		if p.config != nil && p.config.DefaultPage > 1 {
			return buildPaginationURL(baseURL, pageKey, "1", limitKey, limit, offsetKey)
		}
		return buildPaginationURL(baseURL, offsetKey, "0", limitKey, limit, pageKey)
	}
	if p.Page > 1 {
		return buildPaginationURL(baseURL, pageKey, utils.FormatInt(int64(p.Page-1)), limitKey, utils.FormatInt(int64(p.Limit)))
	}
	return ""
}

// PreviousPageURL returns the URL for the previous page using the configured query keys.
func (p *PageInfo) PreviousPageURL(baseURL string) string {
	if p.config != nil {
		return p.PreviousPageURLWithKeys(baseURL, p.config.PageKey, p.config.LimitKey)
	}
	return p.PreviousPageURLWithKeys(baseURL, "page", "limit")
}

// NextCursorURLWithKeys returns the URL for the next cursor page using custom query keys.
// Returns empty string if HasMore is false.
func (p *PageInfo) NextCursorURLWithKeys(baseURL, cursorKey, limitKey string) string {
	if !p.HasMore {
		return ""
	}
	return buildPaginationURL(baseURL, cursorKey, p.NextCursor, limitKey, utils.FormatInt(int64(p.Limit)))
}

// NextCursorURL returns the URL for the next cursor page.
// Returns empty string if HasMore is false.
func (p *PageInfo) NextCursorURL(baseURL string) string {
	return p.NextCursorURLWithKeys(baseURL, "cursor", "limit")
}

// buildPaginationURL sets the pagination parameters and preserves the rest of
// the query, except for keys explicitly removed by the caller.
func buildPaginationURL(baseURL, pageParam, pageValue, limitParam, limitValue string, remove ...string) string {
	// Only the query is rebuilt. The path and the fragment keep their escapes:
	// url.Parse would reject a stray '%' in them, and the link would then point
	// back at the current page.
	rest, fragment := baseURL, ""
	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest, fragment = rest[:i], rest[i:]
	}
	path, rawQuery, _ := strings.Cut(rest, "?")
	// Parse the query the way c.Query does: url.ParseQuery would drop a pair
	// holding a ';' or a stray '%', which Fiber reads literally.
	args := fasthttp.AcquireArgs()
	defer fasthttp.ReleaseArgs(args)
	args.Parse(rawQuery)
	q := url.Values{}
	for k, v := range args.All() {
		// No copy needed: args is released only after the result has been built.
		q.Add(utils.UnsafeString(k), utils.UnsafeString(v))
	}
	for _, key := range remove {
		q.Del(key)
	}
	q.Set(pageParam, pageValue)
	q.Set(limitParam, limitValue)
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

	data, err := base64.RawURLEncoding.DecodeString(p.Cursor)
	if err != nil {
		return nil
	}

	var values map[string]any
	unmarshal := p.jsonUnmarshal
	if unmarshal == nil {
		unmarshal = json.Unmarshal
	}
	if err := unmarshal(data, &values); err != nil {
		return nil
	}

	p.cursorData = values

	return values
}

// SetNextCursor encodes a key-value map into an opaque cursor token
// and sets both NextCursor and HasMore on the PageInfo.
func (p *PageInfo) SetNextCursor(values map[string]any) error {
	marshal := p.jsonMarshal
	if marshal == nil {
		marshal = json.Marshal
	}
	data, err := marshal(values)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCursorEncode, err)
	}

	encoded := base64.RawURLEncoding.EncodeToString(data)
	if len(encoded) > maxCursorLen {
		return fmt.Errorf("%w: cursor token exceeds maximum length (%d)", ErrCursorEncode, maxCursorLen)
	}

	p.NextCursor = encoded
	p.HasMore = true

	return nil
}
