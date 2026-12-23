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

	maxGlobalGitDirProbeCacheEntries = 512
)

type gitDirNegProbeMask uint8

const (
	gitDirNegNoCommonDir gitDirNegProbeMask = 1 << iota
	gitDirNegNoHead
	gitDirNegNoCommonEntries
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

type gitDirProbeStat struct {
	mode      fs.FileMode
	modTime   time.Time
	dev       uint64
	ino       uint64
	hasDevIno bool
}

func (a gitDirProbeStat) equal(b gitDirProbeStat) bool {
	if a.mode != b.mode || !a.modTime.Equal(b.modTime) {
		return false
	}
	if a.hasDevIno || b.hasDevIno {
		if !a.hasDevIno || !b.hasDevIno || a.dev != b.dev || a.ino != b.ino {
			return false
		}
	}
	return true
}

func lstatGitProbeDir(cleanDir string) (gitDirProbeStat, bool) {
	info, err := os.Lstat(cleanDir)
	if err != nil {
		return gitDirProbeStat{}, false
	}
	mode := info.Mode()
	if !mode.IsDir() || mode&os.ModeSymlink != 0 {
		return gitDirProbeStat{}, false
	}
	dev, ino, hasDevIno := fileStatDevIno(info)
	return gitDirProbeStat{
		mode:      mode,
		modTime:   info.ModTime(),
		dev:       dev,
		ino:       ino,
		hasDevIno: hasDevIno,
	}, true
}

type globalGitDirProbeEntry struct {
	stat    gitDirProbeStat
	negMask gitDirNegProbeMask
}

type gitDirProbeLookup struct {
	stat      gitDirProbeStat
	negMask   gitDirNegProbeMask
	hasStat   bool
	cacheable bool
}

type globalGitDirProbeCache struct {
	mu          sync.Mutex
	guardWindow time.Duration
	now         func() time.Time
	lru         sliceLRUCache[string, globalGitDirProbeEntry]
	size        atomic.Int32
	hits        int64
	misses      int64
	puts        int64
}

func newGlobalGitDirProbeCache(capacity int, guardWindow time.Duration) *globalGitDirProbeCache {
	if capacity <= 0 {
		capacity = maxGlobalGitDirProbeCacheEntries
	}
	return &globalGitDirProbeCache{
		guardWindow: guardWindow,
		now:         time.Now,
		lru:         newSliceLRUCache[string, globalGitDirProbeEntry](capacity),
	}
}

func (c *globalGitDirProbeCache) isEmpty() bool {
	return c.size.Load() == 0
}

func (c *globalGitDirProbeCache) lookupVerified(cleanDir string) gitDirProbeLookup {
	if cleanDir == "" {
		return gitDirProbeLookup{}
	}
	stat, ok := lstatGitProbeDir(cleanDir)
	if !ok {
		c.invalidateDir(cleanDir)
		return gitDirProbeLookup{}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := currentClockTime(c.now)
	cacheable := !isWithinTimestampGuardWindow(stat.modTime, now, c.guardWindow)
	if !cacheable {
		if _, exists := c.lru.getLocked(cleanDir); exists {
			c.lru.deleteLocked(cleanDir)
			c.size.Store(int32(c.lru.lenLocked()))
		}
		c.misses++
		return gitDirProbeLookup{stat: stat, hasStat: true, cacheable: false}
	}

	entry, exists := c.lru.getLocked(cleanDir)
	if !exists {
		c.misses++
		return gitDirProbeLookup{stat: stat, hasStat: true, cacheable: true}
	}
	if !entry.stat.equal(stat) {
		c.lru.deleteLocked(cleanDir)
		c.size.Store(int32(c.lru.lenLocked()))
		c.misses++
		return gitDirProbeLookup{stat: stat, hasStat: true, cacheable: true}
	}
	c.lru.moveToBackLocked(cleanDir)
	c.hits++
	return gitDirProbeLookup{
		stat:      stat,
		negMask:   entry.negMask,
		hasStat:   true,
		cacheable: true,
	}
}

func (c *globalGitDirProbeCache) recordNegBit(cleanDir string, stat gitDirProbeStat, bit gitDirNegProbeMask) bool {
	if cleanDir == "" || bit == 0 || !stat.mode.IsDir() || stat.mode&os.ModeSymlink != 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := currentClockTime(c.now)
	if isWithinTimestampGuardWindow(stat.modTime, now, c.guardWindow) {
		return false
	}
	entry := globalGitDirProbeEntry{stat: stat, negMask: bit}
	if existing, exists := c.lru.getLocked(cleanDir); exists && existing.stat.equal(stat) {
		if existing.negMask&bit == bit {
			c.lru.moveToBackLocked(cleanDir)
			return false
		}
		entry.negMask = existing.negMask | bit
	}
	c.lru.putLocked(cleanDir, entry)
	c.size.Store(int32(c.lru.lenLocked()))
	c.puts++
	return true
}

func (c *globalGitDirProbeCache) invalidateDir(dir string) {
	if dir == "" || c.isEmpty() {
		return
	}
	cleanDir := filepath.Clean(dir)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.lru.getLocked(cleanDir); ok {
		c.lru.deleteLocked(cleanDir)
		c.size.Store(int32(c.lru.lenLocked()))
	}
}

func (c *globalGitDirProbeCache) invalidateRoots(roots []string) {
	if len(roots) == 0 || c.isEmpty() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lru.lenLocked() == 0 {
		return
	}
	c.lru.deleteFuncLocked(func(k string) bool {
		for _, r := range roots {
			if pathsOverlap(r, k) {
				return true
			}
		}
		return false
	})
	c.size.Store(int32(c.lru.lenLocked()))
}

func (c *globalGitDirProbeCache) stats() (hits, misses, puts int64, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.puts, c.lru.lenLocked()
}

func (c *globalGitDirProbeCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.resetLocked()
	c.size.Store(0)
	c.hits = 0
	c.misses = 0
	c.puts = 0
}

var globalGitDirProbes = newGlobalGitDirProbeCache(maxGlobalGitDirProbeCacheEntries, gitValidationTimestampGuardWindow)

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

func (s *sandbox) globalGitDirProbeCacheAllowed() bool {
	return !s.committedDataDisabled && !globalJobs.HasRunningJobs()
}

func (s *sandbox) lookupGlobalGitDirProbe(cleanDir string) gitDirProbeLookup {
	if s.lastGitDirProbePath == cleanDir {
		return s.lastGitDirProbe
	}
	probe := globalGitDirProbes.lookupVerified(cleanDir)
	s.lastGitDirProbePath = cleanDir
	s.lastGitDirProbe = probe
	return probe
}

func (s *sandbox) invalidateGlobalGitDirProbeCache(hintDirs ...string) {
	if globalGitDirProbes.isEmpty() {
		return
	}
	roots := s.collectGlobalGitInvalidationRoots(nil, hintDirs)
	globalGitDirProbes.invalidateRoots(roots)
}

func (s *sandbox) invalidateGitDirProbeCachesForPath(cp string, isHead, isSymlink, touchesCommonEntry bool) {
	s.lastGitDirProbePath = ""
	s.lastGitDirProbe = gitDirProbeLookup{}
	dir := filepath.Dir(cp)
	if isSymlink {
		s.gitDirHeadDiskCache = nil
		s.invalidateGlobalGitDirProbeCache(dir, cp)
		return
	}
	if isHead && s.gitDirHeadDiskCache != nil {
		delete(s.gitDirHeadDiskCache, dir)
	}
	if globalGitDirProbes.isEmpty() {
		return
	}
	cleanRealRoot := ""
	if s.realRoot != "" {
		cleanRealRoot = filepath.Clean(s.realRoot)
	}
	invalidateDirFast := func(d string) {
		if d == "" {
			return
		}
		if cleanRealRoot != "" && safepath.IsWithinRoot(cleanRealRoot, d) {
			globalGitDirProbes.invalidateDir(d)
			return
		}
		invalidateCanonicalAndCleanRoots(globalGitDirProbes.invalidateDir, d)
	}
	invalidateDirFast(dir)
	if !touchesCommonEntry {
		return
	}
	for cur := dir; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		seg := filepath.Base(cur)
		if strings.EqualFold(seg, "objects") ||
			strings.EqualFold(seg, "refs") ||
			strings.EqualFold(seg, "reftable") {
			invalidateDirFast(parent)
		}
		cur = parent
	}
}

func (s *sandbox) invalidateCommonDirCacheForPath(path string) (lstatChecked bool, isSymlink bool) {
	return s.invalidateCommonDirCacheForPathWithHint(path, false)
}

func (s *sandbox) invalidateCommonDirCacheForPathWithHint(path string, knownRegular bool) (lstatChecked bool, isSymlink bool) {
	if path == "" {
		return false, false
	}
	if s.commonDirDiskCache == nil && s.commonDirEntriesDiskCache == nil && s.gitDirHeadDiskCache == nil && s.lastGitDirProbePath == "" && s.workspaceCommonDirs == nil && globalWorkspaceCommonDirs.isEmpty() && globalGitDirProbes.isEmpty() {
		return knownRegular, false
	}
	cp := filepath.Clean(path)
	base := filepath.Base(cp)
	isCommonDir := strings.EqualFold(base, "commondir")
	isHead := !isCommonDir && strings.EqualFold(base, "HEAD")
	shouldInvalidate := isCommonDir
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
	touchesCommonEntry := pathTouchesGitCommonEntry(cp)
	if s.commonDirEntriesDiskCache != nil && (isSymlink || touchesCommonEntry) {
		s.commonDirEntriesDiskCache = nil
	}
	if isCommonDir || isHead || isSymlink || touchesCommonEntry {
		s.invalidateGitDirProbeCachesForPath(cp, isHead, isSymlink, touchesCommonEntry)
	}
	return lstatChecked, isSymlink
}
