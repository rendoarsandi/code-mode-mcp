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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	gitContainmentGetdentsBufSize = 32 * 1024
	gitObjectsMaxWorkers          = 8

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

var gitHexFanoutNames = func() [256]string {
	var names [256]string
	const hexDigits = "0123456789abcdef"
	for i := range 256 {
		names[i] = string([]byte{hexDigits[i>>4], hexDigits[i&0xf]})
	}
	return names
}()

func hexNibbleLower(b byte) (int, bool) {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0'), true
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10, true
	default:
		return 0, false
	}
}

func canonicalGitObjectsCandidateName(nameBytes []byte) (string, bool) {
	switch len(nameBytes) {
	case 2:
		if hi, ok := hexNibbleLower(nameBytes[0]); ok {
			if lo, ok := hexNibbleLower(nameBytes[1]); ok {
				return gitHexFanoutNames[(hi<<4)|lo], true
			}
		}
		if isHexDigit(nameBytes[0]) && isHexDigit(nameBytes[1]) {
			return string(nameBytes), true
		}
	case 4:
		if nameBytes[0] == 'p' && nameBytes[1] == 'a' && nameBytes[2] == 'c' && nameBytes[3] == 'k' {
			return "pack", true
		}
		if nameBytes[0] == 'i' && nameBytes[1] == 'n' && nameBytes[2] == 'f' && nameBytes[3] == 'o' {
			return "info", true
		}
	}
	return "", false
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
	const flags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	for {
		fd, err := syscall.Open(dirPath, flags, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func openatDirNoFollowWithEINTR(dirfd int, name string, scratch *[256]byte) (int, error) {
	const flags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	if scratch != nil && len(name) > 0 && len(name) < len(scratch) && strings.IndexByte(name, 0) < 0 {
		copy(scratch[:], name)
		scratch[len(name)] = 0
		for {
			r1, _, errno := syscall.Syscall6(
				syscall.SYS_OPENAT,
				uintptr(dirfd),
				uintptr(unsafe.Pointer(&scratch[0])),
				uintptr(flags),
				0,
				0,
				0,
			)
			runtime.KeepAlive(scratch)
			if errno == syscall.EINTR {
				continue
			}
			if errno != 0 {
				return -1, errno
			}
			return int(r1), nil
		}
	}
	for {
		fd, err := syscall.Openat(dirfd, name, flags, 0)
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

func dirFingerprintEntryFromStat(path string, st *syscall.Stat_t) gitFingerprintEntry {
	return gitFingerprintEntry{
		path:      path,
		kind:      gitFingerprintDir,
		mode:      fileModeFromStat(st.Mode),
		modTime:   time.Unix(st.Mtim.Unix()),
		dev:       uint64(st.Dev),
		ino:       uint64(st.Ino),
		hasDevIno: true,
	}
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
	return scanGitContainmentDirEntriesWithCounter(ctx, dirPath, label, gitEntryCounter{seq: visitedEntries}, maxEntries, fn)
}

func scanGitContainmentDirEntriesWithCounter(ctx context.Context, dirPath, label string, counter gitEntryCounter, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	fd, err := openDirWithEINTR(dirPath)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
	}
	defer func() { _ = syscall.Close(fd) }()

	bufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer gitContainmentGetdentsBufPool.Put(bufPtr)

	return scanGitContainmentDirFD(ctx, fd, dirPath, label, counter, maxEntries, buf, fn)
}

func scanGitContainmentDirFD(ctx context.Context, fd int, dirPath, label string, counter gitEntryCounter, maxEntries int, buf []byte, fn func(name string, knownType fs.FileMode) error) error {
	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if maxEntries > 0 {
			if counter.active() && counter.load() > maxEntries {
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
		if err := parseLinuxGitContainmentDirentsWithCounter(buf[:n], dirPath, label, &seenInDir, counter, maxEntries, fn); err != nil {
			return err
		}
	}
}

func parseLinuxGitContainmentDirents(buf []byte, dirPath, label string, seenInDir, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	return parseLinuxGitContainmentDirentsWithCounter(buf, dirPath, label, seenInDir, gitEntryCounter{seq: visitedEntries}, maxEntries, fn)
}

func parseLinuxGitContainmentDirentsWithCounter(buf []byte, dirPath, label string, seenInDir *int, counter gitEntryCounter, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	localReg := 0
	baseCount := 0
	if counter.shared != nil && maxEntries > 0 {
		baseCount = counter.load()
	}
	flushReg := func() error {
		if localReg == 0 {
			return nil
		}
		total := counter.add(localReg)
		localReg = 0
		if maxEntries > 0 && total > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
		}
		if counter.shared != nil && maxEntries > 0 {
			baseCount = total
		}
		return nil
	}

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
				if err := flushReg(); err != nil {
					return err
				}
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
		}

		if dtype == syscall.DT_REG {
			if counter.shared != nil {
				localReg++
				if maxEntries > 0 && baseCount+localReg > maxEntries {
					return flushReg()
				}
			} else if counter.seq != nil {
				*counter.seq++
				if maxEntries > 0 && *counter.seq > maxEntries {
					return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
				}
			}
			continue
		}

		if err := flushReg(); err != nil {
			return err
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
	return flushReg()
}

type gitObjectsCandidate struct {
	name  string
	dtype uint8
}

type gitObjectsWorkerState struct {
	fpEntries           []gitFingerprintEntry
	visitedDirs         []string
	fallbackVisitedDirs map[string]bool
	fallbackFP          *gitValidationFingerprint
	openatScratch       [256]byte
	statBuf             syscall.Stat_t
}

func (w *gitObjectsWorkerState) ensureFallbackVisitedDirs() map[string]bool {
	if w.fallbackVisitedDirs == nil {
		w.fallbackVisitedDirs = make(map[string]bool, 8)
	}
	return w.fallbackVisitedDirs
}

func (w *gitObjectsWorkerState) ensureFallbackFP(parentFP *gitValidationFingerprint) *gitValidationFingerprint {
	if parentFP == nil || parentFP.overflow {
		return nil
	}
	if w.fallbackFP == nil {
		w.fallbackFP = newGitValidationFingerprint(parentFP.maxPaths)
	}
	return w.fallbackFP
}

func joinCleanChildPath(cleanParent, name string) string {
	if cleanParent == "/" {
		return "/" + name
	}
	return cleanParent + "/" + name
}

func readGitObjectsCandidates(ctx context.Context, parentFD int, cleanObjects string, maxEntries int, buf []byte) ([]gitObjectsCandidate, error) {
	candidates := make([]gitObjectsCandidate, 0, 16)
	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		n, rerr := getdentsWithEINTR(parentFD, buf)
		if rerr != nil {
			if errors.Is(rerr, syscall.ENOENT) {
				return candidates, nil
			}
			return nil, fmt.Errorf("failed to read git objects directory %q: %w", cleanObjects, rerr)
		}
		if n <= 0 {
			return candidates, nil
		}
		recBuf := buf[:n]
		for off := 0; off < len(recBuf); {
			if len(recBuf)-off < linuxDirentNameOffset {
				return nil, fmt.Errorf("failed to read git objects directory %q: truncated dirent header", cleanObjects)
			}
			rec := recBuf[off:]
			reclen := int(binary.NativeEndian.Uint16(rec[linuxDirentReclenOffset:]))
			if reclen < linuxDirentNameOffset || off+reclen > len(recBuf) {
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

			if name, ok := canonicalGitObjectsCandidateName(nameBytes); ok {
				candidates = append(candidates, gitObjectsCandidate{
					name:  name,
					dtype: dtype,
				})
			}
		}
	}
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
	parentFD, err := openDirNoFollowWithEINTR(cleanObjects)
	if err != nil {
		switch {
		case errors.Is(err, syscall.ENOENT):
			if fp != nil {
				fp.recordAbsent(cleanObjects)
			}
			return nil
		case errors.Is(err, syscall.ENOTDIR):
			return fmt.Errorf("git objects path %q is not a directory", objectsDir)
		case errors.Is(err, syscall.ELOOP):
			return validateGitObjectsDirEntriesPortable(ctx, objectsDir, boundary, visitedEntries, maxEntries, visitedDirs, fp)
		default:
			return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
		}
	}
	defer func() { _ = syscall.Close(parentFD) }()

	recordFP := fp != nil && !fp.overflow
	if recordFP {
		var parentStat syscall.Stat_t
		if ferr := fstatWithEINTR(parentFD, &parentStat); ferr == nil {
			fp.addEntry(dirFingerprintEntryFromStat(cleanObjects, &parentStat))
			recordFP = !fp.overflow
		}
	}

	bufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
	candidates, err := readGitObjectsCandidates(ctx, parentFD, cleanObjects, maxEntries, *bufPtr)
	gitContainmentGetdentsBufPool.Put(bufPtr)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	var sharedVisited atomic.Int64
	counter := gitEntryCounter{}
	if visitedEntries != nil {
		sharedVisited.Store(int64(*visitedEntries))
		counter.shared = &sharedVisited
	}

	processCandidate := func(wctx context.Context, w *gitObjectsWorkerState, buf []byte, cand gitObjectsCandidate) error {
		if wctx != nil {
			if err := wctx.Err(); err != nil {
				return err
			}
		}
		childPath := joinCleanChildPath(cleanObjects, cand.name)

		switch cand.dtype {
		case syscall.DT_REG:
			if counter.active() {
				total := counter.add(1)
				if maxEntries > 0 && total > maxEntries {
					return fmt.Errorf("git objects path entry count exceeds limit (%d) at %q", maxEntries, childPath)
				}
			}
			return nil
		case syscall.DT_LNK:
			return validateGitPathContainmentWithState(
				wctx, childPath, fs.ModeSymlink, boundary, "git objects path",
				0, maxGitMetadataWalkDepth, counter, maxEntries,
				visitedDirs, w.ensureFallbackVisitedDirs(), w.ensureFallbackFP(fp),
			)
		case syscall.DT_DIR:
			childFD, oerr := openatDirNoFollowWithEINTR(parentFD, cand.name, &w.openatScratch)
			if oerr != nil {
				if errors.Is(oerr, syscall.ELOOP) || errors.Is(oerr, syscall.ENOTDIR) {
					return validateGitPathContainmentWithState(
						wctx, childPath, 0, boundary, "git objects path",
						0, maxGitMetadataWalkDepth, counter, maxEntries,
						visitedDirs, w.ensureFallbackVisitedDirs(), w.ensureFallbackFP(fp),
					)
				}
				if errors.Is(oerr, syscall.ENOENT) {
					if counter.active() {
						total := counter.add(1)
						if maxEntries > 0 && total > maxEntries {
							return fmt.Errorf("git objects path entry count exceeds limit (%d) at %q", maxEntries, childPath)
						}
					}
					return nil
				}
				return fmt.Errorf("failed to read git objects path directory %q: %w", childPath, oerr)
			}
			defer func() { _ = syscall.Close(childFD) }()

			if counter.active() {
				total := counter.add(1)
				if maxEntries > 0 && total > maxEntries {
					return fmt.Errorf("git objects path entry count exceeds limit (%d) at %q", maxEntries, childPath)
				}
			}

			if visitedDirs != nil && visitedDirs[childPath] {
				return nil
			}
			if w.fallbackVisitedDirs != nil && w.fallbackVisitedDirs[childPath] {
				return nil
			}
			if visitedDirs != nil {
				w.visitedDirs = append(w.visitedDirs, childPath)
			}
			if 1 > maxGitMetadataWalkDepth {
				return fmt.Errorf("git objects path directory depth exceeds limit (%d) at %q", maxGitMetadataWalkDepth, childPath)
			}

			if recordFP {
				if ferr := fstatWithEINTR(childFD, &w.statBuf); ferr == nil {
					w.fpEntries = append(w.fpEntries, dirFingerprintEntryFromStat(childPath, &w.statBuf))
				}
			}

			return scanGitContainmentDirFD(wctx, childFD, childPath, "git objects path", counter, maxEntries, buf, func(name string, knownType fs.FileMode) error {
				nestedPath := joinCleanChildPath(childPath, name)
				return validateGitPathContainmentWithState(
					wctx, nestedPath, knownType, boundary, "git objects path",
					1, maxGitMetadataWalkDepth, counter, maxEntries,
					visitedDirs, w.ensureFallbackVisitedDirs(), w.ensureFallbackFP(fp),
				)
			})
		default:
			// DT_UNKNOWN, DT_FIFO, DT_SOCK, DT_CHR, DT_BLK, etc.: never open directly;
			// fall back to Lstat-based validation.
			return validateGitPathContainmentWithState(
				wctx, childPath, 0, boundary, "git objects path",
				0, maxGitMetadataWalkDepth, counter, maxEntries,
				visitedDirs, w.ensureFallbackVisitedDirs(), w.ensureFallbackFP(fp),
			)
		}
	}

	workers := min(runtime.GOMAXPROCS(0), gitObjectsMaxWorkers, len(candidates))
	if workers <= 1 {
		var w gitObjectsWorkerState
		wBufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
		wBuf := *wBufPtr
		defer gitContainmentGetdentsBufPool.Put(wBufPtr)

		var runErr error
		for _, cand := range candidates {
			if err := processCandidate(ctx, &w, wBuf, cand); err != nil {
				runErr = err
				break
			}
		}
		if visitedEntries != nil {
			*visitedEntries = int(sharedVisited.Load())
		}
		if runErr != nil {
			return runErr
		}
		mergeGitObjectsWorkerState(&w, visitedDirs, fp)
		return nil
	}

	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	workerCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	states := make([]gitObjectsWorkerState, workers)
	var nextIdx atomic.Int64
	var firstErrMu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		firstErrMu.Unlock()
		cancel()
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for workerID := range workers {
		go func(id int) {
			defer wg.Done()
			w := &states[id]
			wBufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
			wBuf := *wBufPtr
			defer gitContainmentGetdentsBufPool.Put(wBufPtr)

			for {
				if workerCtx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(candidates) {
					return
				}
				if err := processCandidate(workerCtx, w, wBuf, candidates[idx]); err != nil {
					recordErr(err)
					return
				}
			}
		}(workerID)
	}
	wg.Wait()

	if visitedEntries != nil {
		*visitedEntries = int(sharedVisited.Load())
	}
	if firstErr != nil {
		return firstErr
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	for i := range states {
		mergeGitObjectsWorkerState(&states[i], visitedDirs, fp)
	}
	return nil
}

func mergeGitObjectsWorkerState(w *gitObjectsWorkerState, visitedDirs map[string]bool, fp *gitValidationFingerprint) {
	if visitedDirs != nil {
		for _, d := range w.visitedDirs {
			visitedDirs[d] = true
		}
		for d := range w.fallbackVisitedDirs {
			visitedDirs[d] = true
		}
	}
	if fp != nil && !fp.overflow {
		for _, e := range w.fpEntries {
			fp.addEntry(e)
		}
		if w.fallbackFP != nil {
			if w.fallbackFP.overflow {
				fp.markUncacheable()
			} else {
				for _, e := range w.fallbackFP.entries {
					fp.addEntry(e)
				}
			}
		}
	}
}
