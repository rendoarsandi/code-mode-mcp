//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"code-mode-mcp/internal/safepath"
)

const (
	gitContainmentGetdentsBufSize = 32 * 1024

	linuxDirentInoOffset    = int(unsafe.Offsetof(syscall.Dirent{}.Ino))
	linuxDirentReclenOffset = int(unsafe.Offsetof(syscall.Dirent{}.Reclen))
	linuxDirentTypeOffset   = int(unsafe.Offsetof(syscall.Dirent{}.Type))
	linuxDirentNameOffset   = int(unsafe.Offsetof(syscall.Dirent{}.Name))
)

var gitContainmentGetdentsBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, gitContainmentGetdentsBufSize)
		return &b
	},
}

func openDirWithEINTR(dirPath string) (int, error) {
	for {
		fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func openDirNoFollowWithEINTR(dirPath string) (int, error) {
	for {
		fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func openatDirNoFollowWithEINTR(dirFD int, name string) (int, error) {
	for {
		fd, err := syscall.Openat(dirFD, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			return fd, err
		}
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

func (fp *gitValidationFingerprint) recordDirStat(path string, st *syscall.Stat_t) {
	if fp == nil || fp.overflow || st == nil || path == "" {
		return
	}
	fp.addEntry(gitFingerprintEntry{
		path:      path,
		kind:      gitFingerprintDir,
		mode:      fileModeFromStat(uint32(st.Mode)),
		modTime:   time.Unix(st.Mtim.Unix()),
		dev:       uint64(st.Dev),
		ino:       uint64(st.Ino),
		hasDevIno: true,
	})
}

func getdentsWithEINTR(fd int, buf []byte) (int, error) {
	for {
		n, err := syscall.Getdents(fd, buf)
		if err != syscall.EINTR {
			return n, err
		}
	}
}

func scanGitContainmentDirEntries(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	state := gitContainmentWalkState{
		visitedEntries: visitedEntries,
		maxEntries:     maxEntries,
	}
	return scanGitContainmentDirEntriesState(ctx, dirPath, label, &state, nil, fn)
}

func scanGitContainmentDirEntriesState(ctx context.Context, dirPath, label string, state *gitContainmentWalkState, fp *gitValidationFingerprint, fn func(name string, knownType fs.FileMode) error) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	fd, err := openDirNoFollowWithEINTR(dirPath)
	followedSymlink := false
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			if fp != nil {
				fp.recordAbsent(dirPath)
			}
			return nil
		}
		if errors.Is(err, syscall.ELOOP) {
			fd, err = openDirWithEINTR(dirPath)
			if err != nil {
				if errors.Is(err, syscall.ENOENT) {
					if fp != nil {
						fp.recordAbsent(dirPath)
					}
					return nil
				}
				return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
			}
			followedSymlink = true
		} else {
			return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
		}
	}
	defer func() { _ = syscall.Close(fd) }()

	if fp != nil && !fp.overflow && !fp.hasSeen(dirPath) {
		if followedSymlink {
			fp.recordLstat(dirPath)
		} else {
			var st syscall.Stat_t
			if serr := fstatWithEINTR(fd, &st); serr == nil {
				fp.recordDirStat(dirPath, &st)
			}
		}
	}

	return scanGitContainmentDirFD(ctx, fd, dirPath, label, state, fn)
}

func scanGitContainmentDirFD(ctx context.Context, fd int, dirPath, label string, state *gitContainmentWalkState, fn func(name string, knownType fs.FileMode) error) error {
	bufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer gitContainmentGetdentsBufPool.Put(bufPtr)

	maxEntries := 0
	if state != nil {
		maxEntries = state.maxEntries
	}
	tracking := state.trackingEntries()

	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if maxEntries > 0 {
			if tracking && state.currentEntries() > maxEntries {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
			if seenInDir > maxEntries {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
		}

		n, rerr := getdentsWithEINTR(fd, buf)
		if rerr != nil {
			if errors.Is(rerr, syscall.ENOENT) {
				return nil
			}
			return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, rerr)
		}
		if n <= 0 {
			return nil
		}

		var localVisitedPtr *int
		startVisited := 0
		localVisited := 0
		if tracking {
			startVisited = state.currentEntries()
			localVisited = startVisited
			localVisitedPtr = &localVisited
		}

		err := parseLinuxGitContainmentDirents(buf[:n], dirPath, label, &seenInDir, localVisitedPtr, maxEntries, func(name string, knownType fs.FileMode) error {
			if tracking {
				if delta := localVisited - startVisited; delta > 0 {
					if addErr := state.addEntries(delta, label, dirPath); addErr != nil {
						return addErr
					}
					startVisited = localVisited
				}
			}
			return fn(name, knownType)
		})
		if tracking {
			if delta := localVisited - startVisited; delta > 0 {
				if addErr := state.addEntries(delta, label, dirPath); addErr != nil && err == nil {
					err = addErr
				}
			}
		}
		if err != nil {
			return err
		}
	}
}

func enumerateGitObjectsDirLinux(ctx context.Context, objectsFD int, cleanObjects string, maxEntries int) ([]gitObjectsChildTask, error) {
	bufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer gitContainmentGetdentsBufPool.Put(bufPtr)

	tasks := make([]gitObjectsChildTask, 0, 64)
	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if maxEntries > 0 && seenInDir > maxEntries {
			return nil, fmt.Errorf("git objects entry count exceeds limit (%d) at %q", maxEntries, cleanObjects)
		}

		n, rerr := getdentsWithEINTR(objectsFD, buf)
		if rerr != nil {
			if errors.Is(rerr, syscall.ENOENT) {
				return tasks, nil
			}
			return nil, fmt.Errorf("failed to read git objects directory %q: %w", cleanObjects, rerr)
		}
		if n <= 0 {
			return tasks, nil
		}

		chunk := buf[:n]
		for off := 0; off < len(chunk); {
			if len(chunk)-off < linuxDirentNameOffset {
				return nil, fmt.Errorf("failed to read git objects directory %q: truncated dirent header", cleanObjects)
			}
			rec := chunk[off:]
			reclen := int(binary.NativeEndian.Uint16(rec[linuxDirentReclenOffset:]))
			if reclen < linuxDirentNameOffset || off+reclen > len(chunk) {
				return nil, fmt.Errorf("failed to read git objects directory %q: invalid dirent reclen %d", cleanObjects, reclen)
			}
			ino := binary.NativeEndian.Uint64(rec[linuxDirentInoOffset:])
			dtype := rec[linuxDirentTypeOffset]
			nameBytes := rec[linuxDirentNameOffset:reclen]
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

			seenInDir++
			if maxEntries > 0 && seenInDir > maxEntries {
				return nil, fmt.Errorf("git objects entry count exceeds limit (%d) at %q", maxEntries, cleanObjects)
			}

			var name string
			if len(nameBytes) == 2 && isHexDigit(nameBytes[0]) && isHexDigit(nameBytes[1]) {
				name = string(nameBytes)
			} else if len(nameBytes) == 4 && (string(nameBytes) == "pack" || string(nameBytes) == "info") {
				name = string(nameBytes)
			} else {
				continue
			}

			var knownType fs.FileMode
			switch dtype {
			case syscall.DT_DIR:
				knownType = fs.ModeDir
			case syscall.DT_LNK:
				knownType = fs.ModeSymlink
			default:
				knownType = 0
			}
			tasks = append(tasks, gitObjectsChildTask{
				name:      name,
				knownType: knownType,
			})
		}
	}
}

func validateGitObjectsChildLinux(ctx context.Context, objectsFD int, cleanObjects string, task gitObjectsChildTask, boundary string, state *gitContainmentWalkState, fp *gitValidationFingerprint) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	childPath := filepath.Join(cleanObjects, task.name)
	if task.knownType != fs.ModeDir {
		return validateGitPathContainmentState(ctx, childPath, 0, boundary, "git objects path", 0, maxGitMetadataWalkDepth, state, fp)
	}

	childFD, err := openatDirNoFollowWithEINTR(objectsFD, task.name)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return validateGitPathContainmentState(ctx, childPath, 0, boundary, "git objects path", 0, maxGitMetadataWalkDepth, state, fp)
		}
		return fmt.Errorf("failed to read git objects path directory %q: %w", childPath, err)
	}
	defer func() { _ = syscall.Close(childFD) }()

	if err := state.addEntries(1, "git objects path", childPath); err != nil {
		return err
	}
	cleanChild := filepath.Clean(childPath)
	if state.markDirVisited(cleanChild) {
		return nil
	}
	if 1 > maxGitMetadataWalkDepth {
		return fmt.Errorf("git objects path directory depth exceeds limit (%d) at %q", maxGitMetadataWalkDepth, cleanChild)
	}
	if fp != nil && !fp.overflow && !fp.hasSeen(cleanChild) {
		var st syscall.Stat_t
		if serr := fstatWithEINTR(childFD, &st); serr != nil {
			return fmt.Errorf("failed to stat git objects path %q: %w", cleanChild, serr)
		}
		fp.recordDirStat(cleanChild, &st)
	}
	return scanGitContainmentDirFD(ctx, childFD, cleanChild, "git objects path", state, func(name string, knownType fs.FileMode) error {
		grandChild := filepath.Join(cleanChild, name)
		return validateGitPathContainmentState(ctx, grandChild, knownType, boundary, "git objects path", 1, maxGitMetadataWalkDepth, state, fp)
	})
}

func validateGitObjectsDirEntriesWithLimit(ctx context.Context, objectsDir, boundary string, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || objectsDir == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	cleanObjects := filepath.Clean(objectsDir)
	objectsFD, err := openDirNoFollowWithEINTR(cleanObjects)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			if fp != nil {
				fp.recordAbsent(cleanObjects)
			}
			return nil
		}
		if errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("git objects path %q is not a directory", objectsDir)
		}
		if errors.Is(err, syscall.ELOOP) {
			resolved, rerr := safepath.ResolveCanonicalPath(cleanObjects)
			if rerr != nil {
				return fmt.Errorf("failed to resolve git objects directory %q: %w", objectsDir, rerr)
			}
			if !safepath.IsWithinRoot(boundary, resolved) {
				return fmt.Errorf("git objects directory %q escapes workspace root %q", resolved, boundary)
			}
			if fp != nil {
				fp.recordResolvedPath(cleanObjects, resolved)
			}
			cleanObjects = filepath.Clean(resolved)
			objectsFD, err = openDirNoFollowWithEINTR(cleanObjects)
			if err != nil {
				if errors.Is(err, syscall.ENOENT) {
					return nil
				}
				if errors.Is(err, syscall.ENOTDIR) {
					return fmt.Errorf("git objects path %q is not a directory", objectsDir)
				}
				return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
			}
		} else {
			return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
		}
	}
	defer func() { _ = syscall.Close(objectsFD) }()

	if fp != nil && !fp.overflow && !fp.hasSeen(cleanObjects) {
		var st syscall.Stat_t
		if serr := fstatWithEINTR(objectsFD, &st); serr != nil {
			return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, serr)
		}
		fp.recordDirStat(cleanObjects, &st)
	}

	tasks, err := enumerateGitObjectsDirLinux(ctx, objectsFD, cleanObjects, maxEntries)
	if err != nil {
		return err
	}

	return runGitObjectsFanoutTasks(ctx, tasks, visitedEntries, maxEntries, visitedDirs, fp, func(taskCtx context.Context, task gitObjectsChildTask, state *gitContainmentWalkState, workerFP *gitValidationFingerprint) error {
		return validateGitObjectsChildLinux(taskCtx, objectsFD, cleanObjects, task, boundary, state, workerFP)
	})
}

func parseLinuxGitContainmentDirents(buf []byte, dirPath, label string, seenInDir, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	for off := 0; off < len(buf); {
		if len(buf)-off < linuxDirentNameOffset {
			return fmt.Errorf("failed to read %s directory %q: truncated dirent header", label, dirPath)
		}
		rec := buf[off:]
		reclen := int(binary.NativeEndian.Uint16(rec[linuxDirentReclenOffset:]))
		if reclen < linuxDirentNameOffset || off+reclen > len(buf) {
			return fmt.Errorf("failed to read %s directory %q: invalid dirent reclen %d", label, dirPath, reclen)
		}
		ino := binary.NativeEndian.Uint64(rec[linuxDirentInoOffset:])
		dtype := rec[linuxDirentTypeOffset]
		nameBytes := rec[linuxDirentNameOffset:reclen]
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

		if seenInDir != nil {
			*seenInDir++
			if maxEntries > 0 && *seenInDir > maxEntries {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
		}

		if dtype == syscall.DT_REG {
			if visitedEntries != nil {
				*visitedEntries++
				if maxEntries > 0 && *visitedEntries > maxEntries {
					return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
				}
			}
			continue
		}

		var knownType fs.FileMode
		switch dtype {
		case syscall.DT_DIR:
			knownType = fs.ModeDir
		case syscall.DT_LNK:
			knownType = fs.ModeSymlink
		default:
			// DT_UNKNOWN, DT_FIFO, DT_CHR, DT_BLK, DT_SOCK, etc.: pass 0 so
			// validateGitPathContainmentWithType falls back to os.Lstat.
			knownType = 0
		}

		if err := fn(string(nameBytes), knownType); err != nil {
			return err
		}
	}
	return nil
}
