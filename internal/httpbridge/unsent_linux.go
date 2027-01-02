package httpbridge

import (
	"net"
	"syscall"
	"unsafe"
)

// unsent returns how many bytes that were written to conn its client has yet to take, or 0 where the kernel does not tell.
func unsent(conn net.Conn) int {
	c, ok := conn.(syscall.Conn)
	if !ok {
		return 0
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return 0
	}
	var n int32
	_ = raw.Control(func(fd uintptr) { //nolint:errcheck // n stays 0
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCOUTQ, uintptr(unsafe.Pointer(&n))) //nolint:gosec // as above
	})
	return int(n)
}
