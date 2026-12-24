//go:build linux && (amd64 || arm64 || 386 || arm || mips || mipsle || ppc64 || ppc64le || riscv64 || s390x)

package safepath

import (
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const linuxATSymlinkNofollow = 0x100

func fstatatNoFollowWithEINTR(dirfd int, leaf string, st *syscall.Stat_t) error {
	if strings.IndexByte(leaf, 0) >= 0 {
		return syscall.EINVAL
	}
	var stackBuf [256]byte
	var pathPtr *byte
	if len(leaf) < len(stackBuf) {
		copy(stackBuf[:], leaf)
		stackBuf[len(leaf)] = 0
		pathPtr = &stackBuf[0]
	} else {
		var err error
		pathPtr, err = syscall.BytePtrFromString(leaf)
		if err != nil {
			return err
		}
	}
	for {
		_, _, errno := syscall.Syscall6(
			sysFstatat,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(pathPtr)),
			uintptr(unsafe.Pointer(st)),
			linuxATSymlinkNofollow,
			0,
			0,
		)
		runtime.KeepAlive(pathPtr)
		runtime.KeepAlive(&stackBuf)
		runtime.KeepAlive(st)
		if errno == 0 {
			return nil
		}
		if errno != syscall.EINTR {
			return errno
		}
	}
}
