//go:build !unix

package agents

import "os/exec"

// isolateProcessGroup does nothing on non-Unix builds: the agent stays in
// Orbit's console group and is killed alone when the context is cancelled.
func isolateProcessGroup(*exec.Cmd) {}
