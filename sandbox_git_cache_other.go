//go:build !(linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x))

package main

import (
	"io/fs"
	"time"
)

func fillGitFingerprintRawStat(_ *gitFingerprintEntry, _ fs.FileInfo) {}

func (fp *gitValidationFingerprint) verifyFinalized(now time.Time, guardWindow time.Duration) bool {
	return fp.verifyPortable(now, guardWindow)
}
