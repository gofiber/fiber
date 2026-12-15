package clientip

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// uninstalledIP and uninstalledSource are what Of answers before anything installs
// a reader. Captured here rather than inside the test because package
// initialization runs once however many times the tests are run, and the first
// installation below is permanent. Package fiber is not linked into this binary, so
// this is the only place that answer is observable at all.
var uninstalledIP, uninstalledSource = Of("no reader installed yet")

// Test_Reader covers the reader's contract in the order it depends on: what Of
// answers before an installation, the one that wins, and every call after it.
//
// One function, because SetReader is once-only and the assertions mean nothing
// out of order.
func Test_Reader(t *testing.T) {
	t.Parallel()
	require.Empty(t, uninstalledIP, "no address is read before a reader says so")
	require.Equal(t, Peer, uninstalledSource)

	// A nil reader must not spend the single installation, which the real one
	// taking effect below is what proves.
	SetReader(nil)

	SetReader(func(c any) (string, Source) {
		if c == nil {
			return "", Peer
		}
		return "203.0.113.9", FellBack
	})
	ip, source := Of("a context")
	require.Equal(t, "203.0.113.9", ip)
	require.Equal(t, FellBack, source)
	ip, _ = Of(nil)
	require.Empty(t, ip, "the installed reader decides what it answers for")

	SetReader(func(any) (string, Source) { return "10.0.0.1", Entry })
	ip, source = Of("a context")
	require.Equal(t, "203.0.113.9", ip, "the first reader keeps answering")
	require.Equal(t, FellBack, source)
}
