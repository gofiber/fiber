package proxytrust

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

// uninstalled is what Trusts answers before anything installs a reader. Captured
// here rather than inside the test because package initialization runs once
// however many times the tests are run, and the first installation below is
// permanent. Package fiber is not linked into this binary, so this is the only
// place that answer is observable at all.
var uninstalled = Trusts("no reader installed yet", netip.MustParseAddr("10.0.0.1"))

// Test_Reader covers the reader's contract in the order it depends on: what
// Trusts answers before an installation, the one that wins, and every call after it.
//
// One function, because SetReader is once-only and the assertions mean nothing
// out of order.
func Test_Reader(t *testing.T) {
	t.Parallel()
	require.False(t, uninstalled, "no address is a trusted proxy's before a reader says so")

	// A nil reader must not spend the single installation, which the real one
	// taking effect below is what proves.
	SetReader(nil)

	proxy, other := netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")
	SetReader(func(app any, addr netip.Addr) bool { return app != nil && addr == proxy })
	require.True(t, Trusts("an app", proxy))
	require.False(t, Trusts("an app", other))
	require.False(t, Trusts(nil, proxy), "the installed reader decides what it answers for")

	SetReader(func(any, netip.Addr) bool { return true })
	require.False(t, Trusts("an app", other), "the first reader keeps answering")
}
