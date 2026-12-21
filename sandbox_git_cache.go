package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"code-mode-mcp/internal/safepath"
)

type gitDirLayoutMask uint8

const (
	gitLayoutHead gitDirLayoutMask = 1 << iota
	gitLayoutConfig
	gitLayoutObjects
	gitLayoutRefs
)

const (
	maxWorkspaceCommonDirScanEntries        = 8192
	maxWorkspaceCommonDirScanDepth          = 32
	maxGlobalWorkspaceCommonDirCacheEntries = 32
	defaultWorkspaceCommonDirCacheTTL       = 5 * time.Second

	maxGlobalGitValidationCacheEntries     = 32
	maxGlobalGitValidationFingerprintPaths = 4096
	gitValidationTimestampGuardWindow      = 2 * time.Second
)

type cachedCommonDirRead struct {
	data []byte
	ok   bool
}

type workspaceCommonDirCache struct {
	root      string
	gitDirs   []string
	truncated bool
}

type workspaceCommonDirCacheKey struct {
	root    string
	scanCap int
}

type globalWorkspaceCommonDirEntry struct {
	result    workspaceCommonDirCache
	createdAt time.Time
}

func currentClockTime(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

type sliceLRUCache[K comparable, V any] struct {
	cap   int
	items map[K]V
	order []K // oldest/LRU at index 0, most-recently-used at end
}

func newSliceLRUCache[K comparable, V any](capacity int) sliceLRUCache[K, V] {
	return sliceLRUCache[K, V]{
		cap:   capacity,
		items: make(map[K]V, capacity),
		order: make([]K, 0, capacity),
	}
}

func (c *sliceLRUCache[K, V]) getLocked(key K) (V, bool) {
	v, ok := c.items[key]
	return v, ok
}

func (c *sliceLRUCache[K, V]) moveToBackLocked(key K) {
	idx := slices.Index(c.order, key)
	if idx < 0 || idx == len(c.order)-1 {
		return
	}
	copy(c.order[idx:], c.order[idx+1:])
	c.order[len(c.order)-1] = key
}

func (c *sliceLRUCache[K, V]) deleteLocked(key K) {
	delete(c.items, key)
	idx := slices.Index(c.order, key)
	if idx < 0 {
		return
	}
	var zero K
	copy(c.order[idx:], c.order[idx+1:])
	c.order[len(c.order)-1] = zero
	c.order = c.order[:len(c.order)-1]
}

func (c *sliceLRUCache[K, V]) putLocked(key K, val V) int64 {
	if _, exists := c.items[key]; exists {
		c.items[key] = val
		c.moveToBackLocked(key)
		return 0
	}
	c.items[key] = val
	c.order = append(c.order, key)
	var evicted int64
	var zero K
	for len(c.order) > c.cap {
		evict := c.order[0]
		copy(c.order, c.order[1:])
		c.order[len(c.order)-1] = zero
		c.order = c.order[:len(c.order)-1]
		delete(c.items, evict)
		evicted++
	}
	return evicted
}

func (c *sliceLRUCache[K, V]) deleteFuncLocked(shouldDelete func(K) bool) {
	if len(c.items) == 0 {
		return
	}
	kept := c.order[:0]
	for _, k := range c.order {
		if shouldDelete(k) {
			delete(c.items, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(c.order[len(kept):])
	c.order = kept
}

func (c *sliceLRUCache[K, V]) deleteEntryFuncLocked(shouldDelete func(K, V) bool) {
	if len(c.items) == 0 {
		return
	}
	kept := c.order[:0]
	for _, k := range c.order {
		if shouldDelete(k, c.items[k]) {
			delete(c.items, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(c.order[len(kept):])
	c.order = kept
}

func (c *sliceLRUCache[K, V]) lenLocked() int {
	return len(c.items)
}

func (c *sliceLRUCache[K, V]) resetLocked() {
	clear(c.items)
	clear(c.order)
	c.order = c.order[:0]
}

type globalWorkspaceCommonDirCache struct {
	mu   sync.Mutex
	ttl  time.Duration
	now  func() time.Time
	lru  sliceLRUCache[workspaceCommonDirCacheKey, globalWorkspaceCommonDirEntry]
	size atomic.Int32
	hits int64
	puts int64
}

func newGlobalWorkspaceCommonDirCache(capacity int, ttl time.Duration) *globalWorkspaceCommonDirCache {
	if capacity <= 0 {
		capacity = maxGlobalWorkspaceCommonDirCacheEntries
	}
	return &globalWorkspaceCommonDirCache{
		ttl: ttl,
		now: time.Now,
		lru: newSliceLRUCache[workspaceCommonDirCacheKey, globalWorkspaceCommonDirEntry](capacity),
	}
}

func (c *globalWorkspaceCommonDirCache) isEmpty() bool {
	return c.size.Load() == 0
}

func (c *globalWorkspaceCommonDirCache) get(key workspaceCommonDirCacheKey) (workspaceCommonDirCache, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.lru.getLocked(key)
	if !ok {
		return workspaceCommonDirCache{}, false
	}
	if c.ttl > 0 && currentClockTime(c.now).Sub(entry.createdAt) >= c.ttl {
		c.lru.deleteLocked(key)
		c.size.Store(int32(c.lru.lenLocked()))
		return workspaceCommonDirCache{}, false
	}
	c.lru.moveToBackLocked(key)
	c.hits++
	return entry.result, true
}

func (c *globalWorkspaceCommonDirCache) put(key workspaceCommonDirCacheKey, res workspaceCommonDirCache) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.putLocked(key, globalWorkspaceCommonDirEntry{result: res, createdAt: currentClockTime(c.now)})
	c.size.Store(int32(c.lru.lenLocked()))
	c.puts++
}

func (c *globalWorkspaceCommonDirCache) invalidateRoot(root string) {
	if root == "" || c.isEmpty() {
		return
	}
	cleanRoot := filepath.Clean(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.deleteFuncLocked(func(k workspaceCommonDirCacheKey) bool {
		return pathsOverlap(cleanRoot, k.root)
	})
	c.size.Store(int32(c.lru.lenLocked()))
}

func (c *globalWorkspaceCommonDirCache) stats() (hits, puts int64, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.puts, c.lru.lenLocked()
}

func (c *globalWorkspaceCommonDirCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.resetLocked()
	c.size.Store(0)
	c.hits = 0
	c.puts = 0
}

var globalWorkspaceCommonDirs = newGlobalWorkspaceCommonDirCache(maxGlobalWorkspaceCommonDirCacheEntries, defaultWorkspaceCommonDirCacheTTL)

type gitValidationCacheKey struct {
	root         string
	boundaryRoot string
}

type gitFingerprintKind uint8

const (
	gitFingerprintFile gitFingerprintKind = iota
	gitFingerprintDir
	gitFingerprintAbsent
)

type gitFingerprintEntry struct {
	path       string
	kind       gitFingerprintKind
	mode       fs.FileMode
	size       int64
	modTime    time.Time
	dev        uint64
	ino        uint64
	hasDevIno  bool
	rawMode    uint32
	mtimeSec   int64
	mtimeNsec  int64
	hasRawStat bool
}

type gitFingerprintCompiledEntry struct {
	kind       gitFingerprintKind
	hasDevIno  bool
	hasRawStat bool
	rawMode    uint32
	mode       fs.FileMode
	size       int64
	mtimeSec   int64
	mtimeNsec  int64
	modTime    time.Time
	dev        uint64
	ino        uint64
	cpath      []byte // NUL-terminated basename (for group child) or full path (for group parent / ungrouped)
}

type gitFingerprintVerifyGroup struct {
	parent   gitFingerprintCompiledEntry
	children []gitFingerprintCompiledEntry
}

type gitValidationFingerprint struct {
	entries         []gitFingerprintEntry
	seen            map[string]struct{}
	maxModTime      time.Time
	overflow        bool
	maxPaths        int
	finalized       bool
	verifyGroups    []gitFingerprintVerifyGroup
	verifyUngrouped []gitFingerprintCompiledEntry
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
	fp.finalized = false
	fp.verifyGroups = nil
	fp.verifyUngrouped = nil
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
		fp.finalized = false
		fp.verifyGroups = nil
		fp.verifyUngrouped = nil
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
	entry := gitFingerprintEntry{
		path:      path,
		kind:      gitFingerprintFile,
		mode:      info.Mode(),
		size:      info.Size(),
		modTime:   info.ModTime(),
		dev:       dev,
		ino:       ino,
		hasDevIno: hasDevIno,
	}
	fillGitFingerprintRawStat(&entry, info)
	fp.addEntry(entry)
}

func (fp *gitValidationFingerprint) recordDir(path string, info fs.FileInfo) {
	if fp == nil || fp.overflow || info == nil || path == "" {
		return
	}
	dev, ino, hasDevIno := fileStatDevIno(info)
	entry := gitFingerprintEntry{
		path:      path,
		kind:      gitFingerprintDir,
		mode:      info.Mode(),
		modTime:   info.ModTime(),
		dev:       dev,
		ino:       ino,
		hasDevIno: hasDevIno,
	}
	fillGitFingerprintRawStat(&entry, info)
	fp.addEntry(entry)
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

func makeCompiledGitFingerprintEntry(src *gitFingerprintEntry, cpath []byte) gitFingerprintCompiledEntry {
	return gitFingerprintCompiledEntry{
		kind:       src.kind,
		hasDevIno:  src.hasDevIno,
		hasRawStat: src.hasRawStat,
		rawMode:    src.rawMode,
		mode:       src.mode,
		size:       src.size,
		mtimeSec:   src.mtimeSec,
		mtimeNsec:  src.mtimeNsec,
		modTime:    src.modTime,
		dev:        src.dev,
		ino:        src.ino,
		cpath:      cpath,
	}
}

func (fp *gitValidationFingerprint) finalize() {
	// Keep fp.seen populated for O(depth) tracksPath lookups during scoped
	// write invalidation; fp.seen is already bounded by fp.maxPaths.
	if fp == nil || fp.overflow || len(fp.entries) == 0 {
		return
	}
	fp.buildVerifyPlan()
}

func (fp *gitValidationFingerprint) buildVerifyPlan() {
	n := len(fp.entries)
	dirIdx := make(map[string]int, n)
	for i := range fp.entries {
		if fp.entries[i].kind == gitFingerprintDir {
			dirIdx[fp.entries[i].path] = i
		}
	}

	parentOf := make([]int, n)
	baseNames := make([]string, n)
	rawChildCount := make([]int, n)
	for i := range fp.entries {
		parentOf[i] = -1
		p := fp.entries[i].path
		if p == "" || strings.IndexByte(p, 0) >= 0 {
			// Invalid path for C-string encoding; fall back to portable verify.
			fp.finalized = false
			fp.verifyGroups = nil
			fp.verifyUngrouped = nil
			return
		}
		parent := filepath.Dir(p)
		if parent == p {
			continue
		}
		if pIdx, ok := dirIdx[parent]; ok && pIdx != i {
			base := filepath.Base(p)
			if base != "" && base != "." && base != ".." && !strings.ContainsRune(base, filepath.Separator) {
				parentOf[i] = pIdx
				baseNames[i] = base
				rawChildCount[pIdx]++
			}
		}
	}

	// Count grouped children for each parent directory, excluding entries that
	// are themselves parents of other entries so each directory is verified once.
	actualChildCount := make([]int, n)
	for i := range fp.entries {
		if rawChildCount[i] == 0 && parentOf[i] >= 0 {
			actualChildCount[parentOf[i]]++
		}
	}

	// Entries whose own actualChildCount == 0 (including dirs whose only
	// children became their own parent groups) can be grouped under their
	// parent if that parent has actualChildCount > 0.
	groupCount := 0
	ungroupedCount := 0
	totalArenaBytes := 0
	for i := range fp.entries {
		switch {
		case actualChildCount[i] > 0:
			groupCount++
			totalArenaBytes += len(fp.entries[i].path) + 1
		case parentOf[i] >= 0 && actualChildCount[parentOf[i]] > 0:
			// Also count promoted child if it previously had rawChildCount > 0.
			if rawChildCount[i] > 0 {
				actualChildCount[parentOf[i]]++
			}
			totalArenaBytes += len(baseNames[i]) + 1
		default:
			ungroupedCount++
			totalArenaBytes += len(fp.entries[i].path) + 1
		}
	}

	arena := make([]byte, 0, totalArenaBytes)
	appendNul := func(s string) []byte {
		start := len(arena)
		arena = append(arena, s...)
		arena = append(arena, 0)
		return arena[start:len(arena):len(arena)]
	}

	groups := make([]gitFingerprintVerifyGroup, 0, groupCount)
	groupSlot := make([]int, n)
	for i := range groupSlot {
		groupSlot[i] = -1
	}
	for i := range fp.entries {
		if actualChildCount[i] > 0 {
			groupSlot[i] = len(groups)
			groups = append(groups, gitFingerprintVerifyGroup{
				parent:   makeCompiledGitFingerprintEntry(&fp.entries[i], appendNul(fp.entries[i].path)),
				children: make([]gitFingerprintCompiledEntry, 0, actualChildCount[i]),
			})
		}
	}

	ungrouped := make([]gitFingerprintCompiledEntry, 0, ungroupedCount)
	for i := range fp.entries {
		if actualChildCount[i] > 0 {
			continue
		}
		if pIdx := parentOf[i]; pIdx >= 0 && groupSlot[pIdx] >= 0 {
			slot := groupSlot[pIdx]
			groups[slot].children = append(groups[slot].children, makeCompiledGitFingerprintEntry(&fp.entries[i], appendNul(baseNames[i])))
			continue
		}
		ungrouped = append(ungrouped, makeCompiledGitFingerprintEntry(&fp.entries[i], appendNul(fp.entries[i].path)))
	}

	fp.verifyGroups = groups
	fp.verifyUngrouped = ungrouped
	fp.finalized = true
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
	if !fp.finalized {
		return fp.verifyPortable(now, guardWindow)
	}
	return fp.verifyFinalized(now, guardWindow)
}

func (fp *gitValidationFingerprint) verifyPortable(now time.Time, guardWindow time.Duration) bool {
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

func cloneGitConfigOverrides(src []gitConfigOverride) []gitConfigOverride {
	if len(src) == 0 {
		return nil
	}
	return slices.Clone(src)
}

type globalGitValidationCacheEntry struct {
	overrides   []gitConfigOverride
	fingerprint *gitValidationFingerprint
}

type globalGitValidationCache struct {
	mu          sync.Mutex
	guardWindow time.Duration
	maxPaths    int
	now         func() time.Time
	lru         sliceLRUCache[gitValidationCacheKey, globalGitValidationCacheEntry]
	size        atomic.Int32
	hits        int64
	misses      int64
	puts        int64
}

func newGlobalGitValidationCache(capacity int, guardWindow time.Duration) *globalGitValidationCache {
	if capacity <= 0 {
		capacity = maxGlobalGitValidationCacheEntries
	}
	return &globalGitValidationCache{
		guardWindow: guardWindow,
		maxPaths:    maxGlobalGitValidationFingerprintPaths,
		now:         time.Now,
		lru:         newSliceLRUCache[gitValidationCacheKey, globalGitValidationCacheEntry](capacity),
	}
}

func (c *globalGitValidationCache) isEmpty() bool {
	return c.size.Load() == 0
}

func (c *globalGitValidationCache) maxFingerprintPaths() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.maxPaths <= 0 {
		return maxGlobalGitValidationFingerprintPaths
	}
	return c.maxPaths
}

func (c *globalGitValidationCache) getVerifiedWithFingerprint(key gitValidationCacheKey) ([]gitConfigOverride, *gitValidationFingerprint, bool) {
	c.mu.Lock()
	entry, ok := c.lru.getLocked(key)
	if !ok {
		c.misses++
		c.mu.Unlock()
		return nil, nil, false
	}
	now := currentClockTime(c.now)
	guardWindow := c.guardWindow
	c.mu.Unlock()

	if !entry.fingerprint.verify(now, guardWindow) {
		c.mu.Lock()
		if cur, exists := c.lru.getLocked(key); exists && cur.fingerprint == entry.fingerprint {
			c.lru.deleteLocked(key)
			c.size.Store(int32(c.lru.lenLocked()))
		}
		c.misses++
		c.mu.Unlock()
		return nil, nil, false
	}

	c.mu.Lock()
	if cur, exists := c.lru.getLocked(key); exists && cur.fingerprint == entry.fingerprint {
		c.lru.moveToBackLocked(key)
	}
	c.hits++
	c.mu.Unlock()
	return cloneGitConfigOverrides(entry.overrides), entry.fingerprint, true
}

func (c *globalGitValidationCache) put(key gitValidationCacheKey, overrides []gitConfigOverride, fp *gitValidationFingerprint) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := currentClockTime(c.now)
	if !fp.cacheable(now, c.guardWindow) {
		return false
	}
	entry := globalGitValidationCacheEntry{
		overrides:   cloneGitConfigOverrides(overrides),
		fingerprint: fp,
	}
	c.lru.putLocked(key, entry)
	c.size.Store(int32(c.lru.lenLocked()))
	c.puts++
	return true
}

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || safepath.IsWithinRoot(a, b) || safepath.IsWithinRoot(b, a)
}

func (c *globalGitValidationCache) invalidateRoots(roots []string) {
	if len(roots) == 0 || c.isEmpty() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lru.lenLocked() == 0 {
		return
	}
	c.lru.deleteFuncLocked(func(k gitValidationCacheKey) bool {
		for _, r := range roots {
			if pathsOverlap(r, k.root) || pathsOverlap(r, k.boundaryRoot) {
				return true
			}
		}
		return false
	})
	c.size.Store(int32(c.lru.lenLocked()))
}

func (c *globalGitValidationCache) invalidatePath(path string) bool {
	if path == "" || c.isEmpty() {
		return false
	}
	cleanPath := filepath.Clean(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	before := c.lru.lenLocked()
	if before == 0 {
		return false
	}
	c.lru.deleteEntryFuncLocked(func(_ gitValidationCacheKey, entry globalGitValidationCacheEntry) bool {
		return entry.fingerprint == nil || entry.fingerprint.overflow || entry.fingerprint.tracksPath(cleanPath)
	})
	after := c.lru.lenLocked()
	c.size.Store(int32(after))
	return after != before
}

func (c *globalGitValidationCache) stats() (hits, misses, puts int64, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.puts, c.lru.lenLocked()
}

func (c *globalGitValidationCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.resetLocked()
	c.size.Store(0)
	c.hits = 0
	c.misses = 0
	c.puts = 0
}

var globalGitValidation = newGlobalGitValidationCache(maxGlobalGitValidationCacheEntries, gitValidationTimestampGuardWindow)

func invalidateCanonicalAndCleanRoots(invalidate func(string), dirs ...string) {
	seen := make([]string, 0, len(dirs)*2)
	emit := func(p string) {
		if p == "" || slices.Contains(seen, p) {
			return
		}
		seen = append(seen, p)
		invalidate(p)
	}
	seenInput := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		cleanDir := filepath.Clean(d)
		if slices.Contains(seenInput, cleanDir) {
			continue
		}
		seenInput = append(seenInput, cleanDir)
		if canonDir, err := safepath.ResolveCanonicalPath(cleanDir); err == nil {
			emit(canonDir)
		}
		emit(cleanDir)
	}
}

func (s *sandbox) canonicalGitBoundaryRoot() string {
	boundary := s.gitBoundaryRoot()
	if boundary == "" {
		return ""
	}
	cleanBoundary := filepath.Clean(boundary)
	if s.realRoot != "" {
		cleanReal := filepath.Clean(s.realRoot)
		if cleanBoundary == cleanReal || (s.root != "" && cleanBoundary == filepath.Clean(s.root)) {
			return cleanReal
		}
	}
	if s.canonGitBoundarySrc == cleanBoundary && s.canonGitBoundary != "" {
		return s.canonGitBoundary
	}
	if canon, err := safepath.ResolveCanonicalPath(cleanBoundary); err == nil {
		s.canonGitBoundarySrc = cleanBoundary
		s.canonGitBoundary = canon
		return canon
	}
	return cleanBoundary
}

func (s *sandbox) collectGlobalGitInvalidationRoots(canonHintDirs, rawHintDirs []string) []string {
	roots := make([]string, 0, 4+len(canonHintDirs)+len(rawHintDirs)*2)
	add := func(p string) {
		if p == "" {
			return
		}
		cp := filepath.Clean(p)
		if !slices.Contains(roots, cp) {
			roots = append(roots, cp)
		}
	}

	var cleanRealRoot string
	if s.realRoot != "" {
		cleanRealRoot = filepath.Clean(s.realRoot)
		add(cleanRealRoot)
		if s.root != "" {
			add(s.root)
		}
	} else if s.root != "" {
		cleanRoot := filepath.Clean(s.root)
		if canonRoot, err := safepath.ResolveCanonicalPath(cleanRoot); err == nil {
			add(canonRoot)
		}
		add(cleanRoot)
	}

	if boundary := s.gitBoundaryRoot(); boundary != "" {
		add(s.canonicalGitBoundaryRoot())
		add(boundary)
	}

	for _, d := range canonHintDirs {
		if d == "" {
			continue
		}
		cp := filepath.Clean(d)
		// If cp is already canonical and within cleanRealRoot, cleanRealRoot
		// already covers all overlapping cache keys.
		if cleanRealRoot != "" && safepath.IsWithinRoot(cleanRealRoot, cp) {
			continue
		}
		add(cp)
	}

	seenRaw := make([]string, 0, len(rawHintDirs))
	for _, d := range rawHintDirs {
		if d == "" {
			continue
		}
		cp := filepath.Clean(d)
		if slices.Contains(seenRaw, cp) {
			continue
		}
		seenRaw = append(seenRaw, cp)
		if slices.Contains(roots, cp) {
			continue
		}
		if canonDir, err := safepath.ResolveCanonicalPath(cp); err == nil {
			add(canonDir)
		}
		add(cp)
	}
	return roots
}

func (s *sandbox) invalidateGlobalWorkspaceCommonDirCache(hintDirs ...string) {
	if globalWorkspaceCommonDirs.isEmpty() {
		return
	}
	if s.workspaceCommonDirs != nil && s.workspaceCommonDirs.root != "" {
		globalWorkspaceCommonDirs.invalidateRoot(s.workspaceCommonDirs.root)
	}
	boundary := s.gitBoundaryRoot()
	if boundary != "" {
		canonBoundary := s.canonicalGitBoundaryRoot()
		globalWorkspaceCommonDirs.invalidateRoot(canonBoundary)
		cleanBoundary := filepath.Clean(boundary)
		if cleanBoundary != canonBoundary {
			globalWorkspaceCommonDirs.invalidateRoot(cleanBoundary)
		}
	}
	invalidateCanonicalAndCleanRoots(globalWorkspaceCommonDirs.invalidateRoot, hintDirs...)
}

func (s *sandbox) invalidateGlobalGitValidationCache(hintDirs ...string) {
	if globalGitValidation.isEmpty() {
		return
	}
	roots := s.collectGlobalGitInvalidationRoots(nil, hintDirs)
	globalGitValidation.invalidateRoots(roots)
}

func (s *sandbox) invalidateGlobalGitValidationCacheCanonical(canonHintDirs ...string) {
	if globalGitValidation.isEmpty() {
		return
	}
	roots := s.collectGlobalGitInvalidationRoots(canonHintDirs, nil)
	globalGitValidation.invalidateRoots(roots)
}

func (s *sandbox) invalidateCommonDirCacheForPath(path string) (lstatChecked bool, isSymlink bool) {
	return s.invalidateCommonDirCacheForPathWithHint(path, false)
}

func (s *sandbox) invalidateCommonDirCacheForPathWithHint(path string, knownRegular bool) (lstatChecked bool, isSymlink bool) {
	if path == "" {
		return false, false
	}
	if s.commonDirDiskCache == nil && s.workspaceCommonDirs == nil && globalWorkspaceCommonDirs.isEmpty() {
		return knownRegular, false
	}
	cp := filepath.Clean(path)
	shouldInvalidate := strings.EqualFold(filepath.Base(cp), "commondir")
	if knownRegular {
		lstatChecked = true
	} else if !shouldInvalidate {
		if info, err := os.Lstat(cp); err == nil {
			lstatChecked = true
			if info.Mode()&os.ModeSymlink != 0 {
				isSymlink = true
				shouldInvalidate = true
			}
		}
	}
	if shouldInvalidate {
		if s.commonDirDiskCache != nil {
			delete(s.commonDirDiskCache, filepath.Dir(cp))
		}
		s.workspaceCommonDirs = nil
		s.invalidateGlobalWorkspaceCommonDirCache(filepath.Dir(cp))
	}
	return lstatChecked, isSymlink
}
