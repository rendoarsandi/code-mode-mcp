//go:build linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x || 386 || arm)

package main

import (
	"runtime"
	"sync"
	"sync/atomic"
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

const (
	verifyFastParallelMinChildren = 1024
	verifyFastChunkSize           = 256
	verifyFastMaxWorkers          = 8
)

type verifyFastChunk struct {
	fd    int
	group *gitFingerprintDirGroup
	start int
	end   int
}

func verifyDirGroupFast(group *gitFingerprintDirGroup, now time.Time, guardWindow time.Duration, st *syscall.Stat_t) bool {
	fd, errno := openDirNoFollowNul(group.dirPathNul)
	if errno != 0 {
		return group.allAbsent && errno == syscall.ENOENT
	}
	if group.hasParentDevIno {
		if err := fstatWithEINTR(fd, st); err != nil || uint64(st.Dev) != group.parentDev || uint64(st.Ino) != group.parentIno {
			_ = syscall.Close(fd)
			return false
		}
	}
	for j := range group.children {
		child := &group.children[j]
		cerrno := fstatatNoFollowNul(fd, child.nameNul, st)
		if !verifyStatEntry(&child.entry, st, cerrno, now, guardWindow) {
			_ = syscall.Close(fd)
			return false
		}
	}
	_ = syscall.Close(fd)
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

	totalChildren := 0
	for i := range fp.dirGroups {
		totalChildren += len(fp.dirGroups[i].children)
	}
	maxProcs := runtime.GOMAXPROCS(0)
	if totalChildren < verifyFastParallelMinChildren || maxProcs <= 1 {
		for i := range fp.dirGroups {
			if !verifyDirGroupFast(&fp.dirGroups[i], now, guardWindow, &st) {
				return false
			}
		}
		return true
	}

	// Open FDs up front only for large directory groups (> verifyFastChunkSize),
	// capped at <= 15 under maxGlobalGitValidationFingerprintPaths=4096.
	// Small groups are opened and closed lazily per worker so default Linux
	// ulimit -n (1024) is never exhausted on repos with >1000 small directories.
	var openFds []int
	defer func() {
		for _, fd := range openFds {
			_ = syscall.Close(fd)
		}
	}()
	var chunks []verifyFastChunk
	smallGroups := 0
	for i := range fp.dirGroups {
		group := &fp.dirGroups[i]
		if len(group.children) <= verifyFastChunkSize {
			smallGroups++
			continue
		}
		fd, errno := openDirNoFollowNul(group.dirPathNul)
		if errno != 0 {
			if group.allAbsent && errno == syscall.ENOENT {
				continue
			}
			return false
		}
		openFds = append(openFds, fd)
		if group.hasParentDevIno {
			if err := fstatWithEINTR(fd, &st); err != nil || uint64(st.Dev) != group.parentDev || uint64(st.Ino) != group.parentIno {
				return false
			}
		}
		for s := 0; s < len(group.children); s += verifyFastChunkSize {
			e := min(s+verifyFastChunkSize, len(group.children))
			chunks = append(chunks, verifyFastChunk{fd: fd, group: group, start: s, end: e})
		}
	}
	totalWork := len(chunks) + smallGroups
	if totalWork == 0 {
		return true
	}

	workers := min(maxProcs, verifyFastMaxWorkers, totalWork)
	var nextChunk atomic.Int64
	var nextGroup atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			var wst syscall.Stat_t
			for !failed.Load() {
				idx := int(nextChunk.Add(1) - 1)
				if idx >= len(chunks) {
					break
				}
				c := chunks[idx]
				children := c.group.children[c.start:c.end]
				for j := range children {
					child := &children[j]
					cerrno := fstatatNoFollowNul(c.fd, child.nameNul, &wst)
					if !verifyStatEntry(&child.entry, &wst, cerrno, now, guardWindow) {
						failed.Store(true)
						return
					}
				}
			}
			if smallGroups == 0 {
				return
			}
			for !failed.Load() {
				gi := int(nextGroup.Add(1) - 1)
				if gi >= len(fp.dirGroups) {
					return
				}
				group := &fp.dirGroups[gi]
				if len(group.children) > verifyFastChunkSize {
					continue
				}
				if !verifyDirGroupFast(group, now, guardWindow, &wst) {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !failed.Load()
}
