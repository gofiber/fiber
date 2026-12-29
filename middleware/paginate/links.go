package paginate

import (
	"bytes"
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// Links holds the URLs of the pages around the current one, named after the
// link relation types a Link header (RFC 8288) carries them with: first and
// last (registered by RFC 8288), prev and next (registered by HTML). An empty
// URL means the page does not exist or is not known.
type Links struct {
	First string `json:"first,omitempty"`
	Prev  string `json:"prev,omitempty"`
	Next  string `json:"next,omitempty"`
	Last  string `json:"last,omitempty"`
}

// Links returns the URLs of the pages around this one, built from baseURL, the
// URL of the current page, with the configured query keys. First and Prev are
// left out on the first page; Next and Last on the last. Next needs the total
// (SetTotal) or HasMore, and Last needs the total, so that a client or crawler
// that follows next links stops. With a cursor, First is the URL without one
// and Last is never known. A baseURL that does not parse has no links.
func (p *PageInfo) Links(baseURL string) Links {
	if p.Limit < 1 {
		return Links{}
	}
	if _, err := url.Parse(baseURL); err != nil {
		return Links{}
	}
	cfg := p.keyConfig()
	if p.cursorMode() {
		return p.cursorLinks(baseURL, cfg)
	}
	limit := utils.FormatInt(int64(p.Limit))
	var links Links
	if p.Offset > 0 {
		links.First = p.firstOffsetURL(baseURL, cfg.PageKey, cfg.LimitKey, cfg.OffsetKey)
		links.Prev = p.PreviousPageURLWithKeys(baseURL, cfg.PageKey, cfg.LimitKey)
		if p.Total == nil {
			if p.HasMore {
				links.Next = p.NextPageURLWithKeys(baseURL, cfg.PageKey, cfg.LimitKey)
			}
			return links
		}
		// Total-Offset cannot overflow, where Offset+Limit could.
		if *p.Total-p.Offset > p.Limit {
			links.Next = p.NextPageURLWithKeys(baseURL, cfg.PageKey, cfg.LimitKey)
		}
		switch last := p.lastOffset(*p.Total); last {
		case p.Offset:
		case 0:
			links.Last = links.First
		default:
			lastOffset := utils.FormatInt(int64(last))
			links.Last = buildPaginationURL(baseURL, nil, cfg.OffsetKey, lastOffset, cfg.LimitKey, limit)
		}
		return links
	}

	if p.Page > 1 {
		links.First = buildPaginationURL(baseURL, nil, cfg.PageKey, "1", cfg.LimitKey, limit)
		links.Prev = p.PreviousPageURLWithKeys(baseURL, cfg.PageKey, cfg.LimitKey)
	}
	if p.Total == nil {
		if p.HasMore {
			links.Next = p.NextPageURLWithKeys(baseURL, cfg.PageKey, cfg.LimitKey)
		}
		return links
	}
	pages := p.TotalPages()
	if p.Page < pages {
		links.Next = p.NextPageURLWithKeys(baseURL, cfg.PageKey, cfg.LimitKey)
	}
	if p.Page != pages {
		links.Last = buildPaginationURL(baseURL, nil, cfg.PageKey, utils.FormatInt(int64(pages)), cfg.LimitKey, limit)
	}
	return links
}

// SetLinkHeader adds the links of this page, as RequestLinks builds them, to
// the response's Link header (RFC 8288), in the order first, prev, next and
// last, after the links the header already holds. It writes the links of a
// PageInfo once, so a handler that calls it does not repeat the ones
// Config.LinkHeader writes. Call it after SetTotal, SetNextCursor and
// SetPreviousCursor.
func (p *PageInfo) SetLinkHeader(c fiber.Ctx) {
	if p.linked {
		return
	}
	p.linked = true
	links := p.RequestLinks(c)
	rels := [...][2]string{{links.First, "first"}, {links.Prev, "prev"}, {links.Next, "next"}, {links.Last, "last"}}
	pairs := make([]string, 0, 2*len(rels))
	for _, link := range rels {
		if link[0] != "" {
			pairs = append(pairs, link[0], link[1])
		}
	}
	c.Links(pairs...)
}

// RequestLinks returns the links of this page for the request c, built from
// the path and query of its target. They are references relative to the
// request's URL, which RFC 8288 Section 3.1 has recipients resolve against
// it, so they lead to the path the request named on the same origin, whatever
// the request line held. Config.LinkPrefix puts an absolute URL before them.
func (p *PageInfo) RequestLinks(c fiber.Ctx) Links {
	baseURL := requestPath(c)
	if p.config != nil && p.config.LinkPrefix != nil {
		baseURL = utils.TrimRight(p.config.LinkPrefix(c), '/') + baseURL
	}
	return p.Links(baseURL)
}

// requestPath returns the path and query of the request's target, as the
// client sent it before any rewrite, as an absolute-path reference (RFC 3986
// Section 4.2), which names no scheme or host: an absolute-form target such
// as http://evil.example/items gives /items. A path that starts with two
// slashes would read as a host, so //evil.example/items is written
// /.//evil.example/items, which resolves to that path on this origin (RFC
// 3986 Section 5.2.4). A '%' that starts no escape, and a control byte, are
// percent-encoded, as url.Parse refuses them, and so are the characters
// []^`{|}, which a path may not hold (RFC 3986 Section 3.3).
func requestPath(c fiber.Ctx) string {
	target := c.Request().Header.RequestURI()
	if len(target) > 0 && target[0] != '/' {
		// An absolute-form target: what follows the authority, if anything.
		rest := target[:0]
		if i := bytes.Index(target, []byte("://")); i >= 0 {
			if j := bytes.IndexAny(target[i+3:], "/?"); j >= 0 {
				rest = target[i+3+j:]
			}
		}
		target = rest
	}
	path, query, _ := bytes.Cut(target, []byte{'?'})
	buf := make([]byte, 0, len(path)+len(query)+4)
	// target now starts with '/' or '?', or is empty.
	switch {
	case len(path) == 0:
		buf = append(buf, '/')
	case len(path) > 1 && path[1] == '/':
		buf = append(buf, '/', '.')
	}
	const upperHex = "0123456789ABCDEF"
	for i, b := range path {
		switch {
		case b == '%' && (i+2 >= len(path) || !isHex(path[i+1]) || !isHex(path[i+2])):
			buf = append(buf, "%25"...)
		case b < 0x20 || b == 0x7f || strings.IndexByte("[]^`{|}", b) >= 0:
			buf = append(buf, '%', upperHex[b>>4], upperHex[b&0x0f])
		default:
			buf = append(buf, b)
		}
	}
	if len(query) > 0 {
		buf = append(buf, '?')
		buf = append(buf, query...)
	}
	return string(buf)
}

// isHex reports whether b is a hexadecimal digit.
func isHex(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// keyConfig returns the config of the middleware that made p, whose query
// keys its links use, or the default config.
func (p *PageInfo) keyConfig() *Config {
	if p.config != nil {
		return p.config
	}
	return &ConfigDefault
}

// cursorMode reports whether p pages by cursor: the request carried a cursor,
// or the handler set the cursor of the next or the previous page.
func (p *PageInfo) cursorMode() bool {
	return p.Cursor != "" || p.NextCursor != "" || p.PreviousCursor != ""
}

// cursorLinks returns the links of a page in cursor mode.
func (p *PageInfo) cursorLinks(baseURL string, cfg *Config) Links {
	var links Links
	// Every page but the first links to it: one a cursor led to, and one at a
	// page or offset the request named before the handler set a cursor.
	if p.Cursor != "" || p.Page > 1 || p.Offset > 0 {
		limit := utils.FormatInt(int64(p.Limit))
		if cfg.DefaultPage > 1 {
			// Without a page, the request would start at the default one.
			links.First = buildPaginationURL(baseURL, p.cursorStaleKeys(), cfg.PageKey, "1", cfg.LimitKey, limit)
		} else {
			links.First = buildPaginationURL(baseURL, p.cursorStaleKeys(), cfg.LimitKey, limit)
		}
	}
	links.Prev = p.PreviousCursorURL(baseURL)
	// A next link with an empty cursor would lead back to the first page.
	if p.NextCursor != "" {
		links.Next = p.NextCursorURL(baseURL)
	}
	return links
}

// lastOffset returns the offset of the last page that following next links
// from this one reaches: the offset in [total-Limit, total-1] whose remainder
// by Limit is the current offset's, or 0 when that offset is negative, as the
// first page then holds every item. Limit is at least 1.
func (p *PageInfo) lastOffset(total int) int {
	l := p.Limit
	// Remainders instead of Offset-(total-Limit), which could overflow.
	r, t := p.Offset%l, (total-l)%l
	if t < 0 {
		t += l
	}
	d := (r - t) % l
	if d < 0 {
		d += l
	}
	return max(total-l+d, 0)
}
