//go:build unix

package safepath

import (
	"syscall"
	"testing"
)

func mustMkfifoOrSkip(tb testing.TB, path string, mode uint32) {
	tb.Helper()
	if err := syscall.Mkfifo(path, mode); err != nil {
		tb.Skipf("mkfifo not supported: %v", err)
	}
}
