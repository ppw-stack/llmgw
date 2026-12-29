//go:build windows

package workbuddy

import "os/exec"

func configureSubprocessGroup(cmd *exec.Cmd) {
	// Default process creation on Windows; CommandContext kills the process.
	_ = cmd
}

func killSubprocessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
