//go:build linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x || 386 || arm)

package main

import (
	"bytes"
	"runtime"
	"syscall"
	"unsafe"
)

const gitFingerprintAtSymlinkNofollow = 0x100

func fstatatNoFollowNul(dirfd int, pathNul []byte, st *syscall.Stat_t) syscall.Errno {
	for {
		_, _, errno := syscall.Syscall6(
			sysGitFingerprintFstatat,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(&pathNul[0])),
			uintptr(unsafe.Pointer(st)),
			uintptr(gitFingerprintAtSymlinkNofollow),
			0,
			0,
		)
		runtime.KeepAlive(pathNul)
		if errno == syscall.EINTR {
			continue
		}
		return errno
	}
}

func lstatWalkEntryKind(dirFD int, _ string, nameBytes []byte) (walkEntryKind, bool) {
	if dirFD < 0 || len(nameBytes) == 0 || bytes.IndexByte(nameBytes, 0) >= 0 {
		return 0, false
	}
	var stackBuf [256]byte
	var pathNul []byte
	if len(nameBytes) < len(stackBuf) {
		copy(stackBuf[:], nameBytes)
		stackBuf[len(nameBytes)] = 0
		pathNul = stackBuf[:len(nameBytes)+1]
	} else {
		pathNul = make([]byte, len(nameBytes)+1)
		copy(pathNul, nameBytes)
	}
	var st syscall.Stat_t
	if errno := fstatatNoFollowNul(dirFD, pathNul, &st); errno != 0 {
		return 0, false
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFLNK:
		return walkEntrySymlink, true
	case syscall.S_IFDIR:
		return walkEntryDir, true
	case syscall.S_IFREG:
		return walkEntryRegular, true
	default:
		return 0, false
	}
}
