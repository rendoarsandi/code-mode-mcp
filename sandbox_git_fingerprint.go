package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

type gitFingerprintDirectEntry struct {
	pathNul []byte
	entry   gitFingerprintEntry
}

type gitFingerprintChildEntry struct {
	nameNul []byte
	entry   gitFingerprintEntry
}

type gitFingerprintDirGroup struct {
	dirPathNul      []byte
	children        []gitFingerprintChildEntry
	parentDev       uint64
	parentIno       uint64
	hasParentDevIno bool
	allAbsent       bool
}

type gitValidationFingerprint struct {
	entries          []gitFingerprintEntry
	seen             map[string]struct{}
	directEntries    []gitFingerprintDirectEntry
	dirGroups        []gitFingerprintDirGroup
	maxModTime       time.Time
	overflow         bool
	finalized        bool
	fastPathDisabled bool
	maxPaths         int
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
	fp.directEntries = nil
	fp.dirGroups = nil
	fp.finalized = false
	fp.fastPathDisabled = false
}

func (fp *gitValidationFingerprint) hasSeen(path string) bool {
	if fp == nil || fp.overflow || path == "" {
		return false
	}
	_, exists := fp.seen[filepath.Clean(path)]
	return exists
}

func (fp *gitValidationFingerprint) merge(other *gitValidationFingerprint) {
	if fp == nil || fp.overflow || other == nil {
		return
	}
	if other.overflow {
		fp.markUncacheable()
		return
	}
	for _, entry := range other.entries {
		fp.addEntry(entry)
		if fp.overflow {
			return
		}
	}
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
	if fp.finalized {
		fp.directEntries = nil
		fp.dirGroups = nil
		fp.finalized = false
		fp.fastPathDisabled = false
	}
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

// recordResolvedPath fingerprints rawPath together with its resolved canonicalPath.
// When rawPath has no symlinks (cleanRaw == cleanCanon), it records only cleanRaw.
// When rawPath is a direct single-hop leaf symlink whose parent directory and target
// are both canonical, it records both the symlink itself and cleanCanon. Multi-hop
// symlink chains, intermediate symlink directories, or TOCTOU mismatches fail closed
// by marking the fingerprint uncacheable.
func (fp *gitValidationFingerprint) recordResolvedPath(rawPath, canonicalPath string) {
	if fp == nil || fp.overflow || rawPath == "" {
		return
	}
	if canonicalPath == "" {
		fp.markUncacheable()
		return
	}
	cleanRaw := filepath.Clean(rawPath)
	cleanCanon := filepath.Clean(canonicalPath)
	if cleanRaw == cleanCanon {
		fp.recordLstat(cleanRaw)
		return
	}
	parent := filepath.Dir(cleanRaw)
	parentCanon, err := filepath.EvalSymlinks(parent)
	if err != nil || parentCanon != parent {
		fp.markUncacheable()
		return
	}
	info, err := os.Lstat(cleanRaw)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		fp.markUncacheable()
		return
	}
	linkDest, err := os.Readlink(cleanRaw)
	if err != nil {
		fp.markUncacheable()
		return
	}
	if !filepath.IsAbs(linkDest) {
		linkDest = filepath.Join(parent, linkDest)
	}
	if filepath.Clean(linkDest) != cleanCanon {
		fp.markUncacheable()
		return
	}
	fp.recordPathInfo(cleanRaw, info)
	fp.recordLstat(cleanCanon)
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
	if fp == nil || fp.overflow || len(fp.entries) == 0 {
		if fp != nil {
			fp.directEntries = nil
			fp.dirGroups = nil
			fp.finalized = false
			fp.fastPathDisabled = false
		}
		return
	}

	type devIno struct {
		dev uint64
		ino uint64
	}
	parentMeta := make(map[string]devIno, 16)
	for i := range fp.entries {
		e := &fp.entries[i]
		if e.kind == gitFingerprintDir && e.hasDevIno {
			parentMeta[e.path] = devIno{dev: e.dev, ino: e.ino}
		}
	}

	type rawDirBucket struct {
		parent  string
		indices []int
	}
	buckets := make([]rawDirBucket, 0, 16)
	bucketIdx := make(map[string]int, 16)
	directIndices := make([]int, 0, 8)

	for i := range fp.entries {
		p := fp.entries[i].path
		if strings.IndexByte(p, 0) >= 0 {
			fp.directEntries = nil
			fp.dirGroups = nil
			fp.finalized = true
			fp.fastPathDisabled = true
			return
		}
		parent := filepath.Dir(p)
		base := filepath.Base(p)
		if parent == p || base == "" || base == "." || base == "/" || base == ".." {
			directIndices = append(directIndices, i)
			continue
		}
		if idx, ok := bucketIdx[parent]; ok {
			buckets[idx].indices = append(buckets[idx].indices, i)
		} else {
			bucketIdx[parent] = len(buckets)
			buckets = append(buckets, rawDirBucket{
				parent:  parent,
				indices: []int{i},
			})
		}
	}

	numDirect := len(directIndices)
	numGroups := 0
	numChildren := 0
	arenaBytes := 0
	for _, idx := range directIndices {
		arenaBytes += len(fp.entries[idx].path) + 1
	}
	for i := range buckets {
		b := &buckets[i]
		if len(b.indices) == 1 {
			numDirect++
			arenaBytes += len(fp.entries[b.indices[0]].path) + 1
		} else {
			numGroups++
			numChildren += len(b.indices)
			arenaBytes += len(b.parent) + 1
			for _, idx := range b.indices {
				arenaBytes += len(filepath.Base(fp.entries[idx].path)) + 1
			}
		}
	}

	arena := make([]byte, 0, arenaBytes)
	appendNul := func(s string) []byte {
		start := len(arena)
		arena = append(arena, s...)
		arena = append(arena, 0)
		return arena[start:len(arena):len(arena)]
	}

	directEntries := make([]gitFingerprintDirectEntry, 0, numDirect)
	for _, idx := range directIndices {
		e := fp.entries[idx]
		directEntries = append(directEntries, gitFingerprintDirectEntry{
			pathNul: appendNul(e.path),
			entry:   e,
		})
	}

	dirGroups := make([]gitFingerprintDirGroup, 0, numGroups)
	allChildren := make([]gitFingerprintChildEntry, 0, numChildren)

	for i := range buckets {
		b := &buckets[i]
		if len(b.indices) == 1 {
			e := fp.entries[b.indices[0]]
			directEntries = append(directEntries, gitFingerprintDirectEntry{
				pathNul: appendNul(e.path),
				entry:   e,
			})
			continue
		}

		childStart := len(allChildren)
		allAbsent := true
		for _, idx := range b.indices {
			e := fp.entries[idx]
			if e.kind != gitFingerprintAbsent {
				allAbsent = false
			}
			allChildren = append(allChildren, gitFingerprintChildEntry{
				nameNul: appendNul(filepath.Base(e.path)),
				entry:   e,
			})
		}

		group := gitFingerprintDirGroup{
			dirPathNul: appendNul(b.parent),
			children:   allChildren[childStart:len(allChildren):len(allChildren)],
			allAbsent:  allAbsent,
		}
		if pm, ok := parentMeta[b.parent]; ok {
			group.parentDev = pm.dev
			group.parentIno = pm.ino
			group.hasParentDevIno = true
		}
		dirGroups = append(dirGroups, group)
	}

	fp.directEntries = directEntries
	fp.dirGroups = dirGroups
	fp.finalized = true
	fp.fastPathDisabled = false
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
	if fp.finalized && !fp.fastPathDisabled {
		return fp.verifyFast(now, guardWindow)
	}
	return fp.verifyPortable(now, guardWindow)
}

func (fp *gitValidationFingerprint) verifyPortable(now time.Time, guardWindow time.Duration) bool {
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
