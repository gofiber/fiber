package fiber

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// inheritPipe hands r to the process that cmd starts and returns the handle that r has there, which is the same as here.
func inheritPipe(cmd *exec.Cmd, r *os.File) (uintptr, error) {
	handle := syscall.Handle(r.Fd())
	if err := syscall.SetHandleInformation(handle, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
		return 0, fmt.Errorf("make the pipe inheritable: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{handle}}
	return uintptr(handle), nil
}
