package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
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

	maxGlobalGitValidationCacheEntries = 32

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
