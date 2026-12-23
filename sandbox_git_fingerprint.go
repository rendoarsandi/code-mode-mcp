package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	maxGlobalGitValidationFingerprintPaths = 4096
	gitValidationTimestampGuardWindow      = 2 * time.Second
)

type gitFingerprintKind uint8

const (
	gitFingerprintFile gitFingerprintKind = iota
	gitFingerprintDir
	gitFingerprintAbsent
)

type gitFingerprintEntry struct {
	path      string
	kind      gitFingerprintKind
	mode      fs.FileMode
	size      int64
	modTime   time.Time
	dev       uint64
	ino       uint64
	hasDevIno bool
}

type gitValidationFingerprint struct {
	entries    []gitFingerprintEntry
	seen       map[string]struct{}
	maxModTime time.Time
	overflow   bool
	maxPaths   int
}

func newGitValidationFingerprint(maxPaths int) *gitValidationFingerprint {
	if maxPaths <= 0 {
		maxPaths = maxGlobalGitValidationFingerprintPaths
	}
	return &gitValidationFingerprint{
		seen:     make(map[string]struct{}, 64),
		maxPaths: maxPaths,
	}
}

func fileStatDevIno(info fs.FileInfo) (dev uint64, ino uint64, ok bool) {
	if info == nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

func isWithinTimestampGuardWindow(modTime, now time.Time, window time.Duration) bool {
	if window <= 0 || modTime.IsZero() {
		return false
	}
	return now.Sub(modTime) < window
}

func (fp *gitValidationFingerprint) markUncacheable() {
	if fp == nil {
		return
	}
	fp.overflow = true
	fp.entries = nil
	fp.seen = nil
}

func (fp *gitValidationFingerprint) addEntry(entry gitFingerprintEntry) {
	if fp == nil || fp.overflow || entry.path == "" {
		return
	}
	cleanPath := filepath.Clean(entry.path)
	if _, exists := fp.seen[cleanPath]; exists {
		return
	}
	if len(fp.entries) >= fp.maxPaths {
		fp.markUncacheable()
		return
	}
	entry.path = cleanPath
	fp.seen[cleanPath] = struct{}{}
	fp.entries = append(fp.entries, entry)
	if entry.kind != gitFingerprintAbsent && (fp.maxModTime.IsZero() || entry.modTime.After(fp.maxModTime)) {
		fp.maxModTime = entry.modTime
	}
}

func (fp *gitValidationFingerprint) recordFile(path string, info fs.FileInfo) {
	if fp == nil || fp.overflow || info == nil || path == "" {
		return
	}
	dev, ino, hasDevIno := fileStatDevIno(info)
	fp.addEntry(gitFingerprintEntry{
		path:      path,
		kind:      gitFingerprintFile,
		mode:      info.Mode(),
		size:      info.Size(),
		modTime:   info.ModTime(),
		dev:       dev,
		ino:       ino,
		hasDevIno: hasDevIno,
	})
}

func (fp *gitValidationFingerprint) recordDir(path string, info fs.FileInfo) {
	if fp == nil || fp.overflow || info == nil || path == "" {
		return
	}
	dev, ino, hasDevIno := fileStatDevIno(info)
	fp.addEntry(gitFingerprintEntry{
		path:      path,
		kind:      gitFingerprintDir,
		mode:      info.Mode(),
		modTime:   info.ModTime(),
		dev:       dev,
		ino:       ino,
		hasDevIno: hasDevIno,
	})
}

func (fp *gitValidationFingerprint) recordPathInfo(path string, info fs.FileInfo) {
	if fp == nil || fp.overflow || info == nil || path == "" {
		return
	}
	if info.IsDir() {
		fp.recordDir(path, info)
		return
	}
	fp.recordFile(path, info)
}

func (fp *gitValidationFingerprint) recordLstat(path string) {
	if fp == nil || fp.overflow || path == "" {
		return
	}
	cleanPath := filepath.Clean(path)
	if _, exists := fp.seen[cleanPath]; exists {
		return
	}
	info, err := os.Lstat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fp.recordAbsent(cleanPath)
		}
		return
	}
	fp.recordPathInfo(cleanPath, info)
}

func (fp *gitValidationFingerprint) recordAbsent(path string) {
	if fp == nil || fp.overflow || path == "" {
		return
	}
	fp.addEntry(gitFingerprintEntry{
		path: path,
		kind: gitFingerprintAbsent,
	})
}

func (fp *gitValidationFingerprint) finalize() {
	// Keep fp.seen populated for O(depth) tracksPath lookups during scoped
	// write invalidation; fp.seen is already bounded by fp.maxPaths.
}

func (fp *gitValidationFingerprint) tracksPath(path string) bool {
	if fp == nil || fp.overflow || path == "" || len(fp.seen) == 0 {
		return false
	}
	cur := filepath.Clean(path)
	for {
		if _, ok := fp.seen[cur]; ok {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func (fp *gitValidationFingerprint) cacheable(now time.Time, guardWindow time.Duration) bool {
	if fp == nil || fp.overflow || len(fp.entries) == 0 {
		return false
	}
	if !fp.maxModTime.IsZero() && isWithinTimestampGuardWindow(fp.maxModTime, now, guardWindow) {
		return false
	}
	return true
}

func (fp *gitValidationFingerprint) verify(now time.Time, guardWindow time.Duration) bool {
	if fp == nil || fp.overflow || len(fp.entries) == 0 {
		return false
	}
	for _, entry := range fp.entries {
		info, err := os.Lstat(entry.path)
		if entry.kind == gitFingerprintAbsent {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false
		}
		if err != nil {
			return false
		}
		if info.Mode() != entry.mode {
			return false
		}
		if !info.ModTime().Equal(entry.modTime) {
			return false
		}
		if entry.kind == gitFingerprintFile && info.Size() != entry.size {
			return false
		}
		if entry.hasDevIno {
			dev, ino, ok := fileStatDevIno(info)
			if !ok || dev != entry.dev || ino != entry.ino {
				return false
			}
		}
		if isWithinTimestampGuardWindow(info.ModTime(), now, guardWindow) {
			return false
		}
	}
	return true
}
