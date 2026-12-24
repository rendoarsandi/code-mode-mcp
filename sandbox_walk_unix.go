//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/binary"
	"sync"
	"syscall"
	"unsafe"
)

const (
	walkDirentBufSize = 32 * 1024

	walkDirentInoOffset    = int(unsafe.Offsetof(syscall.Dirent{}.Ino))
	walkDirentReclenOffset = int(unsafe.Offsetof(syscall.Dirent{}.Reclen))
	walkDirentTypeOffset   = int(unsafe.Offsetof(syscall.Dirent{}.Type))
	walkDirentNameOffset   = int(unsafe.Offsetof(syscall.Dirent{}.Name))
)

var walkDirentBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, walkDirentBufSize)
		return &b
	},
}

func acquireWalkDirBuf() *[]byte {
	return walkDirentBufPool.Get().(*[]byte)
}

func releaseWalkDirBuf(bufPtr *[]byte) {
	if bufPtr != nil {
		walkDirentBufPool.Put(bufPtr)
	}
}

func openWalkDirWithEINTR(dirPath string) (int, error) {
	for {
		fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func readWalkDirentWithEINTR(fd int, buf []byte) (int, error) {
	for {
		n, err := syscall.ReadDirent(fd, buf)
		if err != syscall.EINTR {
			return n, err
		}
	}
}

func parseWalkDirents(dirFD int, dirAbs string, buf []byte, yield func(nameBytes []byte, kind walkEntryKind) bool) bool {
	for off := 0; off < len(buf); {
		if len(buf)-off < walkDirentNameOffset {
			return true
		}
		rec := buf[off:]
		reclen := int(binary.NativeEndian.Uint16(rec[walkDirentReclenOffset:]))
		if reclen < walkDirentNameOffset || off+reclen > len(buf) {
			return true
		}
		ino := binary.NativeEndian.Uint64(rec[walkDirentInoOffset:])
		dtype := rec[walkDirentTypeOffset]
		nameBytes := rec[walkDirentNameOffset:reclen]
		off += reclen

		if ino == 0 {
			continue
		}
		if nul := bytes.IndexByte(nameBytes, 0); nul >= 0 {
			nameBytes = nameBytes[:nul]
		}
		if len(nameBytes) == 0 ||
			(len(nameBytes) == 1 && nameBytes[0] == '.') ||
			(len(nameBytes) == 2 && nameBytes[0] == '.' && nameBytes[1] == '.') {
			continue
		}

		var kind walkEntryKind
		switch dtype {
		case syscall.DT_REG:
			kind = walkEntryRegular
		case syscall.DT_DIR:
			kind = walkEntryDir
		case syscall.DT_LNK:
			kind = walkEntrySymlink
		case syscall.DT_UNKNOWN:
			var ok bool
			kind, ok = lstatWalkEntryKind(dirFD, dirAbs, nameBytes)
			if !ok {
				continue
			}
		default:
			// DT_FIFO, DT_CHR, DT_BLK, DT_SOCK, etc.: skip without allocating or statting.
			continue
		}

		if !yield(nameBytes, kind) {
			return false
		}
	}
	return true
}

func streamWalkDirEntries(s *sandbox, dirAbs string, dirBuf []byte, yield func(nameBytes []byte, kind walkEntryKind) bool) {
	var fd int
	if s != nil {
		f, err := s.openDirReadOnly(dirAbs)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		fd = int(f.Fd())
	} else {
		var err error
		fd, err = openWalkDirWithEINTR(dirAbs)
		if err != nil {
			return
		}
		defer func() { _ = syscall.Close(fd) }()
	}
	streamWalkDirFD(fd, dirAbs, dirBuf, yield)
}

func streamWalkDirEntriesRel(s *sandbox, dirAbs, dirRel string, dirBuf []byte, yield func(nameBytes []byte, kind walkEntryKind) bool) {
	if s != nil && s.pinnedRoot != nil {
		fd, err := s.pinnedRoot.OpenDirRawRel(dirRel)
		if err != nil {
			return
		}
		defer func() { _ = syscall.Close(fd) }()
		streamWalkDirFD(fd, dirAbs, dirBuf, yield)
		return
	}
	streamWalkDirEntries(s, dirAbs, dirBuf, yield)
}

func streamWalkDirFD(fd int, dirAbs string, dirBuf []byte, yield func(nameBytes []byte, kind walkEntryKind) bool) {

	if len(dirBuf) == 0 {
		dirBuf = make([]byte, walkDirentBufSize)
	}
	for {
		n, rerr := readWalkDirentWithEINTR(fd, dirBuf)
		if rerr != nil || n <= 0 {
			return
		}
		if !parseWalkDirents(fd, dirAbs, dirBuf[:n], yield) {
			return
		}
	}
}
