package idempotency

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
)

func Test_HeaderLines(t *testing.T) {
	t.Parallel()
	h := new(headerLines)
	for _, line := range [][2]string{
		{"X-A", "1"},
		{"X-B", "2"},
		{"X-Tag", "same"},
		{"X-Tag", "same"},
		{"X-Gone", "3"},
		{"X-Gone", "4"},
		{fiber.HeaderVary, "Origin"},
		{fiber.HeaderSetCookie, "a=b"},
		{fiber.HeaderContentType, "text/plain"},
	} {
		h.add([]byte(line[0]), []byte(line[1]))
	}
	for _, step := range []struct {
		name, value string
		want        bool
	}{
		{name: "X-Tag", value: "same", want: true},
		{name: "X-Tag", value: "same", want: true},
		{name: "X-Tag", value: "same", want: false}, // the handler added a third
		{name: "X-B", value: "2", want: true},       // in front of the line taken last
		{name: "X-B", value: "changed", want: false},
		{name: "X-", value: "A1", want: false}, // the bytes of X-A, split elsewhere
		{name: "X-A", value: "1", want: true},
	} {
		require.Equal(t, step.want, h.take([]byte(step.name), []byte(step.value)), "%s: %s", step.name, step.value)
	}
	require.Equal(t, []string{"X-Gone"}, h.replaced())
	require.False(t, new(headerLines).take([]byte("X-A"), []byte("1")))
}

func Test_ReleaseHeaderLines(t *testing.T) {
	t.Parallel()
	small, large := new(headerLines), new(headerLines)
	small.add([]byte("X-A"), []byte("1"))
	large.add([]byte("X-A"), []byte(strings.Repeat("a", maxPooledText+1)))
	releaseHeaderLines(small)
	releaseHeaderLines(large)
	require.Len(t, large.lines, 1, "a large one is dropped, not reset for the pool")
}
