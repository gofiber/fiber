package idempotency

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
)

// legacyKeyHeader is the header earlier versions read the key from by default. The default KeyHeader,
// Idempotency-Key, falls back on it, so clients that still send it keep their idempotency.
const legacyKeyHeader = "X-Idempotency-Key"

// headerKey appends to dst the idempotency key the request carries in the header name, and reports whether
// it carries one: a missing or empty header carries none. A header that cannot be read as one key, because
// it is repeated, quoted but not an RFC 9651 String, or an empty String, is an error wrapping
// ErrInvalidIdempotencyKey. Passing such a request on would run a retry its client meant to be idempotent.
func headerKey(c fiber.Ctx, dst []byte, name string) (out []byte, found bool, err error) { //nolint:nonamedreturns // gocritic unnamedResult asks for names
	value, ok := headerlookup.Value(c, name)
	if !ok {
		// Value refuses a field named in the trailer section too, which the router drops before any handler.
		return dst, true, fmt.Errorf("%w: %s is repeated", ErrInvalidIdempotencyKey, name)
	}
	if value == "" {
		return dst, false, nil
	}
	out, ok = parseKey(dst, value)
	if !ok {
		return dst, true, fmt.Errorf("%w: %s is not a valid quoted string", ErrInvalidIdempotencyKey, name)
	}
	if len(out) == len(dst) {
		// Only a quoted value, "", carries an empty key. Such a key cannot tell one request from another, so
		// it is refused whatever KeyHeaderValidate would accept.
		return dst, true, fmt.Errorf("%w: %s is empty", ErrInvalidIdempotencyKey, name)
	}
	return out, true, nil
}

// parseKey appends to dst the key the header value v carries. A value that starts with a double quote,
// spaces aside, is an RFC 9651 Item that must be a String (draft-ietf-httpapi-idempotency-key-header-09
// Section 2.1): its content is the key, its parameters are checked and ignored, and false reports one that
// does not parse (RFC 9651 Section 4.2). Any other value is the key as it is, as earlier versions read it.
func parseKey(dst []byte, v string) ([]byte, bool) {
	s := utils.Trim(v, ' ')
	if s == "" || s[0] != '"' {
		return append(dst, v...), true
	}
	dst, rest, ok := appendString(dst, s)
	if !ok {
		return dst, false
	}
	rest, ok = skipParameters(rest)
	return dst, ok && rest == ""
}

// appendString appends the content of the String that starts s to dst, unescaped, and returns what
// follows it (RFC 9651 Section 4.2.5).
func appendString(dst []byte, s string) (out []byte, rest string, ok bool) { //nolint:nonamedreturns // gocritic unnamedResult asks for names
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\':
			i++
			if i == len(s) || (s[i] != '"' && s[i] != '\\') {
				return dst, "", false
			}
			dst = append(dst, s[i])
		case c == '"':
			return dst, s[i+1:], true
		case c < 0x20 || c > 0x7e:
			return dst, "", false
		default:
			dst = append(dst, c)
		}
	}
	return dst, "", false
}

// skipString returns what follows the String that starts s (RFC 9651 Section 4.2.5).
func skipString(s string) (string, bool) {
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\':
			i++
			if i == len(s) || (s[i] != '"' && s[i] != '\\') {
				return s, false
			}
		case c == '"':
			return s[i+1:], true
		case c < 0x20 || c > 0x7e:
			return s, false
		}
	}
	return s, false
}

// skipParameters returns what follows the Parameters that start s, checking each key and value
// (RFC 9651 Section 4.2.3.2).
func skipParameters(s string) (string, bool) {
	for s != "" && s[0] == ';' {
		var ok bool
		if s, ok = skipKey(utils.TrimLeft(s[1:], ' ')); !ok {
			return s, false
		}
		if s != "" && s[0] == '=' {
			if s, ok = skipBareItem(s[1:]); !ok {
				return s, false
			}
		}
	}
	return s, true
}

// skipKey returns what follows the parameter key that starts s (RFC 9651 Section 4.2.3.3).
func skipKey(s string) (string, bool) {
	if s == "" || (!isLowerAlpha(s[0]) && s[0] != '*') {
		return s, false
	}
	i := 1
	for i < len(s) && (isLowerAlpha(s[i]) || isDigit(s[i]) || strings.IndexByte("_-.*", s[i]) >= 0) {
		i++
	}
	return s[i:], true
}

// skipBareItem returns what follows the bare Item that starts s (RFC 9651 Section 4.2.3.1).
func skipBareItem(s string) (string, bool) {
	if s == "" {
		return s, false
	}
	switch c := s[0]; {
	case c == '-' || isDigit(c):
		rest, _, ok := skipNumber(s)
		return rest, ok
	case c == '"':
		return skipString(s)
	case isAlpha(c) || c == '*':
		return skipToken(s), true
	case c == ':':
		return skipByteSequence(s)
	case c == '?':
		if len(s) > 1 && (s[1] == '0' || s[1] == '1') {
			return s[2:], true
		}
		return s, false
	case c == '@':
		rest, decimal, ok := skipNumber(s[1:])
		return rest, ok && !decimal
	case c == '%':
		return skipDisplayString(s)
	default:
		return s, false
	}
}

// skipNumber returns what follows the Integer or Decimal that starts s, and whether it is a Decimal
// (RFC 9651 Section 4.2.4): at most 15 digits, or 12 before the point and 3 after it.
func skipNumber(s string) (rest string, decimal, ok bool) { //nolint:nonamedreturns // gocritic unnamedResult asks for names
	start := 0
	if s != "" && s[0] == '-' {
		start = 1
	}
	if start == len(s) || !isDigit(s[start]) {
		return s, false, false
	}
	i, dot := start, -1
	for ; i < len(s); i++ {
		if s[i] == '.' && dot < 0 {
			if i-start > 12 {
				return s, false, false
			}
			dot = i
			continue
		}
		if !isDigit(s[i]) {
			break
		}
		if n := i - start + 1; (dot < 0 && n > 15) || n > 16 {
			return s, false, false
		}
	}
	if dot < 0 {
		return s[i:], false, true
	}
	if fraction := i - dot - 1; fraction == 0 || fraction > 3 {
		return s, false, false
	}
	return s[i:], true, true
}

// skipToken returns what follows the Token that starts s, whose first character is ALPHA or "*"
// (RFC 9651 Section 4.2.6).
func skipToken(s string) string {
	i := 1
	for i < len(s) && (isTokenChar(s[i]) || s[i] == ':' || s[i] == '/') {
		i++
	}
	return s[i:]
}

// skipByteSequence returns what follows the Byte Sequence that starts s, whose content must decode as
// base64, its padding left out or not (RFC 9651 Section 4.2.7).
func skipByteSequence(s string) (string, bool) {
	end := strings.IndexByte(s[1:], ':')
	if end < 0 {
		return s, false
	}
	content := s[1 : 1+end]
	n, pad := len(content), 0
	for pad < n && content[n-1-pad] == '=' {
		pad++
	}
	for i := range n - pad {
		if !isBase64(content[i]) {
			return s, false
		}
	}
	if (pad > 0 && (n%4 != 0 || pad > 2)) || (pad == 0 && n%4 == 1) {
		return s, false
	}
	return s[2+end:], true
}

// skipDisplayString returns what follows the Display String that starts s, whose escapes must be
// lower-case hex and whose bytes must be UTF-8 (RFC 9651 Section 4.2.10).
func skipDisplayString(s string) (string, bool) {
	if len(s) < 2 || s[1] != '"' {
		return s, false
	}
	var buf [64]byte
	decoded := buf[:0]
	for i := 2; i < len(s); i++ {
		switch c := s[i]; {
		case c < 0x20 || c > 0x7e:
			return s, false
		case c == '%':
			if i+2 >= len(s) {
				return s, false
			}
			hi, okHi := lowerHex(s[i+1])
			lo, okLo := lowerHex(s[i+2])
			if !okHi || !okLo {
				return s, false
			}
			decoded = append(decoded, hi<<4|lo)
			i += 2
		case c == '"':
			return s[i+1:], utf8.Valid(decoded)
		default:
			decoded = append(decoded, c)
		}
	}
	return s, false
}

func isDigit(c byte) bool      { return c >= '0' && c <= '9' }
func isLowerAlpha(c byte) bool { return c >= 'a' && c <= 'z' }
func isAlpha(c byte) bool      { return isLowerAlpha(c) || (c >= 'A' && c <= 'Z') }

// isTokenChar reports whether c is a tchar (RFC 9110 Section 5.6.2).
func isTokenChar(c byte) bool {
	return isAlpha(c) || isDigit(c) || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// isBase64 reports whether c is in the base64 alphabet, padding aside (RFC 4648 Section 4).
func isBase64(c byte) bool { return isAlpha(c) || isDigit(c) || c == '+' || c == '/' }

// lowerHex returns the value of the lower-case hex digit c.
func lowerHex(c byte) (byte, bool) {
	switch {
	case isDigit(c):
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}
