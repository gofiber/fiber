package wiretarget

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// escapeQueryReference is escapeQuery a byte at a time.
func escapeQueryReference(query string) string {
	var escaped []byte
	for i := 0; i < len(query); i++ {
		switch c := query[i]; {
		case c == '%' && i+2 < len(query) && isHexDigit(query[i+1]) && isHexDigit(query[i+2]):
			escaped = append(escaped, query[i:i+3]...)
			i += 2
		case isUnreserved(c) || strings.IndexByte("!$&'()*+,;=:@/?", c) >= 0:
			escaped = append(escaped, c)
		default:
			escaped = fmt.Appendf(escaped, "%%%02X", c)
		}
	}
	return string(escaped)
}

// The scan takes a query from 8, 16 and 32 bytes on differently: every byte value is told apart at every place in each.
func Test_escapeQuery_MatchesReference(t *testing.T) {
	t.Parallel()
	for _, length := range []int{1, 2, 3, 7, 8, 9, 15, 16, 17, 31, 32, 33} {
		for at := range length {
			for b := range 256 {
				query := []byte(strings.Repeat("a", length)) // a hex digit, so a "%" starts an escape but near the end
				query[at] = byte(b)
				require.Equal(t, escapeQueryReference(string(query)), escapeQuery(string(query)), "query %q", query)
			}
		}
	}
	for _, query := range []string{
		"", "%", "%%", "%4", "%41", "%%41", "%4%41", "%zz%41%", "100%&a=b", "q=%E4%BD%A0%E5%A5%BD&sort=desc",
		"q=\u4f60\u597d&sort=desc", "a|b|c", "||", "x=a|b^c\\d`e{f}&ids[]=1", strings.Repeat("%2F", 20) + "|" + strings.Repeat("%2f", 20),
	} {
		require.Equal(t, escapeQueryReference(query), escapeQuery(query), "query %q", query)
	}
}

func Benchmark_WithRequestQuery(b *testing.B) {
	for _, tc := range []struct{ name, query string }{
		{name: "short", query: "page=42"},
		{name: "long", query: "utm_source=newsletter&utm_medium=email&utm_campaign=black-friday-2026&utm_content=hero-banner&color=blue&size=42"},
		{name: "kept-escapes", query: "q=%E4%BD%A0%E5%A5%BD%E4%B8%96%E7%95%8C&sort=desc&from=2026%2D01%2D01"},
		{name: "new-escapes", query: "tags[]=red|blue&filter={price}"},
		{name: "new-escapes-in-a-row", query: "q=\u4f60\u597d\u4e16\u754c&sort=desc"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = WithRequestQuery("/new", tc.query)
			}
		})
	}
}
