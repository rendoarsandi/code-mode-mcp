//go:build !unix

package main

import (
	"os"
	"testing"
	"time"
)

func mustMkfifoOrSkip(tb testing.TB, _ string, _ uint32) {
	tb.Helper()
	tb.Skip("mkfifo requires Unix")
}

func setupFIFOWorkspace(t *testing.T) (wsDir, fifoPath, regularPath string) {
	t.Helper()
	t.Skip("mkfifo requires Unix")
	return "", "", ""
}

func waitForPIDDead(t *testing.T, _ int, _ time.Duration) {
	t.Helper()
	t.Skip("POSIX process-group signaling requires Unix")
}

func killTestPIDAndGroup(pid int) {
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}
