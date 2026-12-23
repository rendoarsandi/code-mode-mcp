//go:build linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x || 386 || arm)

package main

import (
	"io/fs"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	gitFingerprintAtFdcwd           = -100  // AT_FDCWD on Linux across all architectures
	gitFingerprintAtSymlinkNofollow = 0x100 // AT_SYMLINK_NOFOLLOW on Linux across all architectures
)

func openDirNoFollowNul(pathNul []byte) (int, syscall.Errno) {
	const flags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	dirfd := gitFingerprintAtFdcwd
	for {
		r1, _, errno := syscall.Syscall6(
			syscall.SYS_OPENAT,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(&pathNul[0])),
			uintptr(flags),
			0,
			0,
			0,
		)
		runtime.KeepAlive(pathNul)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return -1, errno
		}
		return int(r1), 0
	}
}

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

func fstatWithEINTR(fd int, st *syscall.Stat_t) error {
	for {
		err := syscall.Fstat(fd, st)
		if err != syscall.EINTR {
			return err
		}
	}
}

// fileModeFromStat converts Linux stat_t.Mode bits into fs.FileMode matching
// Go's os/stat_linux.go:fillFileStatFromSys.
func fileModeFromStat(rawMode uint32) fs.FileMode {
	mode := fs.FileMode(rawMode & 0777)
	switch rawMode & syscall.S_IFMT {
	case syscall.S_IFBLK:
		mode |= fs.ModeDevice
	case syscall.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case syscall.S_IFDIR:
		mode |= fs.ModeDir
	case syscall.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case syscall.S_IFLNK:
		mode |= fs.ModeSymlink
	case syscall.S_IFREG:
		// regular file
	case syscall.S_IFSOCK:
		mode |= fs.ModeSocket
	}
	if rawMode&syscall.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if rawMode&syscall.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if rawMode&syscall.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

func verifyStatEntry(entry *gitFingerprintEntry, st *syscall.Stat_t, errno syscall.Errno, now time.Time, guardWindow time.Duration) bool {
	if entry.kind == gitFingerprintAbsent {
		return errno == syscall.ENOENT
	}
	if errno != 0 {
		return false
	}
	if fileModeFromStat(st.Mode) != entry.mode {
		return false
	}
	modTime := time.Unix(st.Mtim.Unix())
	if !modTime.Equal(entry.modTime) {
		return false
	}
	if entry.kind == gitFingerprintFile && st.Size != entry.size {
		return false
	}
	if entry.hasDevIno {
		if uint64(st.Dev) != entry.dev || uint64(st.Ino) != entry.ino {
			return false
		}
	}
	if isWithinTimestampGuardWindow(modTime, now, guardWindow) {
		return false
	}
	return true
}

func (fp *gitValidationFingerprint) verifyFast(now time.Time, guardWindow time.Duration) bool {
	var st syscall.Stat_t

	for i := range fp.directEntries {
		d := &fp.directEntries[i]
		errno := fstatatNoFollowNul(gitFingerprintAtFdcwd, d.pathNul, &st)
		if !verifyStatEntry(&d.entry, &st, errno, now, guardWindow) {
			return false
		}
	}

	for i := range fp.dirGroups {
		group := &fp.dirGroups[i]
		fd, errno := openDirNoFollowNul(group.dirPathNul)
		if errno != 0 {
			if group.allAbsent && errno == syscall.ENOENT {
				continue
			}
			return false
		}

		if group.hasParentDevIno {
			if err := fstatWithEINTR(fd, &st); err != nil || uint64(st.Dev) != group.parentDev || uint64(st.Ino) != group.parentIno {
				_ = syscall.Close(fd)
				return false
			}
		}

		for j := range group.children {
			child := &group.children[j]
			cerrno := fstatatNoFollowNul(fd, child.nameNul, &st)
			if !verifyStatEntry(&child.entry, &st, cerrno, now, guardWindow) {
				_ = syscall.Close(fd)
				return false
			}
		}
		_ = syscall.Close(fd)
	}

	return true
}
