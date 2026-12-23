//go:build !(linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x || 386 || arm))

package main

import "time"

func (fp *gitValidationFingerprint) verifyFast(now time.Time, guardWindow time.Duration) bool {
	return fp.verifyPortable(now, guardWindow)
}
