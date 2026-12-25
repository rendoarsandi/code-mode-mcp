//go:build !unix

package bench

import "testing"

func mustMkfifoOrSkip(tb testing.TB, _ string, _ uint32) {
	tb.Helper()
	tb.Skip("mkfifo requires Unix")
}
