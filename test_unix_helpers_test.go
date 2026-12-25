//go:build unix

package main

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func mustMkfifoOrSkip(tb testing.TB, path string, mode uint32) {
	tb.Helper()
	if err := syscall.Mkfifo(path, mode); err != nil {
		tb.Skipf("mkfifo not supported: %v", err)
	}
}

func waitForPIDDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("expected child pid %d to be terminated, but it is still alive (err=%v)", pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func killTestPIDAndGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
