//go:build !linux

package httpbridge

import (
	"net"
)

// unsent returns how many bytes that were written to conn its client has yet to take, or 0 where the kernel does not tell.
func unsent(net.Conn) int { return 0 }
