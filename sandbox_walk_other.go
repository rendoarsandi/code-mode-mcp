//go:build !(linux || darwin)

package main

import (
	"io/fs"
	"os"
	"unsafe"

	"code-mode-mcp/internal/safepath"
)

func acquireWalkDirBuf() *[]byte {
	return nil
}

func releaseWalkDirBuf(_ *[]byte) {}

func streamWalkDirEntries(s *sandbox, dirAbs string, _ []byte, yield func(nameBytes []byte, kind walkEntryKind) bool) {
	var (
		f   *os.File
		err error
	)
	if s != nil {
		f, err = s.openDirReadOnly(dirAbs)
	} else {
		f, err = safepath.OpenDirNoFollow(dirAbs)
	}
	if err != nil {
		return
	}
	entries, _ := f.ReadDir(-1)
	_ = f.Close()
	for _, d := range entries {
		var kind walkEntryKind
		typ := d.Type()
		switch {
		case typ&fs.ModeSymlink != 0:
			kind = walkEntrySymlink
		case typ.IsDir():
			kind = walkEntryDir
		case typ.IsRegular():
			kind = walkEntryRegular
		default:
			continue
		}
		name := d.Name()
		if !yield(unsafe.Slice(unsafe.StringData(name), len(name)), kind) {
			return
		}
	}
}
