package clientip

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// uninstalled is what Of answers before anything installs a reader. It is captured
// at package level, not inside the test, because package initialization runs once
// however many times the tests run, and the first installation below is permanent.
// Package fiber is not linked into this binary, so this is the only place where
// that answer can be observed.
var uninstalled = Of("no reader installed yet")

// Test_Reader covers the reader's contract in the order it depends on: what Of
// answers before an installation, the one that wins, and every call after it.
//
// One function, because SetReader is once-only and the assertions mean nothing
// out of order.
func Test_Reader(t *testing.T) {
	t.Parallel()
	require.Equal(t, Address{}, uninstalled, "no address is read before a reader says so")

	// A nil reader must not spend the single installation, which the real one
	// taking effect below is what proves.
	SetReader(nil)

	fellBack := Address{IP: "203.0.113.9", Source: FellBack, Peer: OnUnixSocket, UnixSocket: true}
	SetReader(func(c any) Address {
		if c == nil {
			return Address{}
		}
		return fellBack
	})
	require.Equal(t, fellBack, Of("a context"))
	require.Equal(t, Address{}, Of(nil), "the installed reader decides what it answers for")

	SetReader(func(any) Address { return Address{IP: "10.0.0.1", Source: ClientEntry} })
	require.Equal(t, fellBack, Of("a context"), "the first reader keeps answering")
}
