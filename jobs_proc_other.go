//go:build !unix

package main

import (
	"errors"
	"os"
	"os/exec"
)

func configureJobProcessGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		return killJobProcessTree(cmd.Process)
	}
}

func killJobProcessTree(proc *os.Process) error {
	if proc == nil || proc.Pid <= 0 {
		return nil
	}
	if killErr := proc.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		return killErr
	}
	return nil
}
