//go:build !windows

package fiber

import (
	"os"
	"os/exec"
)

// inheritPipe hands r to the process that cmd starts and returns the descriptor that r has there.
func inheritPipe(cmd *exec.Cmd, r *os.File) (uintptr, error) {
	cmd.ExtraFiles = []*os.File{r}
	return 3, nil // the first after stdin, stdout and stderr
}
