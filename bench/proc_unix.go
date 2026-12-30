//go:build unix

package bench

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureBenchProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = benchCmdWaitDelay
	cmd.Cancel = func() error {
		return killBenchProcessTree(cmd.Process)
	}
}

func killBenchProcessTree(proc *os.Process) error {
	if proc == nil || proc.Pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-proc.Pid, syscall.SIGKILL); err != nil {
		if killErr := proc.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) && !errors.Is(killErr, syscall.ESRCH) {
			return killErr
		}
	}
	return nil
}
