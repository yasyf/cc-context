//go:build windows

package format

import (
	"os/exec"
	"syscall"
)

func configureRunCommand(cmd *exec.Cmd) {
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
}
