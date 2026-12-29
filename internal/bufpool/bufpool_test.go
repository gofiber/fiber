package bufpool

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gofiber/fiber/v3/internal/logtemplate"
	"github.com/stretchr/testify/require"
)

// Custom logger tags write to the buffer through this interface.
var _ logtemplate.Buffer = (*Buffer)(nil)

// A page needs far more memory than a log line. The buffer of a page must not end up among the ones for log lines,
// of which many are in use at the same time.
func Test_Pool_Put(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pool     *Pool
		name     string
		capacity int
		kept     bool
	}{
		{name: "log line", pool: &Logs, capacity: 256, kept: true},
		{name: "longest log line", pool: &Logs, capacity: 64 << 10, kept: true},
		{name: "page in the log pool", pool: &Logs, capacity: 64<<10 + 1, kept: false},
		{name: "page", pool: &Pages, capacity: 200 << 10, kept: true},
		{name: "largest page", pool: &Pages, capacity: 1 << 20, kept: true},
		{name: "huge page", pool: &Pages, capacity: 1<<20 + 1, kept: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.kept, comesBack(tc.pool, tc.capacity))
		})
	}
}

// comesBack reports whether p hands out a buffer of the given capacity again. It makes many attempts: sync.Pool may
// drop or give away any buffer, and it drops every fourth one on purpose under the race detector.
func comesBack(p *Pool, capacity int) bool {
	for range 100 {
		b := &Buffer{B: make([]byte, 0, capacity)}
		p.Put(b)
		if p.Get() == b {
			return true
		}
	}
	return false
}

func Test_Pool_Get_Empty(t *testing.T) {
	t.Parallel()
	for range 100 {
		b := Logs.Get()
		require.Empty(t, b.Bytes())
		b.SetString("left over")
		Logs.Put(b)
	}
}

func Test_Buffer(t *testing.T) {
	t.Parallel()
	b := &Buffer{}
	_, err := b.WriteString("one")
	require.NoError(t, err)
	require.NoError(t, b.WriteByte(','))
	two := []byte("two")
	n, err := b.Write(two)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, "one,two", b.String())
	require.Equal(t, 7, b.Len())

	var out strings.Builder
	written, err := b.WriteTo(&out)
	require.NoError(t, err)
	require.EqualValues(t, 7, written)
	require.Equal(t, "one,two", out.String())
	require.Equal(t, "one,two", b.String(), "WriteTo must keep the contents")

	b.Set([]byte("three"))
	require.Equal(t, "three", b.String())
	b.SetString("four")
	require.Equal(t, "four", b.String())
	b.Reset()
	require.Zero(t, b.Len())
}

func Test_Buffer_ReadFrom(t *testing.T) {
	t.Parallel()
	errBroken := errors.New("broken")
	errTruncated := fmt.Errorf("truncated: %w", io.EOF)
	long := strings.Repeat("0123456789", 1000)
	for _, tc := range []struct {
		reader io.Reader
		err    error
		name   string
		want   string
	}{
		{name: "empty", reader: strings.NewReader(""), want: ""},
		{name: "long", reader: strings.NewReader(long), want: long},
		{name: "one byte at a time", reader: iotest.OneByteReader(strings.NewReader(long)), want: long},
		{name: "last bytes come with EOF", reader: iotest.DataErrReader(strings.NewReader(long)), want: long},
		{name: "error after data", reader: io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(errBroken)), want: "abc", err: errBroken},
		{name: "error that wraps EOF", reader: io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(errTruncated)), want: "abc", err: errTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := &Buffer{B: []byte("prefix ")}
			n, err := b.ReadFrom(tc.reader)
			require.ErrorIs(t, err, tc.err)
			require.EqualValues(t, len(tc.want), n)
			require.True(t, bytes.Equal([]byte("prefix "+tc.want), b.Bytes()))
		})
	}
}
