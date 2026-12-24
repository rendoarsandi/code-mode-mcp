//go:build darwin || (linux && !(amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x || 386 || arm))

package main

import (
	"io/fs"
	"os"
	"unsafe"
)

func lstatWalkEntryKind(_ int, dirAbs string, nameBytes []byte) (walkEntryKind, bool) {
	name := unsafe.String(unsafe.SliceData(nameBytes), len(nameBytes))
	fi, err := os.Lstat(joinAbsChild(dirAbs, name))
	if err != nil {
		return 0, false
	}
	mode := fi.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		return walkEntrySymlink, true
	case mode.IsDir():
		return walkEntryDir, true
	case mode.IsRegular():
		return walkEntryRegular, true
	default:
		return 0, false
	}
}
