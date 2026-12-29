package quotedstring

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_Escape covers each output dialect and the no-allocation fast path.
func Test_Escape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		out  string
	}{
		{"empty", "", ""},
		{"simple", "simple", "simple"},
		{"long simple", "clean-value", "clean-value"},
		{"backslash", "A\\B", "A\\\\B"},
		{"quote", `He said "Yo"`, `He said \"Yo\"`},
		{"quote in overlapping tail", `12345678"`, `12345678\"`},
		{"newline", "Hello\n", "Hello\\n"},
		{"carriage", "Hello\r", "Hello\\r"},
		{"controls", string([]byte{0, 31, 127}), "%00%1F%7F"},
		{"tab", "a\tb", "a%09b"},
		{"mixed", "test \"A\n\r" + string([]byte{1}) + "\\", `test \"A\n\r%01\\`},
		{"non-ASCII", "café", "café"},
		{"longer than the stack buffer", strings.Repeat(`a"`, 200), strings.Repeat(`a\"`, 200)},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.out, Escape(test.in))
		})
	}
}

func Benchmark_Escape(b *testing.B) {
	for _, input := range []string{"simple", "a-long-clean-header-value", "café", `a-long-value-with-a-quote"`, "value\x00"} {
		b.Run(input, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				Escape(input)
			}
		})
	}
}
