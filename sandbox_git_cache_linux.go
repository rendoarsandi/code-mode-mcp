//go:build linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x)

package main

import (
	"io/fs"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	linuxGitCacheAtFDCWD           int     = -100
	linuxGitCacheAtSymlinkNofollow uintptr = 0x100

	gitFingerprintParallelThreshold = 64
	gitFingerprintMaxVerifyWorkers  = 4
)

func fillGitFingerprintRawStat(entry *gitFingerprintEntry, info fs.FileInfo) {
	if entry == nil || info == nil {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return
	}
	entry.rawMode = st.Mode
	entry.mtimeSec = st.Mtim.Sec
	entry.mtimeNsec = st.Mtim.Nsec
	entry.hasRawStat = true
}

func openGitCacheDirNul(cpath []byte) (int, syscall.Errno) {
	if len(cpath) == 0 {
		return -1, syscall.EINVAL
	}
	const flags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	atFDCWD := linuxGitCacheAtFDCWD
	for {
		fd, _, errno := syscall.Syscall6(
			syscall.SYS_OPENAT,
			uintptr(atFDCWD),
			uintptr(unsafe.Pointer(&cpath[0])),
			uintptr(flags),
			0, 0, 0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return -1, errno
		}
		return int(fd), 0
	}
}

func fstatGitCacheFD(fd int, st *syscall.Stat_t) error {
	for {
		err := syscall.Fstat(fd, st)
		if err != syscall.EINTR {
			return err
		}
	}
}

func fstatatGitCacheNul(dirfd int, cname []byte, st *syscall.Stat_t) syscall.Errno {
	if len(cname) == 0 {
		return syscall.EINVAL
	}
	for {
		_, _, errno := syscall.Syscall6(
			sysGitFstatat,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(&cname[0])),
			uintptr(unsafe.Pointer(st)),
			linuxGitCacheAtSymlinkNofollow,
			0, 0,
		)
		if errno == syscall.EINTR {
			continue
		}
		return errno
	}
}

func linuxRawModeToFileMode(raw uint32) fs.FileMode {
	mode := fs.FileMode(raw & 0o777)
	switch raw & syscall.S_IFMT {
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
	if raw&syscall.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&syscall.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&syscall.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

func gitFingerprintMatchesStat(entry *gitFingerprintCompiledEntry, st *syscall.Stat_t, cutoffSec, cutoffNsec int64, checkGuard bool) bool {
	if entry.hasRawStat {
		if st.Mode != entry.rawMode {
			return false
		}
		if st.Mtim.Sec != entry.mtimeSec || st.Mtim.Nsec != entry.mtimeNsec {
			return false
		}
	} else {
		if linuxRawModeToFileMode(st.Mode) != entry.mode {
			return false
		}
		if !time.Unix(st.Mtim.Sec, st.Mtim.Nsec).Equal(entry.modTime) {
			return false
		}
	}
	if entry.kind == gitFingerprintFile && st.Size != entry.size {
		return false
	}
	if entry.hasDevIno && (uint64(st.Dev) != entry.dev || uint64(st.Ino) != entry.ino) {
		return false
	}
	if checkGuard && (st.Mtim.Sec > cutoffSec || (st.Mtim.Sec == cutoffSec && st.Mtim.Nsec > cutoffNsec)) {
		return false
	}
	return true
}

func verifyGitFingerprintEntryAt(dirfd int, entry *gitFingerprintCompiledEntry, st *syscall.Stat_t, cutoffSec, cutoffNsec int64, checkGuard bool) bool {
	errno := fstatatGitCacheNul(dirfd, entry.cpath, st)
	if entry.kind == gitFingerprintAbsent {
		return errno == syscall.ENOENT
	}
	if errno != 0 {
		return false
	}
	return gitFingerprintMatchesStat(entry, st, cutoffSec, cutoffNsec, checkGuard)
}

func verifyGitFingerprintSliceAt(dirfd int, entries []gitFingerprintCompiledEntry, cutoffSec, cutoffNsec int64, checkGuard bool) bool {
	n := len(entries)
	if n == 0 {
		return true
	}
	if n < gitFingerprintParallelThreshold {
		var st syscall.Stat_t
		for i := range entries {
			if !verifyGitFingerprintEntryAt(dirfd, &entries[i], &st, cutoffSec, cutoffNsec, checkGuard) {
				return false
			}
		}
		return true
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > gitFingerprintMaxVerifyWorkers {
		workers = gitFingerprintMaxVerifyWorkers
	}
	if workers <= 1 {
		var st syscall.Stat_t
		for i := range entries {
			if !verifyGitFingerprintEntryAt(dirfd, &entries[i], &st, cutoffSec, cutoffNsec, checkGuard) {
				return false
			}
		}
		return true
	}

	var (
		failed atomic.Bool
		wg     sync.WaitGroup
	)
	runChunk := func(start, end int) {
		var st syscall.Stat_t
		for i := start; i < end; i++ {
			if failed.Load() {
				return
			}
			if !verifyGitFingerprintEntryAt(dirfd, &entries[i], &st, cutoffSec, cutoffNsec, checkGuard) {
				failed.Store(true)
				return
			}
		}
	}

	wg.Add(workers - 1)
	for w := 1; w < workers; w++ {
		start := (w * n) / workers
		end := ((w + 1) * n) / workers
		go func(s, e int) {
			defer wg.Done()
			runChunk(s, e)
		}(start, end)
	}

	runChunk(0, n/workers)
	wg.Wait()
	return !failed.Load()
}

func (fp *gitValidationFingerprint) verifyFinalized(now time.Time, guardWindow time.Duration) bool {
	checkGuard := guardWindow > 0
	var cutoffSec, cutoffNsec int64
	if checkGuard {
		cutoff := now.Add(-guardWindow)
		cutoffSec = cutoff.Unix()
		cutoffNsec = int64(cutoff.Nanosecond())
	}

	var parentSt syscall.Stat_t
	for i := range fp.verifyGroups {
		group := &fp.verifyGroups[i]
		fd, errno := openGitCacheDirNul(group.parent.cpath)
		if errno != 0 {
			return false
		}
		err := fstatGitCacheFD(fd, &parentSt)
		if err != nil || !gitFingerprintMatchesStat(&group.parent, &parentSt, cutoffSec, cutoffNsec, checkGuard) {
			_ = syscall.Close(fd)
			return false
		}
		ok := verifyGitFingerprintSliceAt(fd, group.children, cutoffSec, cutoffNsec, checkGuard)
		_ = syscall.Close(fd)
		if !ok {
			return false
		}
	}

	if len(fp.verifyUngrouped) > 0 {
		if !verifyGitFingerprintSliceAt(linuxGitCacheAtFDCWD, fp.verifyUngrouped, cutoffSec, cutoffNsec, checkGuard) {
			return false
		}
	}
	return true
}
