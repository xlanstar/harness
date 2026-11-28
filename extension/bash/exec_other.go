//go:build !unix

package bash

import (
	"os"
	"os/exec"
)

// killGroup keeps the default cancellation, which kills only the shell;
// WaitDelay still keeps the call from hanging on its children.
func killGroup(*exec.Cmd) {}

func exitCode(s *os.ProcessState) int { return s.ExitCode() }
