//go:build !unix

package bash

import (
	"os"
	"os/exec"
)

func killGroup(*exec.Cmd) {
	// The default cancellation is kept, which kills only the shell;
	// WaitDelay still keeps the call from hanging on its children.
}

func exitCode(s *os.ProcessState) int { return s.ExitCode() }
