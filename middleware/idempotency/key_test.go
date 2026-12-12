package idempotency

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// keySamples are the header values Test_parseKey judges, and the seeds FuzzParseKey starts from.
var keySamples = []struct {
	in, want string
	ok       bool
}{
	{in: `abc`, want: `abc`, ok: true},
	{in: `abc"def`, want: `abc"def`, ok: true},
	{in: `"abc"`, want: `abc`, ok: true},
	{in: `"a\"b\\c"`, want: `a"b\c`, ok: true},
	{in: `""`, want: ``, ok: true},
	{in: `  "abc"  `, want: `abc`, ok: true},
	{in: `"abc";a`, want: `abc`, ok: true},
	{in: `"abc"; a=1;*b=tok;a=2`, want: `abc`, ok: true},
	{in: `"abc";a=1;b=-2.5;c="x";d=tok/en:1;e=:aGVsbG8=:;f=?1;g=@1700000000;h=%"caf%c3%a9"`, want: `abc`, ok: true},
	{in: `"abc";a=123456789012345;b=123456789012.123;c=?0;d=@-1`, want: `abc`, ok: true},
	{in: `"abc";a=:aGVsbG8:;b=:YQ==:;c=::`, want: `abc`, ok: true},
	{in: `"abc";a="x\"y\\z"`, want: `abc`, ok: true},
	{in: `"abc";a="x\q"`},
	{in: `"abc";a="x\`},
	{in: "\"abc\";a=\"x\ty\""},
	{in: "\"abc\";a=%\"x\ty\""},
	{in: `"abc";a=%"%a`},
	{in: `"abc`},
	{in: `"a\x"`},
	{in: `"a\`},
	{in: "\"a\tb\""},
	{in: "\"\xc3\xa9\""},
	{in: `"abc"x`},
	{in: `"abc" ;a=1`},
	{in: `"abc";`},
	{in: `"abc";A=1`},
	{in: `"abc";1=1`},
	{in: `"abc";a=`},
	{in: `"abc";a=1.2345`},
	{in: `"abc";a=1.`},
	{in: `"abc";a=-`},
	{in: `"abc";a=1234567890123456`},
	{in: `"abc";a=1234567890123.1`},
	{in: `"abc";a="x`},
	{in: `"abc";a=:a:`},
	{in: `"abc";a=:YQ=:`},
	{in: `"abc";a=:a===:`},
	{in: `"abc";a=:a*b=:`},
	{in: `"abc";a=:aGVs`},
	{in: `"abc";a=%"%C3%A9"`},
	{in: `"abc";a=%"%ff"`},
	{in: `"abc";a=%"%c"`},
	{in: `"abc";a=%"x`},
	{in: `"abc";a=%x`},
	{in: `"abc";a=@1.5`},
	{in: `"abc";a=?2`},
	{in: `"abc";a=?`},
	{in: `"abc";a=#`},
	{in: `"abc", "def"`},
}

// Test_parseKey pins how a header value turns into a key: a quoted one is an RFC 9651 String whose
// parameters are checked and ignored, anything else is the key as it is.
func Test_parseKey(t *testing.T) {
	t.Parallel()
	for _, tc := range keySamples {
		got, ok := parseKey([]byte(storagePrefix), tc.in)
		require.Equal(t, tc.ok, ok, "%q", tc.in)
		if tc.ok {
			require.Equal(t, storagePrefix+tc.want, string(got), "%q", tc.in)
		}
	}
}

// FuzzParseKey holds parseKey to what a key may be: an unquoted value is the key unchanged, and a quoted
// one that parses holds only visible ASCII and spaces and reads back the same once quoted again.
func FuzzParseKey(f *testing.F) {
	for _, sample := range keySamples {
		f.Add(sample.in)
	}
	f.Fuzz(func(t *testing.T, value string) {
		got, ok := parseKey(nil, value)
		if !strings.HasPrefix(strings.Trim(value, " "), `"`) {
			if !ok || string(got) != value {
				t.Fatalf("unquoted %q gave %q, %v", value, got, ok)
			}
			return
		}
		if !ok {
			return
		}
		for _, b := range got {
			if b < 0x20 || b > 0x7e {
				t.Fatalf("%q gave a key holding %#x", value, b)
			}
		}
		quoted := `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(string(got)) + `"`
		again, ok := parseKey(nil, quoted)
		if !ok || !bytes.Equal(again, got) {
			t.Fatalf("%q gave %q, which quoted as %q reads back as %q, %v", value, got, quoted, again, ok)
		}
	})
}
