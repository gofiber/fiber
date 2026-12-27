//go:build !unix

package fiber

import "os"

// setUnboundSocketMode does nothing: these systems cannot set the mode of a socket before it is bound.
func setUnboundSocketMode(uintptr, os.FileMode) {}
