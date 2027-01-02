// Package rulematch provides pattern compilation and capture substitution shared
// by redirect and rewrite rules. Callers choose the pattern syntax and own
// destination normalization.
package rulematch

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/gofiber/utils/v2"
)

// Captures holds the values of the numbered capture groups ($1, $2, ...) of
// one match.
type Captures struct {
	values []string
}

// CaptureTokens matches input and returns its numbered capture groups ($1, $2, ...),
// or nil when the pattern does not match. A match without capture groups returns
// non-nil Captures that leave the target unchanged.
// Captures are preserved verbatim unless unescaped is set. In that case, path
// segments are escaped before substitution because rewrite decodes the resulting
// path again. This prevents a literal "%2e%2e" capture from becoming "..".
// Empty values and trailing slashes are preserved in either mode.
//
// Adapted from https://github.com/labstack/echo/blob/master/middleware/rewrite.go.
func CaptureTokens(pattern *regexp.Regexp, input string, unescaped bool) *Captures { //nolint:revive // flag-parameter: unescaped is the app's UnescapePath setting
	groups := pattern.FindStringSubmatch(input)
	if groups == nil {
		return nil
	}
	values := groups[1:]
	if unescaped {
		for i, v := range values {
			values[i] = string(utils.AppendPathSegmentsEscape(nil, v))
		}
	}
	return &Captures{values: values}
}

// Replace returns target with each "$N" replaced by the Nth capture, left to
// right, without expanding a capture again. Of the numbers a "$" is followed
// by, the longest that names a capture wins: "$10" is the tenth capture when
// there are ten or more, else the first followed by "0". Other tokens, such as
// "$0" and "${1}", stay as they are.
func (c *Captures) Replace(target string) string {
	if len(c.values) == 0 || strings.IndexByte(target, '$') < 0 {
		return target
	}
	maxDigits := len(strconv.Itoa(len(c.values)))
	var b strings.Builder
	b.Grow(len(target))
	last := 0
	for i := 0; i < len(target); i++ {
		if target[i] != '$' {
			continue
		}
		digits := 0
		for digits < maxDigits && i+1+digits < len(target) && target[i+1+digits] >= '0' && target[i+1+digits] <= '9' {
			digits++
		}
		if digits == 0 || target[i+1] == '0' {
			continue
		}
		for ; digits > 0; digits-- {
			n, _ := strconv.Atoi(target[i+1 : i+1+digits]) //nolint:errcheck // only digits, at most as many as len(c.values) has
			if n <= len(c.values) {
				b.WriteString(target[last:i]) //nolint:errcheck // strings.Builder cannot fail
				b.WriteString(c.values[n-1])  //nolint:errcheck // strings.Builder cannot fail
				last = i + 1 + digits
				i = last - 1
				break
			}
		}
	}
	if last == 0 {
		return target
	}
	b.WriteString(target[last:]) //nolint:errcheck // strings.Builder cannot fail
	return b.String()
}

// DotSegments counts the "." and ".." segments of s as some reader may: "%2e" is a dot, "\", "%2f"
// and "%5c" are slashes, and "?" and "#" end a segment, not the count, so a capture cannot hide one. Nor can the
// parameters a servlet container drops from a segment before it resolves it: "..;x" is "..".
func DotSegments(s string) int {
	count := 0
	// dots in the current segment, -1 once it holds anything else
	dots := 0
	inParams := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' && i+2 < len(s) {
			switch hi, lo := s[i+1], s[i+2]|0x20; {
			case hi == '2' && lo == 'e':
				c, i = '.', i+2
			case hi == '2' && lo == 'f', hi == '5' && lo == 'c':
				c, i = '/', i+2
			case hi == '3' && lo == 'b':
				c, i = ';', i+2
			}
		}
		switch {
		case c == '/', c == '\\', c == '?', c == '#':
			if dots == 1 || dots == 2 {
				count++
			}
			dots, inParams = 0, false
		case inParams:
		case c == ';':
			inParams = true
		case c == '.' && dots >= 0:
			dots++
		default:
			dots = -1
		}
	}
	if dots == 1 || dots == 2 {
		count++
	}
	return count
}
