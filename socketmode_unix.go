//go:build unix

package fiber

import (
	"os"
	"syscall"
)

// setUnboundSocketMode sets the mode that the file of a unix socket gets when the socket is bound, less the umask.
// Linux and FreeBSD (since 14.3) support this. Other systems refuse or ignore it, which is no reason not to listen:
// createListener sets the mode after the bind in any case.
func setUnboundSocketMode(fd uintptr, mode os.FileMode) {
	_ = syscall.Fchmod(int(fd), uint32(mode.Perm())) //nolint:errcheck // best effort, see above
}
