//go:build unix

package agents

import (
	"os/exec"
	"syscall"
)

// isolateProcessGroup puts the agent in its own process group. A Ctrl+C in the
// terminal then reaches Orbit only, which decides whether the agent stops, and
// cancelling the context kills the agent together with everything it started
// (test runners, simulators) instead of leaving them orphaned.
func isolateProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
