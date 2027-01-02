package main

import (
	"path/filepath"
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

