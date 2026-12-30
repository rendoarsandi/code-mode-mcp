//go:build !unix

package bench

import (
	"errors"
	"os"
	"os/exec"
)

func configureBenchProcessGroup(cmd *exec.Cmd) {
	cmd.WaitDelay = benchCmdWaitDelay
	cmd.Cancel = func() error {
		return killBenchProcessTree(cmd.Process)
	}
}

func killBenchProcessTree(proc *os.Process) error {
	if proc == nil || proc.Pid <= 0 {
		return nil
	}
	if killErr := proc.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		return killErr
	}
	return nil
}
