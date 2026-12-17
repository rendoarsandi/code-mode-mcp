package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

const (
	defaultReadTimeoutMs = 15000
	defaultExecTimeoutMs = 90000
	maxTimeoutMs         = 300000
	defaultMaxOutByte    = 9000
	maxOutByteLimit      = 9600
	maxCacheBytes        = 512 * 1024
	maxCachedOutputs     = 8
	maxTailPreserveBytes = 2048
	maxScanFileBytes     = 2 * 1024 * 1024
)

var errFileTooLarge = errors.New("file exceeds maximum scan size")

var defaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"dist":         true,
	"build":        true,
	".next":        true,
	"coverage":     true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"target":       true,
	".wrangler":    true,
	".cache":       true,
}

var defaultCheckFailRe = regexp.MustCompile(`(?i)(FAIL|ERROR|ERR!|ERR_ASSERTION|Exception|AssertionError|ReferenceError|TypeError|SyntaxError|panic:|fatal:|--- FAIL|not ok|✗|✘|✖)`)

type ExecRequest struct {
	Code           string            `json:"code"`
	Vars           map[string]any    `json:"vars,omitempty"`
	Files          map[string]string `json:"files,omitempty"`
	Cwd            string            `json:"cwd"`
	FallbackCwd    string            `json:"-"`
	ConfiguredRoot string            `json:"-"`
	DryRun         bool              `json:"dryRun"`
	ReadOnly       bool              `json:"readOnly"`
	Atomic         *bool             `json:"atomic"`
	DiffMode       string            `json:"diffMode"`
	AllowShell     *bool             `json:"allowShell"`
	TimeoutMs      int               `json:"timeoutMs"`
	MaxOutByte     int               `json:"maxOutputBytes"`
	OutputId       string            `json:"outputId"`
	OutputOffset   int               `json:"outputOffset"`
	SessionId      string            `json:"sessionId"`
	ResetSession   bool              `json:"resetSession"`
}

type ExecResult struct {
	Stdout               string       `json:"stdout"`
	Truncated            bool         `json:"truncated,omitempty"`
	TotalBytes           int          `json:"totalBytes,omitempty"`
	ShownBytes           int          `json:"shownBytes,omitempty"`
	OutputId             string       `json:"outputId,omitempty"`
	OutputOffset         int          `json:"outputOffset,omitempty"`
	NextOffset           int          `json:"nextOffset,omitempty"`
	Result               any          `json:"result,omitempty"`
	DryRun               bool         `json:"dryRun,omitempty"`
	RolledBack           bool         `json:"rolledBack,omitempty"`
	EditedFiles          []string     `json:"editedFiles,omitempty"`
	Diffs                []string     `json:"diffs,omitempty"`
	SyntaxWarnings       []string     `json:"syntaxWarnings,omitempty"`
	FailedChecks         []string     `json:"failedChecks,omitempty"`
	CompletedBeforeError []string     `json:"completedBeforeError,omitempty"`
	RunningJobs          []JobSummary `json:"runningJobs,omitempty"`
	SessionId            string       `json:"sessionId,omitempty"`
	DurationMs           int64        `json:"durationMs"`
	Error                string       `json:"error,omitempty"`
	maxOut               int
	resolvedCwd          string
}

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

func (fp *gitValidationFingerprint) addEntry(entry gitFingerprintEntry) {
	if fp == nil || fp.overflow || entry.path == "" {
		return
	}
	cleanPath := filepath.Clean(entry.path)
	if _, exists := fp.seen[cleanPath]; exists {
		return
	}
	if len(fp.entries) >= fp.maxPaths {
		fp.overflow = true
		fp.entries = nil
		fp.seen = nil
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
	out := make([]gitConfigOverride, len(src))
	copy(out, src)
	return out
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

func (c *globalGitValidationCache) getVerified(key gitValidationCacheKey) ([]gitConfigOverride, bool) {
	overrides, _, ok := c.getVerifiedWithFingerprint(key)
	return overrides, ok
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

func (c *globalGitValidationCache) invalidateRoot(root string) {
	if root == "" || c.isEmpty() {
		return
	}
	cleanRoot := filepath.Clean(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.deleteFuncLocked(func(k gitValidationCacheKey) bool {
		return pathsOverlap(cleanRoot, k.root) || pathsOverlap(cleanRoot, k.boundaryRoot)
	})
	c.size.Store(int32(c.lru.lenLocked()))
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

type sandbox struct {
	root                       string
	realRoot                   string
	pinnedRoot                 *safepath.Root
	configuredRoot             string
	dryRun                     bool
	readOnly                   bool
	atomic                     bool
	diffMode                   string
	diffBytes                  int
	syntaxWarnings             []string
	allowShell                 bool
	shellExecuted              bool
	timeout                    time.Duration
	out                        *boundedBuffer
	originals                  map[string]origFileSnap
	originalOrder              []string
	absByRel                   map[string]string
	committedOnDisk            map[string]bool
	committedData              map[string][]byte
	committedDataDisabled      bool
	gitValidationCache         map[gitValidationCacheKey]globalGitValidationCacheEntry
	gitValidationCacheDisabled bool
	canonGitBoundarySrc        string
	canonGitBoundary           string
	staged                     map[string][]byte
	stagedOrder                []string
	stagedOrCommittedLayout    map[string]gitDirLayoutMask
	stagedCommonDirs           map[string]map[string][]byte
	committedCommonDirs        map[string]bool
	commonDirDiskCache         map[string]cachedCommonDirRead
	workspaceCommonDirs        *workspaceCommonDirCache
	workspaceCommonDirScanCap  int
	netDiffCache               map[string]cachedNetDiff
	tmpDir                     string
	ctx                        context.Context
	ledger                     *execLedger
	scratch                    *scratchConsole
	zipCache                   *zipArchiveCache
	dirCache                   safepath.CanonicalDirCache
	resolveHook                func()
}

func (s *sandbox) ensureTmpDir() (string, error) {
	if s.tmpDir != "" {
		return s.tmpDir, nil
	}
	var candidates []string
	if envTmp := strings.TrimSpace(os.Getenv("TMPDIR")); envTmp != "" {
		candidates = append(candidates, envTmp)
	}
	if defTmp := strings.TrimSpace(os.TempDir()); defTmp != "" {
		if len(candidates) == 0 || candidates[0] != defTmp {
			candidates = append(candidates, defTmp)
		}
	}
	const termuxTmp = "/data/data/com.termux/files/usr/tmp"
	if st, err := os.Stat(termuxTmp); err == nil && st.IsDir() {
		if !slices.Contains(candidates, termuxTmp) {
			candidates = append(candidates, termuxTmp)
		}
	}
	var lastErr error
	for _, base := range candidates {
		dir, err := os.MkdirTemp(base, "code-mode-*")
		if err == nil {
			s.tmpDir = dir
			return dir, nil
		}
		lastErr = err
	}
	dir, err := os.MkdirTemp("", "code-mode-*")
	if err != nil {
		if lastErr != nil {
			return "", lastErr
		}
		return "", err
	}
	s.tmpDir = dir
	return dir, nil
}

func (s *sandbox) cleanupTmpDir() {
	if s.tmpDir != "" {
		_ = os.RemoveAll(s.tmpDir)
		s.tmpDir = ""
	}
}

func isGitMetadataPath(rel string) bool {
	cleaned := strings.TrimPrefix(filepath.ToSlash(rel), "./")
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

func readBoundedGitCommonDirFile(path string) ([]byte, bool) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	data, err := readBoundedGitConfigFile(context.Background(), path, "", maxGitConfigFileBytes, nil)
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *sandbox) readCachedGitCommonDirFile(cleanDir string) ([]byte, bool) {
	if s.commonDirDiskCache != nil {
		if cached, hit := s.commonDirDiskCache[cleanDir]; hit {
			return cached.data, cached.ok
		}
	}
	data, ok := readBoundedGitCommonDirFile(filepath.Join(cleanDir, "commondir"))
	if s.commonDirDiskCache == nil {
		s.commonDirDiskCache = make(map[string]cachedCommonDirRead)
	}
	s.commonDirDiskCache[cleanDir] = cachedCommonDirRead{data: data, ok: ok}
	return data, ok
}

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
	if path == "" {
		return false, false
	}
	if s.commonDirDiskCache == nil && s.workspaceCommonDirs == nil && globalWorkspaceCommonDirs.isEmpty() {
		return false, false
	}
	cp := filepath.Clean(path)
	shouldInvalidate := strings.EqualFold(filepath.Base(cp), "commondir")
	if !shouldInvalidate {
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

func (s *sandbox) scanWorkspaceCommonDirs(boundaryRoot string) workspaceCommonDirCache {
	scanRoot := boundaryRoot
	if scanRoot == "" {
		scanRoot = s.root
	}
	if scanRoot == "" {
		return workspaceCommonDirCache{}
	}
	canonRoot, err := safepath.ResolveCanonicalPath(scanRoot)
	if err != nil {
		return workspaceCommonDirCache{root: filepath.Clean(scanRoot), truncated: true}
	}
	if s.workspaceCommonDirs != nil && s.workspaceCommonDirs.root == canonRoot {
		return *s.workspaceCommonDirs
	}

	maxEntries := s.workspaceCommonDirScanCap
	if maxEntries <= 0 {
		maxEntries = maxWorkspaceCommonDirScanEntries
	}
	cacheKey := workspaceCommonDirCacheKey{root: canonRoot, scanCap: maxEntries}
	globalCacheAllowed := !globalJobs.HasRunningJobs()
	if globalCacheAllowed {
		if cached, ok := globalWorkspaceCommonDirs.get(cacheKey); ok {
			s.workspaceCommonDirs = &cached
			return cached
		}
	}

	type dirQueueItem struct {
		dir   string
		depth int
	}
	queue := []dirQueueItem{{dir: canonRoot, depth: 0}}
	visitedCanon := map[string]bool{canonRoot: true}
	seenGitDir := make(map[string]bool)
	var gitDirs []string
	addGitDir := func(d string) {
		cd := filepath.Clean(d)
		if !seenGitDir[cd] {
			seenGitDir[cd] = true
			gitDirs = append(gitDirs, cd)
		}
	}

	visitedEntries := 0
	truncated := false
	for len(queue) > 0 && !truncated {
		item := queue[0]
		queue = queue[1:]

		entries, err := os.ReadDir(item.dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				truncated = true
			}
			continue
		}
		for _, entry := range entries {
			visitedEntries++
			if visitedEntries > maxEntries {
				truncated = true
				break
			}
			name := entry.Name()
			fullPath := filepath.Join(item.dir, name)
			isSymlink := entry.Type()&fs.ModeSymlink != 0

			if strings.EqualFold(name, "commondir") {
				if !entry.IsDir() {
					if isSymlink {
						if info, serr := os.Stat(fullPath); serr != nil || !info.IsDir() {
							addGitDir(item.dir)
							continue
						}
					} else {
						addGitDir(item.dir)
						continue
					}
				}
			}

			if isSymlink {
				resolved, rerr := safepath.ResolveCanonicalPath(fullPath)
				if rerr != nil {
					truncated = true
					continue
				}
				info, serr := os.Stat(resolved)
				if serr != nil {
					if !errors.Is(serr, os.ErrNotExist) {
						truncated = true
					}
					continue
				}
				if info.IsDir() {
					// Check whether the symlinked directory itself directly contains a
					// commondir file so relative commondir targets resolve from the
					// symlink path as well as any canonical path inside canonRoot.
					if _, lerr := os.Lstat(filepath.Join(fullPath, "commondir")); lerr == nil {
						addGitDir(fullPath)
					}
					if safepath.IsWithinRoot(canonRoot, resolved) && !visitedCanon[resolved] {
						if item.depth+1 > maxWorkspaceCommonDirScanDepth {
							truncated = true
						} else {
							visitedCanon[resolved] = true
							queue = append(queue, dirQueueItem{dir: resolved, depth: item.depth + 1})
						}
					}
				}
				continue
			}

			if entry.IsDir() {
				if item.depth+1 > maxWorkspaceCommonDirScanDepth {
					truncated = true
					continue
				}
				if !visitedCanon[fullPath] {
					visitedCanon[fullPath] = true
					queue = append(queue, dirQueueItem{dir: fullPath, depth: item.depth + 1})
				}
			}
		}
	}

	res := workspaceCommonDirCache{
		root:      canonRoot,
		gitDirs:   gitDirs,
		truncated: truncated,
	}
	s.workspaceCommonDirs = &res
	if globalCacheAllowed && !globalJobs.HasRunningJobs() {
		globalWorkspaceCommonDirs.put(cacheKey, res)
	}
	return res
}

func (s *sandbox) setGitLayoutBit(dir string, bit gitDirLayoutMask) {
	if s.stagedOrCommittedLayout == nil {
		s.stagedOrCommittedLayout = make(map[string]gitDirLayoutMask)
	}
	s.stagedOrCommittedLayout[dir] |= bit
}

func (s *sandbox) indexGitLayoutPathClean(cp string) {
	parent := filepath.Dir(cp)
	base := filepath.Base(cp)
	switch {
	case strings.EqualFold(base, "HEAD"):
		s.setGitLayoutBit(parent, gitLayoutHead)
	case strings.EqualFold(base, "config"):
		s.setGitLayoutBit(parent, gitLayoutConfig)
	}
	for cur := parent; ; {
		pDir := filepath.Dir(cur)
		if pDir == cur {
			break
		}
		seg := filepath.Base(cur)
		if strings.EqualFold(seg, "objects") {
			s.setGitLayoutBit(pDir, gitLayoutObjects)
		} else if strings.EqualFold(seg, "refs") || strings.EqualFold(seg, "reftable") {
			s.setGitLayoutBit(pDir, gitLayoutRefs)
		}
		cur = pDir
	}
}

func (s *sandbox) indexStagedPath(path string, data []byte, isNew bool) {
	cp := filepath.Clean(path)
	if isNew {
		s.indexGitLayoutPathClean(cp)
	}
	if strings.EqualFold(filepath.Base(cp), "commondir") {
		dir := filepath.Dir(cp)
		if s.stagedCommonDirs == nil {
			s.stagedCommonDirs = make(map[string]map[string][]byte)
		}
		if s.stagedCommonDirs[dir] == nil {
			s.stagedCommonDirs[dir] = make(map[string][]byte)
		}
		s.stagedCommonDirs[dir][cp] = data
	}
}

func (s *sandbox) indexCommittedPath(path string) {
	cp := filepath.Clean(path)
	s.indexGitLayoutPathClean(cp)
	isCommonDir := strings.EqualFold(filepath.Base(cp), "commondir")
	isSymlink := false
	if !isCommonDir {
		if info, err := os.Lstat(cp); err == nil && info.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
		}
	}
	if isCommonDir {
		dir := filepath.Dir(cp)
		if s.committedCommonDirs == nil {
			s.committedCommonDirs = make(map[string]bool)
		}
		s.committedCommonDirs[dir] = true
		if s.commonDirDiskCache != nil {
			delete(s.commonDirDiskCache, dir)
		}
		s.workspaceCommonDirs = nil
		s.invalidateGlobalWorkspaceCommonDirCache(dir)
	} else if isSymlink {
		dir := filepath.Dir(cp)
		s.workspaceCommonDirs = nil
		s.invalidateGlobalWorkspaceCommonDirCache(dir)
	}
}

func dirHasGitCommonEntriesOnDisk(dir string) bool {
	if info, err := os.Stat(filepath.Join(dir, "objects")); err == nil && info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(dir, "refs")); err == nil && info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(dir, "reftable")); err == nil && info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(dir, "config")); err == nil && !info.IsDir() {
		return true
	}
	return false
}

func resolveGitCommonDirFromBytes(dir string, raw []byte, hasStagedEntries func(commonDir string) bool) (string, bool) {
	commonRel := strings.TrimSpace(string(raw))
	if commonRel == "" || strings.ContainsAny(commonRel, "\x00\n\r") {
		return "", false
	}
	cleanDir := filepath.Clean(dir)
	var commonDir string
	if filepath.IsAbs(commonRel) {
		commonDir = filepath.Clean(commonRel)
	} else {
		commonDir = filepath.Clean(filepath.Join(cleanDir, commonRel))
	}
	if commonDir == "" {
		return "", false
	}

	resolvedCommon, rerr := safepath.ResolveCanonicalPath(commonDir)
	if rerr != nil {
		resolvedCommon = commonDir
	}

	info, err := os.Stat(resolvedCommon)
	if err == nil {
		if !info.IsDir() {
			return "", false
		}
		if dirHasGitCommonEntriesOnDisk(resolvedCommon) || (hasStagedEntries != nil && (hasStagedEntries(resolvedCommon) || hasStagedEntries(commonDir))) {
			return resolvedCommon, true
		}
		return "", false
	}
	if errors.Is(err, os.ErrNotExist) && hasStagedEntries != nil && (hasStagedEntries(resolvedCommon) || hasStagedEntries(commonDir)) {
		return resolvedCommon, true
	}
	return "", false
}

func resolveGitCommonDir(dir string) (string, bool) {
	raw, ok := readBoundedGitCommonDirFile(filepath.Join(filepath.Clean(dir), "commondir"))
	if !ok {
		return "", false
	}
	return resolveGitCommonDirFromBytes(dir, raw, nil)
}

func classifyGitMetadataTarget(baseDir, target string) (isSensitive, isLayout bool, first string, hasSlash bool) {
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return false, false, "", false
	}
	relSlash := filepath.ToSlash(rel)
	first, _, hasSlash = strings.Cut(relSlash, "/")
	isSensitive = (!hasSlash && (strings.EqualFold(first, "config") || strings.EqualFold(first, "config.worktree") || strings.EqualFold(first, "commondir") || strings.EqualFold(first, "HEAD"))) ||
		strings.EqualFold(first, "hooks") ||
		(hasSlash && strings.EqualFold(first, "info"))
	isLayout = hasSlash && (strings.EqualFold(first, "objects") || strings.EqualFold(first, "refs") || strings.EqualFold(first, "reftable"))
	return isSensitive, isLayout, first, hasSlash
}

func (s *sandbox) isBareGitMetadataWriteWithData(abs string, pendingData []byte) bool {
	if abs == "" {
		return false
	}
	target := filepath.Clean(abs)

	hasStagedOrCommitted := func(dir string) (head, cfg, objects, refs bool) {
		mask := s.stagedOrCommittedLayout[filepath.Clean(dir)]
		return mask&gitLayoutHead != 0,
			mask&gitLayoutConfig != 0,
			mask&gitLayoutObjects != 0,
			mask&gitLayoutRefs != 0
	}

	hasStagedCommonEntries := func(commonDir string) bool {
		_, stCfg, stObjects, stRefs := hasStagedOrCommitted(commonDir)
		if stCfg || stObjects || stRefs {
			return true
		}
		_, _, first, hasSlash := classifyGitMetadataTarget(commonDir, target)
		if (!hasSlash && strings.EqualFold(first, "config")) ||
			(hasSlash && (strings.EqualFold(first, "objects") || strings.EqualFold(first, "refs") || strings.EqualFold(first, "reftable"))) {
			return true
		}
		return false
	}

	resolveCommonDirsFor := func(gitDir string) []string {
		cleanGitDir := filepath.Clean(gitDir)
		var out []string
		add := func(cd string) {
			if cd == "" || slices.Contains(out, cd) {
				return
			}
			out = append(out, cd)
		}

		// Prefer staged commondir content if present; otherwise read from disk
		// (which also covers committedOnDisk writes).
		if stagedEntries := s.stagedCommonDirs[cleanGitDir]; len(stagedEntries) > 0 {
			for _, data := range stagedEntries {
				if cd, ok := resolveGitCommonDirFromBytes(cleanGitDir, data, hasStagedCommonEntries); ok {
					add(cd)
				}
			}
		} else if raw, ok := s.readCachedGitCommonDirFile(cleanGitDir); ok {
			if cd, ok := resolveGitCommonDirFromBytes(cleanGitDir, raw, hasStagedCommonEntries); ok {
				add(cd)
			}
		}

		// Also evaluate pending write content when writing commondir itself so
		// non-atomic writes completing a bare layout are blocked before hitting disk.
		if pendingData != nil && filepath.Dir(target) == cleanGitDir && strings.EqualFold(filepath.Base(target), "commondir") {
			if cd, ok := resolveGitCommonDirFromBytes(cleanGitDir, pendingData, hasStagedCommonEntries); ok {
				add(cd)
			}
		}
		return out
	}

	isBareLayout := func(gitDir, commonDir string) bool {
		stHead, _, stObjects, _ := hasStagedOrCommitted(gitDir)
		_, _, firstGit, hasSlashGit := classifyGitMetadataTarget(gitDir, target)

		hasHead := stHead || (!hasSlashGit && strings.EqualFold(firstGit, "HEAD"))
		if !hasHead {
			if info, err := os.Stat(filepath.Join(gitDir, "HEAD")); err == nil && !info.IsDir() {
				hasHead = true
			}
		}
		if !hasHead {
			return false
		}

		hasObjects := stObjects || (hasSlashGit && strings.EqualFold(firstGit, "objects"))
		if !hasObjects {
			if info, err := os.Stat(filepath.Join(gitDir, "objects")); err == nil && info.IsDir() {
				hasObjects = true
			}
		}

		if commonDir != "" && commonDir != filepath.Clean(gitDir) {
			_, _, cstObjects, _ := hasStagedOrCommitted(commonDir)
			_, _, firstCommon, hasSlashCommon := classifyGitMetadataTarget(commonDir, target)

			if !hasObjects {
				hasObjects = cstObjects || (hasSlashCommon && strings.EqualFold(firstCommon, "objects"))
				if !hasObjects {
					if info, err := os.Stat(filepath.Join(commonDir, "objects")); err == nil && info.IsDir() {
						hasObjects = true
					}
				}
			}
		}

		return hasHead && hasObjects
	}

	boundaryRoot := s.gitBoundaryRoot()
	dir := filepath.Dir(target)
	for {
		isSens, isLay, first, hasSlash := classifyGitMetadataTarget(dir, target)
		commonDirs := resolveCommonDirsFor(dir)

		// 1. Target is a direct sensitive/layout path under dir.
		if isSens || isLay {
			// Block dormant commondir writes alongside HEAD (and HEAD writes alongside
			// commondir) even when the commondir target does not exist yet, so scripts
			// cannot plant non-sibling commondir pointers in one call to bypass checks
			// in a later call.
			if !hasSlash && strings.EqualFold(first, "commondir") {
				stHead, _, _, _ := hasStagedOrCommitted(dir)
				if stHead {
					return true
				}
				if info, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil && !info.IsDir() {
					return true
				}
			}
			if !hasSlash && strings.EqualFold(first, "HEAD") {
				cleanDir := filepath.Clean(dir)
				if len(s.stagedCommonDirs[cleanDir]) > 0 {
					return true
				}
				if _, ok := s.readCachedGitCommonDirFile(cleanDir); ok {
					return true
				}
			}
			if isBareLayout(dir, "") {
				return true
			}
			for _, cd := range commonDirs {
				if isBareLayout(dir, cd) {
					return true
				}
			}
		}

		// 2. Ancestor dir has a commondir whose resolved target contains target.
		for _, cd := range commonDirs {
			cSens, cLay, _, _ := classifyGitMetadataTarget(cd, target)
			if (cSens || cLay) && isBareLayout(dir, cd) {
				return true
			}
		}

		// 3. Target is a sensitive/layout path inside dir acting as a commondir
		// referenced by a staged/committed or workspace gitDir (e.g. ../b/sub).
		if isSens || isLay {
			cleanDir := filepath.Clean(dir)
			canonCleanDir, err := safepath.ResolveCanonicalPath(cleanDir)
			if err != nil {
				canonCleanDir = cleanDir
			}
			checkCandidateGitDir := func(candGitDir string) bool {
				for _, cd := range resolveCommonDirsFor(candGitDir) {
					if (cd == cleanDir || cd == canonCleanDir) && isBareLayout(candGitDir, cleanDir) {
						return true
					}
				}
				return false
			}
			for candGitDir := range s.stagedCommonDirs {
				if checkCandidateGitDir(candGitDir) {
					return true
				}
			}
			for candGitDir := range s.committedCommonDirs {
				if checkCandidateGitDir(candGitDir) {
					return true
				}
			}
			canBeCommonDir := hasStagedCommonEntries(cleanDir) || dirHasGitCommonEntriesOnDisk(cleanDir)
			if !canBeCommonDir && canonCleanDir != cleanDir {
				canBeCommonDir = hasStagedCommonEntries(canonCleanDir) || dirHasGitCommonEntriesOnDisk(canonCleanDir)
			}
			if canBeCommonDir {
				scan := s.scanWorkspaceCommonDirs(boundaryRoot)
				for _, candGitDir := range scan.gitDirs {
					if candGitDir == cleanDir || candGitDir == canonCleanDir {
						continue
					}
					if checkCandidateGitDir(candGitDir) {
						return true
					}
				}
				if scan.truncated && isSens {
					_, _, stObjects, stRefs := hasStagedOrCommitted(cleanDir)
					if stObjects || stRefs {
						return true
					}
					if canonCleanDir != cleanDir {
						_, _, cObjects, cRefs := hasStagedOrCommitted(canonCleanDir)
						if cObjects || cRefs {
							return true
						}
					}
					if info, err := os.Stat(filepath.Join(cleanDir, "objects")); err == nil && info.IsDir() {
						return true
					}
					if info, err := os.Stat(filepath.Join(cleanDir, "refs")); err == nil && info.IsDir() {
						return true
					}
					if info, err := os.Stat(filepath.Join(cleanDir, "reftable")); err == nil && info.IsDir() {
						return true
					}
				}
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

type gitConfigOverride struct {
	key   string
	value string
}

func gitSafeEnv(overrides []gitConfigOverride, ceilingDir string) []string {
	blockedExact := map[string]bool{
		"GIT_CONFIG_NOSYSTEM":              true,
		"GIT_CONFIG_GLOBAL":                true,
		"GIT_CONFIG_PARAMETERS":            true,
		"GIT_CONFIG_COUNT":                 true,
		"GIT_CONFIG":                       true,
		"GIT_ATTR_NOSYSTEM":                true,
		"GIT_ATTR_NOGLOBAL":                true,
		"GIT_TERMINAL_PROMPT":              true,
		"GIT_EXTERNAL_DIFF":                true,
		"GIT_PAGER":                        true,
		"GIT_EDITOR":                       true,
		"GIT_SEQUENCE_EDITOR":              true,
		"GIT_SSH":                          true,
		"GIT_SSH_COMMAND":                  true,
		"GIT_ASKPASS":                      true,
		"SSH_ASKPASS":                      true,
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_COMMON_DIR":                   true,
		"GIT_INDEX_FILE":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_CEILING_DIRECTORIES":          true,
		"GIT_EXEC_PATH":                    true,
		"GIT_TEMPLATE_DIR":                 true,
		"GIT_FSMONITOR_TEST":               true,
		"GIT_NO_LAZY_FETCH":                true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+6+len(overrides)*2)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(key)
		if blockedExact[upper] || strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
	)
	if ceilingDir != "" {
		out = append(out, "GIT_CEILING_DIRECTORIES="+ceilingDir)
	}
	if len(overrides) > 0 {
		out = append(out, "GIT_CONFIG_COUNT="+strconv.Itoa(len(overrides)))
		for i, ov := range overrides {
			idx := strconv.Itoa(i)
			out = append(out,
				"GIT_CONFIG_KEY_"+idx+"="+ov.key,
				"GIT_CONFIG_VALUE_"+idx+"="+ov.value,
			)
		}
	}
	return out
}

func isBareGitDir(dir string) bool {
	headInfo, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || headInfo.IsDir() {
		return false
	}
	if objInfo, err := os.Stat(filepath.Join(dir, "objects")); err == nil && objInfo.IsDir() {
		return true
	}
	if commonDir, ok := resolveGitCommonDir(dir); ok {
		if objInfo, err := os.Stat(filepath.Join(commonDir, "objects")); err == nil && objInfo.IsDir() {
			return true
		}
	}
	return false
}

const (
	maxGitModulesWalkDepth   = 16
	maxGitModulesEntries     = 4096
	maxGitModulesConfigFiles = 256
	maxGitConfigFileBytes    = 256 * 1024
	maxGitConfigTotalBytes   = 1024 * 1024
)

func canonicalizeGitBoundary(boundaryRoot string) (string, error) {
	if boundaryRoot == "" {
		return "", nil
	}
	resolved, err := safepath.ResolveCanonicalPath(boundaryRoot)
	if err != nil {
		return "", fmt.Errorf("failed to resolve git boundary root %q: %w", boundaryRoot, err)
	}
	return resolved, nil
}

// readBoundedGitConfigFile safely reads a git config or metadata file without
// blocking on FIFOs, escaping canonicalBoundary, or exceeding per-file or
// shared total byte limits. Missing files within canonicalBoundary return
// os.ErrNotExist so callers can ignore optional targets like include.path.
func readBoundedGitConfigFile(ctx context.Context, path, canonicalBoundary string, maxFileBytes int64, remainingTotal *int64) ([]byte, error) {
	return readBoundedGitConfigFileWithFingerprint(ctx, path, canonicalBoundary, maxFileBytes, remainingTotal, nil)
}

func readBoundedGitConfigFileWithFingerprint(ctx context.Context, path, canonicalBoundary string, maxFileBytes int64, remainingTotal *int64, fp *gitValidationFingerprint) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	resolved, err := safepath.ResolveCanonicalPath(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve git config path %q: %w", path, err)
	}
	if canonicalBoundary != "" && !safepath.IsWithinRoot(canonicalBoundary, resolved) {
		return nil, fmt.Errorf("git config path %q escapes workspace root %q", path, canonicalBoundary)
	}
	if fp != nil {
		cleanPath := filepath.Clean(path)
		if cleanPath != resolved {
			fp.recordLstat(cleanPath)
		}
	}

	linfo, err := os.Lstat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(resolved)
			}
			return nil, err
		}
		return nil, fmt.Errorf("failed to stat git config path %q: %w", path, err)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("git config path %q is not a regular file", path)
	}
	if maxFileBytes > 0 && linfo.Size() > maxFileBytes {
		return nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
	}

	f, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(resolved)
			}
			return nil, err
		}
		return nil, fmt.Errorf("failed to open git config path %q: %w", path, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to stat open git config file %q: %w", path, err)
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("git config path %q is not a regular file", path)
	}

	limit := maxFileBytes
	if remainingTotal != nil {
		if *remainingTotal <= 0 {
			return nil, fmt.Errorf("git config total size exceeds limit (%d bytes) at %q", maxGitConfigTotalBytes, path)
		}
		if limit <= 0 || *remainingTotal < limit {
			limit = *remainingTotal
		}
	}

	var reader io.Reader = f
	if limit > 0 {
		reader = io.LimitReader(f, limit+1)
	}
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		n, rerr := reader.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if limit > 0 && int64(buf.Len()) > limit {
				if remainingTotal != nil && int64(buf.Len()) > *remainingTotal {
					return nil, fmt.Errorf("git config total size exceeds limit (%d bytes) at %q", maxGitConfigTotalBytes, path)
				}
				return nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, fmt.Errorf("failed to read git config path %q: %w", path, rerr)
		}
	}
	if remainingTotal != nil {
		*remainingTotal -= int64(buf.Len())
	}
	if fp != nil {
		fp.recordFile(resolved, linfo)
	}
	return buf.Bytes(), nil
}

func collectGitModulesConfigPaths(modulesDir string, seen map[string]bool, remainingFiles int, fp *gitValidationFingerprint) []string {
	if remainingFiles <= 0 {
		return nil
	}
	info, err := os.Lstat(modulesDir)
	if err != nil {
		if fp != nil && errors.Is(err, os.ErrNotExist) {
			fp.recordAbsent(modulesDir)
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if fp != nil {
			fp.recordPathInfo(modulesDir, info)
		}
		return nil
	}
	if fp != nil {
		fp.recordDir(modulesDir, info)
	}
	var out []string
	visitedEntries := 0
	_ = filepath.WalkDir(modulesDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == modulesDir {
			return nil
		}
		visitedEntries++
		if visitedEntries > maxGitModulesEntries {
			return filepath.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(modulesDir, p)
		if err != nil {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		depth := strings.Count(rel, string(filepath.Separator)) + 1
		if depth > maxGitModulesWalkDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case "objects", "refs", "logs", "hooks", "info", "branches":
				if isBareGitDir(filepath.Dir(p)) {
					return filepath.SkipDir
				}
			}
			if fp != nil {
				fp.recordLstat(p)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		if name != "config" && name != "config.worktree" {
			return nil
		}
		cleaned := filepath.Clean(p)
		if seen[cleaned] {
			return nil
		}
		seen[cleaned] = true
		out = append(out, cleaned)
		if len(out) >= remainingFiles {
			return filepath.SkipAll
		}
		return nil
	})
	return out
}

type containedGitDirs struct {
	gitDir    string
	commonDir string
}

const (
	maxGitDirHops               = 16
	maxGitAlternatesDepth       = 8
	maxGitMetadataWalkDepth     = 16
	maxGitMetadataEntries       = 131072
	gitMetadataReadDirBatchSize = 256
)

var gitMetadataEntryNames = []string{
	"HEAD",
	"index",
	"packed-refs",
	"FETCH_HEAD",
	"ORIG_HEAD",
	"MERGE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"BISECT_HEAD",
	"shallow",
	"info",
	"logs",
	"refs",
	"reftable",
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isGitLooseObjectFanoutDir(name string) bool {
	return len(name) == 2 && isHexDigit(name[0]) && isHexDigit(name[1])
}

func walkDirEntriesUnsorted(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(fs.DirEntry) error) error {
	f, err := os.Open(dirPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
	}
	defer f.Close()

	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		batchSize := gitMetadataReadDirBatchSize
		if visitedEntries != nil && maxEntries > 0 {
			remaining := maxEntries - *visitedEntries
			if remaining < 0 {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
			if batchSize > remaining+1 {
				batchSize = remaining + 1
			}
		} else if maxEntries > 0 {
			remaining := maxEntries - seenInDir
			if remaining < 0 {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
			if batchSize > remaining+1 {
				batchSize = remaining + 1
			}
		}
		entries, rerr := f.ReadDir(batchSize)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			if errors.Is(rerr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, rerr)
		}
		seenInDir += len(entries)
		if maxEntries > 0 && seenInDir > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
		}
		if visitedEntries != nil && maxEntries > 0 && *visitedEntries+len(entries) > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
		}
		for _, entry := range entries {
			if err := fn(entry); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
	}
}

func walkGitDirContainment(ctx context.Context, dirPath, boundary, label string, nextDepth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	cleanDir := filepath.Clean(dirPath)
	if visitedDirs != nil {
		if visitedDirs[cleanDir] {
			return nil
		}
		visitedDirs[cleanDir] = true
	}
	if nextDepth > maxDepth {
		return fmt.Errorf("%s directory depth exceeds limit (%d) at %q", label, maxDepth, cleanDir)
	}
	if fp != nil {
		fp.recordLstat(cleanDir)
	}
	return walkDirEntriesUnsorted(ctx, cleanDir, label, visitedEntries, maxEntries, func(entry fs.DirEntry) error {
		typ := entry.Type()
		if typ.IsRegular() {
			if visitedEntries != nil {
				*visitedEntries++
				if maxEntries > 0 && *visitedEntries > maxEntries {
					return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, cleanDir)
				}
			}
			return nil
		}
		child := filepath.Join(cleanDir, entry.Name())
		childKnownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			childKnownType = typ
		}
		return validateGitPathContainmentWithType(ctx, child, childKnownType, boundary, label, nextDepth, maxDepth, visitedEntries, maxEntries, visitedDirs, fp)
	})
}

func validateGitPathContainmentWithType(ctx context.Context, targetPath string, knownType fs.FileMode, boundary, label string, depth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if visitedEntries != nil {
		*visitedEntries++
		if maxEntries > 0 && *visitedEntries > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, targetPath)
		}
	}

	mode := knownType
	var linfo fs.FileInfo
	if mode == 0 {
		info, err := os.Lstat(targetPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to stat %s %q: %w", label, targetPath, err)
		}
		linfo = info
		mode = info.Mode()
	}

	if mode&os.ModeSymlink != 0 {
		if fp != nil {
			if linfo != nil {
				fp.recordPathInfo(targetPath, linfo)
			} else {
				fp.recordLstat(targetPath)
			}
		}
		resolved, rerr := safepath.ResolveCanonicalPath(targetPath)
		if rerr != nil {
			return fmt.Errorf("failed to resolve %s %q: %w", label, targetPath, rerr)
		}
		if !safepath.IsWithinRoot(boundary, resolved) {
			return fmt.Errorf("%s %q escapes workspace root %q", label, resolved, boundary)
		}
		targetInfo, serr := os.Stat(resolved)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to stat %s target %q: %w", label, resolved, serr)
		}
		if targetInfo.IsDir() {
			return walkGitDirContainment(ctx, resolved, boundary, label, depth+1, maxDepth, visitedEntries, maxEntries, visitedDirs, fp)
		}
		return nil
	}

	if mode.IsDir() {
		if fp != nil && linfo != nil {
			fp.recordDir(targetPath, linfo)
		}
		return walkGitDirContainment(ctx, targetPath, boundary, label, depth+1, maxDepth, visitedEntries, maxEntries, visitedDirs, fp)
	}
	return nil
}

func validateGitMetadataContainment(ctx context.Context, dir, boundary string, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || dir == "" {
		return nil
	}
	for _, name := range gitMetadataEntryNames {
		entryPath := filepath.Join(dir, name)
		if err := validateGitPathContainmentWithType(ctx, entryPath, 0, boundary, "git metadata path", 0, maxGitMetadataWalkDepth, visitedEntries, maxGitMetadataEntries, visitedDirs, fp); err != nil {
			return err
		}
	}
	return nil
}

func validateGitObjectsDirEntries(ctx context.Context, objectsDir, boundary string, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || objectsDir == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	info, err := os.Stat(objectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(objectsDir)
			}
			return nil
		}
		return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("git objects path %q is not a directory", objectsDir)
	}
	if fp != nil {
		fp.recordLstat(objectsDir)
	}
	return walkDirEntriesUnsorted(ctx, objectsDir, "git objects", visitedEntries, maxGitMetadataEntries, func(entry fs.DirEntry) error {
		name := entry.Name()
		if name != "pack" && name != "info" && !isGitLooseObjectFanoutDir(name) {
			return nil
		}
		childPath := filepath.Join(objectsDir, name)
		typ := entry.Type()
		childKnownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			childKnownType = typ
		}
		return validateGitPathContainmentWithType(ctx, childPath, childKnownType, boundary, "git objects path", 0, maxGitMetadataWalkDepth, visitedEntries, maxGitMetadataEntries, visitedDirs, fp)
	})
}

func firstTrimmedLine(data []byte) string {
	s := string(data)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(strings.TrimSuffix(s, "\r"))
}

func isBareGitDirWithCommonDir(dir string) bool {
	headInfo, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || headInfo.IsDir() {
		return false
	}
	cdInfo, err := os.Stat(filepath.Join(dir, "commondir"))
	if err != nil || cdInfo.IsDir() {
		return false
	}
	return true
}

func resolveContainedGitDirPath(ctx context.Context, dotGit, boundary string, remainingTotal *int64, fp *gitValidationFingerprint) (string, error) {
	cur := dotGit
	for hops := 0; hops <= maxGitDirHops; hops++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		if fp != nil {
			fp.recordLstat(cur)
		}
		resolved, err := safepath.ResolveCanonicalPath(cur)
		if err != nil {
			return "", fmt.Errorf("failed to resolve git directory %q: %w", cur, err)
		}
		if boundary != "" && !safepath.IsWithinRoot(boundary, resolved) {
			return "", fmt.Errorf("git directory %q escapes workspace root %q", resolved, boundary)
		}

		info, err := os.Lstat(resolved)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if fp != nil {
					fp.recordAbsent(resolved)
				}
				return "", nil
			}
			return "", fmt.Errorf("failed to stat git directory %q: %w", resolved, err)
		}
		if info.IsDir() {
			if fp != nil {
				fp.recordDir(resolved, info)
			}
			return resolved, nil
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("git config path %q is not a regular file", resolved)
		}

		data, err := readBoundedGitConfigFileWithFingerprint(ctx, resolved, boundary, maxGitConfigFileBytes, remainingTotal, fp)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			return "", err
		}
		line := firstTrimmedLine(data)
		if !strings.HasPrefix(strings.ToLower(line), "gitdir:") {
			return "", nil
		}
		target := strings.TrimSpace(line[len("gitdir:"):])
		if target == "" {
			return "", nil
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(resolved), target)
		}
		cur = filepath.Clean(target)
	}
	return "", fmt.Errorf("gitdir indirection depth exceeds limit (%d) at %q", maxGitDirHops, dotGit)
}

func validateAlternatesContainment(ctx context.Context, objectsDir, boundary string, remainingTotal *int64, visited map[string]bool, visitedEntries *int, visitedDirs map[string]bool, depth int, fp *gitValidationFingerprint) error {
	if boundary == "" {
		return nil
	}
	cleanObjects := filepath.Clean(objectsDir)
	if visited[cleanObjects] {
		return nil
	}
	if depth > maxGitAlternatesDepth {
		return fmt.Errorf("git alternates depth exceeds limit (%d) at %q", maxGitAlternatesDepth, cleanObjects)
	}
	visited[cleanObjects] = true

	if err := validateGitObjectsDirEntries(ctx, cleanObjects, boundary, visitedEntries, visitedDirs, fp); err != nil {
		return err
	}

	altFile := filepath.Join(cleanObjects, "info", "alternates")
	data, err := readBoundedGitConfigFileWithFingerprint(ctx, altFile, boundary, maxGitConfigFileBytes, remainingTotal, fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	resolvedAltFile, err := safepath.ResolveCanonicalPath(altFile)
	if err != nil {
		return fmt.Errorf("failed to resolve git alternates file %q: %w", altFile, err)
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		target := line
		if strings.HasPrefix(target, "\"") {
			unquoted, uerr := strconv.Unquote(target)
			if uerr != nil {
				return fmt.Errorf("invalid quoted path in git alternates file %q: %w", resolvedAltFile, uerr)
			}
			target = unquoted
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(cleanObjects, target)
		}
		resolvedTarget, rerr := safepath.ResolveCanonicalPath(target)
		if rerr != nil {
			return fmt.Errorf("failed to resolve git alternate object directory %q: %w", target, rerr)
		}
		if !safepath.IsWithinRoot(boundary, resolvedTarget) {
			return fmt.Errorf("git alternate object directory %q escapes workspace root %q", resolvedTarget, boundary)
		}
		if err := validateAlternatesContainment(ctx, resolvedTarget, boundary, remainingTotal, visited, visitedEntries, visitedDirs, depth+1, fp); err != nil {
			return err
		}
	}
	return nil
}

type gitConfigSource struct {
	path   string
	gitDir string
}

// expandGitConfigTildePath expands leading "~" or "~/" using os.UserHomeDir and
// fails closed on unsupported "~user" forms or unresolvable home directories.
// Non-tilde paths are returned unchanged so literal whitespace in quoted paths
// (e.g., include.path = " extra.cfg ") is preserved.
func expandGitConfigTildePath(pathVal, label string) (string, bool, error) {
	trimmed := strings.TrimLeft(pathVal, " \t")
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", true, fmt.Errorf("%s %q cannot resolve home directory", label, pathVal)
		}
		if trimmed == "~" {
			return home, true, nil
		}
		return filepath.Join(home, trimmed[2:]), true, nil
	}
	if strings.HasPrefix(trimmed, "~") {
		return "", true, fmt.Errorf("%s %q uses unsupported tilde user expansion", label, pathVal)
	}
	return pathVal, false, nil
}

func validateGitCoreWorktree(rawVal, gitDir, boundaryRoot string, fp *gitValidationFingerprint) error {
	val := strings.TrimSpace(rawVal)
	if val == "" {
		return fmt.Errorf("git core.worktree must not be empty")
	}
	target, expanded, err := expandGitConfigTildePath(val, "git core.worktree")
	if err != nil {
		return err
	}
	if !expanded && !filepath.IsAbs(target) {
		if gitDir == "" {
			return fmt.Errorf("git core.worktree %q cannot be resolved without a git directory", rawVal)
		}
		target = filepath.Join(gitDir, target)
	}
	resolved, err := resolveCanonicalDir(target)
	if err != nil {
		return fmt.Errorf("git core.worktree %q cannot be resolved: %w", rawVal, err)
	}
	if boundaryRoot != "" && !safepath.IsWithinRoot(boundaryRoot, resolved) {
		return fmt.Errorf("git core.worktree %q escapes workspace root", rawVal)
	}
	if fp != nil {
		fp.recordLstat(target)
		if cleanTarget := filepath.Clean(target); cleanTarget != resolved {
			fp.recordLstat(resolved)
		}
	}
	return nil
}

func validateGitObjectsContainment(ctx context.Context, dir, boundary string, remainingTotal *int64, visited map[string]bool, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || dir == "" {
		return nil
	}
	objectsPath := filepath.Join(dir, "objects")
	linfo, err := os.Lstat(objectsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(objectsPath)
			}
			return nil
		}
		return fmt.Errorf("failed to stat git objects directory %q: %w", objectsPath, err)
	}
	if fp != nil {
		fp.recordPathInfo(objectsPath, linfo)
	}
	resolvedObjects, err := safepath.ResolveCanonicalPath(objectsPath)
	if err != nil {
		return fmt.Errorf("failed to resolve git objects directory %q: %w", objectsPath, err)
	}
	if !safepath.IsWithinRoot(boundary, resolvedObjects) {
		return fmt.Errorf("git objects directory %q escapes workspace root %q", resolvedObjects, boundary)
	}
	return validateAlternatesContainment(ctx, resolvedObjects, boundary, remainingTotal, visited, visitedEntries, visitedDirs, 0, fp)
}

func isValidGitHeadRef(data []byte) bool {
	s := string(data)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSuffix(s, "\r")
	if after, ok := strings.CutPrefix(s, "ref:"); ok {
		ref := strings.TrimSpace(after)
		return ref != "" && !strings.ContainsAny(ref, "\x00 \t\r\n")
	}
	oid := strings.TrimRight(s, " \t")
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		if !isHexDigit(oid[i]) {
			return false
		}
	}
	return true
}

func isValidGitDir(ctx context.Context, gitDir, commonDir, boundary string, remainingTotal *int64, fp *gitValidationFingerprint) (bool, error) {
	headPath := filepath.Join(gitDir, "HEAD")
	linfo, err := os.Lstat(headPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(headPath)
			}
			return false, nil
		}
		return false, fmt.Errorf("failed to stat git HEAD %q: %w", headPath, err)
	}
	if linfo.IsDir() {
		return false, nil
	}
	headBytes, err := readBoundedGitConfigFileWithFingerprint(ctx, headPath, boundary, maxGitConfigFileBytes, remainingTotal, fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !isValidGitHeadRef(headBytes) {
		return false, nil
	}

	dirExists := func(p string) bool {
		info, serr := os.Stat(p)
		return serr == nil && info.IsDir()
	}
	hasObjects := dirExists(filepath.Join(gitDir, "objects")) ||
		(commonDir != "" && dirExists(filepath.Join(commonDir, "objects")))
	if !hasObjects {
		return false, nil
	}
	hasRefs := dirExists(filepath.Join(gitDir, "refs")) ||
		dirExists(filepath.Join(gitDir, "reftable")) ||
		(commonDir != "" && (dirExists(filepath.Join(commonDir, "refs")) || dirExists(filepath.Join(commonDir, "reftable"))))
	return hasRefs, nil
}

func resolveContainedGitDirsWithFingerprint(ctx context.Context, startDir, boundaryRoot string, remainingTotal *int64, fp *gitValidationFingerprint) ([]containedGitDirs, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(startDir) == "" {
		return nil, nil
	}

	boundary, err := canonicalizeGitBoundary(boundaryRoot)
	if err != nil {
		return nil, err
	}

	dir, err := safepath.ResolveCanonicalPath(startDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve git start directory %q: %w", startDir, err)
	}

	var results []containedGitDirs
	seenGitDirs := make(map[string]bool)
	visitedAlternates := make(map[string]bool)
	visitedDirs := make(map[string]bool)
	visitedEntries := 0

	addAndValidateCandidate := func(candidateGitDir string) (bool, error) {
		cleanGitDir := filepath.Clean(candidateGitDir)
		if seenGitDirs[cleanGitDir] {
			return false, nil
		}
		seenGitDirs[cleanGitDir] = true
		if fp != nil {
			fp.recordLstat(cleanGitDir)
		}

		commonDir := ""
		commondirPath := filepath.Join(cleanGitDir, "commondir")
		commondirBytes, rerr := readBoundedGitConfigFileWithFingerprint(ctx, commondirPath, boundary, maxGitConfigFileBytes, remainingTotal, fp)
		if rerr != nil {
			if !errors.Is(rerr, os.ErrNotExist) {
				return false, rerr
			}
		} else {
			commonTarget := firstTrimmedLine(commondirBytes)
			if commonTarget != "" {
				if !filepath.IsAbs(commonTarget) {
					commonTarget = filepath.Join(cleanGitDir, commonTarget)
				}
				resolvedCommon, rerr := safepath.ResolveCanonicalPath(commonTarget)
				if rerr != nil {
					return false, fmt.Errorf("failed to resolve git commondir target %q: %w", commonTarget, rerr)
				}
				if boundary != "" && !safepath.IsWithinRoot(boundary, resolvedCommon) {
					return false, fmt.Errorf("git commondir %q escapes workspace root %q", resolvedCommon, boundary)
				}
				commonDir = resolvedCommon
				if fp != nil {
					fp.recordLstat(commonDir)
				}
			}
		}

		if err := validateGitMetadataContainment(ctx, cleanGitDir, boundary, &visitedEntries, visitedDirs, fp); err != nil {
			return false, err
		}
		if err := validateGitObjectsContainment(ctx, cleanGitDir, boundary, remainingTotal, visitedAlternates, &visitedEntries, visitedDirs, fp); err != nil {
			return false, err
		}
		if commonDir != "" && commonDir != cleanGitDir {
			if err := validateGitMetadataContainment(ctx, commonDir, boundary, &visitedEntries, visitedDirs, fp); err != nil {
				return false, err
			}
			if err := validateGitObjectsContainment(ctx, commonDir, boundary, remainingTotal, visitedAlternates, &visitedEntries, visitedDirs, fp); err != nil {
				return false, err
			}
		}

		results = append(results, containedGitDirs{
			gitDir:    cleanGitDir,
			commonDir: commonDir,
		})

		return isValidGitDir(ctx, cleanGitDir, commonDir, boundary, remainingTotal, fp)
	}

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if boundary != "" && !safepath.IsWithinRoot(boundary, dir) {
			break
		}

		foundValid := false

		dotGit := filepath.Join(dir, ".git")
		if _, lerr := os.Lstat(dotGit); lerr == nil {
			resolved, rerr := resolveContainedGitDirPath(ctx, dotGit, boundary, remainingTotal, fp)
			if rerr != nil {
				return nil, rerr
			}
			if resolved != "" {
				valid, verr := addAndValidateCandidate(resolved)
				if verr != nil {
					return nil, verr
				}
				if valid {
					foundValid = true
				}
			}
		} else if errors.Is(lerr, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(dotGit)
			}
		} else {
			return nil, fmt.Errorf("failed to stat %q: %w", dotGit, lerr)
		}

		if isBareGitDir(dir) || isBareGitDirWithCommonDir(dir) {
			valid, verr := addAndValidateCandidate(dir)
			if verr != nil {
				return nil, verr
			}
			if valid {
				foundValid = true
			}
		} else if fp != nil {
			fp.recordLstat(filepath.Join(dir, "HEAD"))
		}

		if boundary == "" && foundValid {
			break
		}
		if boundary != "" && dir == boundary {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return results, nil
}

func appendGitDirConfigSources(sources []gitConfigSource, gitDir, commonDir string, seenSources, seenModules map[string]bool, remainingModules *int, fp *gitValidationFingerprint) []gitConfigSource {
	cleanGitDir := filepath.Clean(gitDir)
	cleanCommonDir := ""
	if commonDir != "" {
		cleanCommonDir = filepath.Clean(commonDir)
	}
	addSource := func(p, owningGitDir string) {
		cleaned := filepath.Clean(p)
		key := cleaned + "\x00" + owningGitDir
		if !seenSources[key] {
			seenSources[key] = true
			sources = append(sources, gitConfigSource{path: cleaned, gitDir: owningGitDir})
		}
	}

	addSource(filepath.Join(cleanGitDir, "config"), cleanGitDir)
	if cleanCommonDir != "" {
		addSource(filepath.Join(cleanCommonDir, "config"), cleanGitDir)
	}
	addSource(filepath.Join(cleanGitDir, "config.worktree"), cleanGitDir)

	if *remainingModules > 0 {
		modPaths := collectGitModulesConfigPaths(filepath.Join(cleanGitDir, "modules"), seenModules, *remainingModules, fp)
		for _, mp := range modPaths {
			addSource(mp, filepath.Dir(mp))
		}
		*remainingModules -= len(modPaths)
	}
	if cleanCommonDir != "" && cleanCommonDir != cleanGitDir && *remainingModules > 0 {
		commonModPaths := collectGitModulesConfigPaths(filepath.Join(cleanCommonDir, "modules"), seenModules, *remainingModules, fp)
		for _, mp := range commonModPaths {
			addSource(mp, filepath.Dir(mp))
		}
		*remainingModules -= len(commonModPaths)
	}
	return sources
}

func gitDirsConfigSourcesWithFingerprint(dirs []containedGitDirs, fp *gitValidationFingerprint) []gitConfigSource {
	var sources []gitConfigSource
	seenSources := make(map[string]bool)
	seenModules := make(map[string]bool)
	remaining := maxGitModulesConfigFiles
	for _, d := range dirs {
		if d.gitDir == "" {
			continue
		}
		sources = appendGitDirConfigSources(sources, d.gitDir, d.commonDir, seenSources, seenModules, &remaining, fp)
	}
	return sources
}

func parseGitConfigHeader(line string) (section, subsection, rest string, ok bool) {
	if !strings.HasPrefix(line, "[") {
		return "", "", "", false
	}
	inQuote := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(line); i++ {
		c := line[i]
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
			continue
		}
		if c == ']' {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return "", "", "", false
	}
	inner := strings.TrimSpace(line[1:closeIdx])
	rest = strings.TrimSpace(line[closeIdx+1:])
	if inner == "" || strings.ContainsAny(inner, "\x00\r\n") {
		return "", "", "", false
	}
	if before, after, ok := strings.Cut(inner, `"`); ok {
		section = strings.ToLower(strings.TrimSpace(before))
		subPart := after
		var sb strings.Builder
		esc := false
		for i := 0; i < len(subPart); i++ {
			c := subPart[i]
			if esc {
				sb.WriteByte(c)
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				break
			}
			sb.WriteByte(c)
		}
		subsection = sb.String()
		return section, subsection, rest, section != ""
	}
	if before, after, ok := strings.Cut(inner, "."); ok {
		section = strings.ToLower(strings.TrimSpace(before))
		subsection = strings.ToLower(strings.TrimSpace(after))
		return section, subsection, rest, section != ""
	}
	section = strings.ToLower(inner)
	return section, "", rest, section != ""
}

func isValidGitConfigKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

func parseGitConfigKeyValue(line string) (key, val string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' || line[0] == ';' {
		return "", "", false
	}
	before, after, ok := strings.Cut(line, "=")
	if !ok {
		// Boolean shorthand key without '=' (implies true in Git config)
		rawKey := line
		if idx := strings.IndexAny(rawKey, "#;"); idx >= 0 {
			rawKey = rawKey[:idx]
		}
		key = strings.ToLower(strings.TrimSpace(rawKey))
		if !isValidGitConfigKey(key) {
			return "", "", false
		}
		return key, "true", true
	}
	key = strings.ToLower(strings.TrimSpace(before))
	if !isValidGitConfigKey(key) {
		return "", "", false
	}
	rawVal := strings.TrimLeft(after, " \t")
	var sb strings.Builder
	var pendingSpace strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(rawVal); i++ {
		c := rawVal[i]
		if escaped {
			if pendingSpace.Len() > 0 {
				sb.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			switch c {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'b':
				sb.WriteByte('\b')
			default:
				sb.WriteByte(c)
			}
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			if !inQuote && pendingSpace.Len() > 0 {
				sb.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			inQuote = !inQuote
			continue
		}
		if !inQuote {
			if c == '#' || c == ';' {
				break
			}
			if c == ' ' || c == '\t' {
				pendingSpace.WriteByte(c)
				continue
			}
		}
		if pendingSpace.Len() > 0 {
			sb.WriteString(pendingSpace.String())
			pendingSpace.Reset()
		}
		sb.WriteByte(c)
	}
	if inQuote || escaped {
		return "", "", false
	}
	return key, sb.String(), true
}

func joinGitConfigContinuationLines(content string) []string {
	rawLines := strings.Split(content, "\n")
	out := make([]string, 0, len(rawLines))
	var acc strings.Builder
	continuing := false
	inQuote := false
	for _, raw := range rawLines {
		line := strings.TrimSuffix(raw, "\r")
		escaped := false
		commented := false
		for i := 0; i < len(line); i++ {
			c := line[i]
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = !inQuote
				continue
			}
			if !inQuote && (c == '#' || c == ';') {
				commented = true
				break
			}
		}
		if !commented && escaped {
			acc.WriteString(line[:len(line)-1])
			continuing = true
			continue
		}
		if continuing {
			acc.WriteString(line)
			out = append(out, acc.String())
			acc.Reset()
			continuing = false
		} else {
			out = append(out, line)
		}
		inQuote = false
	}
	if continuing {
		out = append(out, acc.String())
	}
	return out
}

// maxGitConfigIncludeDepth is strictly greater than Git's MAX_INCLUDE_DEPTH (10)
// so that all include chains Git can follow are scanned, while deeper chains fail closed.
const maxGitConfigIncludeDepth = 16

func collectDangerousGitConfigOverrides(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
	overrides, _, err := collectDangerousGitConfigOverridesWithFingerprint(ctx, startDir, boundaryRoot, 0)
	return overrides, err
}

func collectDangerousGitConfigOverridesWithFingerprint(ctx context.Context, startDir, boundaryRoot string, maxFingerprintPaths int) ([]gitConfigOverride, *gitValidationFingerprint, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	canonicalBoundary, err := canonicalizeGitBoundary(boundaryRoot)
	if err != nil {
		return nil, nil, err
	}
	var fp *gitValidationFingerprint
	if maxFingerprintPaths > 0 {
		fp = newGitValidationFingerprint(maxFingerprintPaths)
	}
	remainingTotal := int64(maxGitConfigTotalBytes)
	dirs, err := resolveContainedGitDirsWithFingerprint(ctx, startDir, canonicalBoundary, &remainingTotal, fp)
	if err != nil {
		return nil, nil, err
	}
	if len(dirs) == 0 {
		if fp != nil {
			fp.finalize()
		}
		return nil, fp, nil
	}
	overrides, err := scanDangerousGitConfigSourcesWithFingerprint(ctx, gitDirsConfigSourcesWithFingerprint(dirs, fp), canonicalBoundary, &remainingTotal, fp)
	if err != nil {
		return nil, nil, err
	}
	if fp != nil {
		fp.finalize()
	}
	return overrides, fp, nil
}

func scanDangerousGitConfigSourcesWithFingerprint(ctx context.Context, cfgSources []gitConfigSource, canonicalBoundary string, remainingTotal *int64, fp *gitValidationFingerprint) ([]gitConfigOverride, error) {
	if len(cfgSources) == 0 {
		return nil, nil
	}

	visited := make(map[string]bool)
	seenOverride := make(map[string]bool)
	var overrides []gitConfigOverride

	addOverride := func(key, val string) error {
		if strings.ContainsAny(key, "\x00\n\r") || strings.ContainsAny(val, "\x00\n\r") {
			return fmt.Errorf("git config override contains invalid control byte in key %q", key)
		}
		dedupKey := key + "\x00" + val
		if !seenOverride[dedupKey] {
			seenOverride[dedupKey] = true
			overrides = append(overrides, gitConfigOverride{key: key, value: val})
		}
		return nil
	}

	var scan func(cfgPath, cfgGitDir string, depth int) error
	scan = func(cfgPath, cfgGitDir string, depth int) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		absCfg := filepath.Clean(cfgPath)
		visitKey := absCfg + "\x00" + cfgGitDir
		if visited[visitKey] {
			return nil
		}
		if depth > maxGitConfigIncludeDepth {
			return fmt.Errorf("git config include depth exceeds limit (%d) at %s", maxGitConfigIncludeDepth, absCfg)
		}
		visited[visitKey] = true

		data, err := readBoundedGitConfigFileWithFingerprint(ctx, absCfg, canonicalBoundary, maxGitConfigFileBytes, remainingTotal, fp)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return fmt.Errorf("git config contains NUL byte in %s", absCfg)
		}

		section := ""
		subsection := ""
		handleKV := func(k, v string) error {
			switch section {
			case "core":
				if subsection == "" && k == "worktree" {
					if err := validateGitCoreWorktree(v, cfgGitDir, canonicalBoundary, fp); err != nil {
						return err
					}
				}
			case "filter":
				if subsection != "" && (k == "clean" || k == "smudge" || k == "process") {
					if err := addOverride("filter."+subsection+"."+k, ""); err != nil {
						return err
					}
					if err := addOverride("filter."+subsection+".required", "false"); err != nil {
						return err
					}
				}
			case "diff":
				if subsection != "" && (k == "command" || k == "textconv") {
					if err := addOverride("diff."+subsection+"."+k, ""); err != nil {
						return err
					}
				}
			case "gpg":
				if subsection != "" && k == "program" {
					if err := addOverride("gpg."+subsection+".program", "false"); err != nil {
						return err
					}
				}
			case "remote":
				if subsection != "" {
					switch k {
					case "uploadpack", "receivepack":
						if err := addOverride("remote."+subsection+"."+k, "false"); err != nil {
							return err
						}
					case "proxy":
						if err := addOverride("remote."+subsection+".proxy", ""); err != nil {
							return err
						}
					case "promisor":
						if err := addOverride("remote."+subsection+".promisor", "false"); err != nil {
							return err
						}
					}
				}
			case "include", "includeif":
				if k == "path" && v != "" {
					incPath, expanded, err := expandGitConfigTildePath(v, "git config "+section+".path")
					if err != nil {
						return err
					}
					if !expanded && !filepath.IsAbs(incPath) {
						incPath = filepath.Join(filepath.Dir(absCfg), incPath)
					}
					if err := scan(incPath, cfgGitDir, depth+1); err != nil {
						return err
					}
				}
			}
			return nil
		}

		content := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
		for _, rawLine := range joinGitConfigContinuationLines(content) {
			rest := strings.TrimSpace(rawLine)
			if rest == "" || rest[0] == '#' || rest[0] == ';' {
				continue
			}
			for rest != "" && rest[0] == '[' {
				sec, sub, nextRest, ok := parseGitConfigHeader(rest)
				if !ok {
					return fmt.Errorf("malformed git config header in %s", absCfg)
				}
				section = sec
				subsection = sub
				rest = strings.TrimSpace(nextRest)
				if rest == "" || rest[0] == '#' || rest[0] == ';' {
					rest = ""
					break
				}
			}
			if rest == "" {
				continue
			}
			k, v, ok := parseGitConfigKeyValue(rest)
			if !ok {
				return fmt.Errorf("malformed git config entry in %s", absCfg)
			}
			if err := handleKV(k, v); err != nil {
				return err
			}
		}
		return nil
	}

	for _, src := range cfgSources {
		if err := scan(src.path, src.gitDir, 0); err != nil {
			return nil, err
		}
	}
	return overrides, nil
}

var (
	collectGitConfigOverridesFn       = collectDangerousGitConfigOverrides
	defaultCollectGitConfigOverridesP = reflect.ValueOf(collectDangerousGitConfigOverrides).Pointer()
)

func isDefaultCollectGitConfigOverridesFn() bool {
	if collectGitConfigOverridesFn == nil {
		return false
	}
	return reflect.ValueOf(collectGitConfigOverridesFn).Pointer() == defaultCollectGitConfigOverridesP
}

func (s *sandbox) gitBoundaryRoot() string {
	if s.configuredRoot != "" {
		return s.configuredRoot
	}
	return s.root
}

func (s *sandbox) getValidatedGitConfigOverrides(boundaryRoot string) ([]gitConfigOverride, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
	}
	key := gitValidationCacheKey{
		root:         s.root,
		boundaryRoot: boundaryRoot,
	}
	if !s.gitValidationCacheDisabled && s.gitValidationCache != nil {
		if cached, ok := s.gitValidationCache[key]; ok {
			return cloneGitConfigOverrides(cached.overrides), nil
		}
	}

	globalCacheAllowed := !s.gitValidationCacheDisabled &&
		!globalJobs.HasRunningJobs() &&
		isDefaultCollectGitConfigOverridesFn() &&
		strings.TrimSpace(s.root) != ""

	var globalKey gitValidationCacheKey
	hasGlobalKey := false
	if globalCacheAllowed {
		canonBoundary, berr := canonicalizeGitBoundary(boundaryRoot)
		if berr == nil {
			if canonStart, serr := safepath.ResolveCanonicalPath(s.root); serr == nil {
				globalKey = gitValidationCacheKey{
					root:         canonStart,
					boundaryRoot: canonBoundary,
				}
				hasGlobalKey = true
				if cached, fp, ok := globalGitValidation.getVerifiedWithFingerprint(globalKey); ok {
					if s.gitValidationCache == nil {
						s.gitValidationCache = make(map[gitValidationCacheKey]globalGitValidationCacheEntry, 1)
					}
					s.gitValidationCache[key] = globalGitValidationCacheEntry{
						overrides:   cloneGitConfigOverrides(cached),
						fingerprint: fp,
					}
					return cached, nil
				}
			}
		}
	}

	var (
		overrides []gitConfigOverride
		fp        *gitValidationFingerprint
		err       error
	)
	if globalCacheAllowed && hasGlobalKey {
		overrides, fp, err = collectDangerousGitConfigOverridesWithFingerprint(s.ctx, s.root, boundaryRoot, globalGitValidation.maxFingerprintPaths())
	} else {
		overrides, err = collectGitConfigOverridesFn(s.ctx, s.root, boundaryRoot)
	}
	if err != nil {
		return nil, err
	}
	if globalCacheAllowed && hasGlobalKey && fp != nil && !globalJobs.HasRunningJobs() {
		globalGitValidation.put(globalKey, overrides, fp)
	}
	if !s.gitValidationCacheDisabled {
		if s.gitValidationCache == nil {
			s.gitValidationCache = make(map[gitValidationCacheKey]globalGitValidationCacheEntry, 1)
		}
		s.gitValidationCache[key] = globalGitValidationCacheEntry{
			overrides:   cloneGitConfigOverrides(overrides),
			fingerprint: fp,
		}
	}
	return cloneGitConfigOverrides(overrides), nil
}

func (s *sandbox) runGit(args ...string) (string, error) {
	out, _, err := s.runGitWithLimit(0, args...)
	return out, err
}

func (s *sandbox) runGitWithLimit(maxLines int, args ...string) (string, bool, error) {
	safeArgs := []string{
		"--no-pager",
		"--no-optional-locks",
		"--no-lazy-fetch",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.pager=cat",
		"-c", "core.editor=false",
		"-c", "core.sshCommand=false",
		"-c", "core.alternateRefsCommand=false",
		"-c", "diff.external=",
		"-c", "diff.submodule=short",
		"-c", "diff.ignoreSubmodules=all",
		"-c", "status.submoduleSummary=false",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "uploadpack.packObjectsHook=",
		"-c", "core.attributesFile=" + os.DevNull,
		"-c", "log.showSignature=false",
		"-c", "gpg.program=false",
		"-c", "gpg.openpgp.program=false",
		"-c", "gpg.x509.program=false",
		"-c", "gpg.ssh.program=false",
	}
	boundaryRoot := s.gitBoundaryRoot()
	ceilingDir := ""
	if boundaryRoot != "" {
		if parent := filepath.Dir(boundaryRoot); parent != boundaryRoot {
			ceilingDir = parent
		}
	}
	dynOverrides, err := s.getValidatedGitConfigOverrides(boundaryRoot)
	if err != nil {
		return "", false, err
	}
	fullArgs := make([]string, 0, len(safeArgs)+len(args))
	fullArgs = append(fullArgs, safeArgs...)
	fullArgs = append(fullArgs, args...)

	parentCtx := s.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	gitCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	cmd := exec.CommandContext(gitCtx, "git", fullArgs...)
	cmd.Dir = s.root
	cmd.Env = gitSafeEnv(dynOverrides, ceilingDir)
	cmd.WaitDelay = 2 * time.Second
	stdout := &quotaBoundedWriter{
		maxBytes: maxReadBytesPerExec,
		maxLines: maxLines,
		ledger:   s.ledger,
		cancel:   cancel,
	}
	stderr := &cappedSyncBuffer{maxSize: maxGitStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err = cmd.Run()
	quotaErr, linesExceeded := stdout.status()
	if quotaErr != nil {
		return "", false, quotaErr
	}
	if linesExceeded && parentCtx.Err() == nil {
		return stdout.String(), true, nil
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		} else if stderr.Total() > maxGitStderrBytes {
			msg += fmt.Sprintf(" ... [stderr truncated: showed %d/%d bytes]", maxGitStderrBytes, stderr.Total())
		}
		return stdout.String(), false, errors.New(msg)
	}
	return stdout.String(), false, nil
}

func validateGitRef(ref, fnName string) error {
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%s: revision %q cannot start with '-'", fnName, ref)
	}
	if strings.ContainsAny(ref, "\x00\n\r") {
		return fmt.Errorf("%s: revision contains invalid control characters", fnName)
	}
	return nil
}

func formatJSVal(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	exported := normalizeExportedResult(v.Export(), 0)
	switch val := exported.(type) {
	case string:
		return val
	case int64, float64, bool:
		return fmt.Sprint(val)
	default:
		return marshalCompactNoEscape(val)
	}
}

const (
	maxJSArrayLen     = 10000
	maxJSArrayInitCap = 64
	maxSHQuoteDepth   = 16
)

func jsArrayLength(vm *goja.Runtime, obj *goja.Object, maxLen int, fnSig string) int {
	lenVal := obj.Get("length")
	if lenVal == nil || goja.IsUndefined(lenVal) || goja.IsNull(lenVal) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: invalid array length", fnSig)))
	}
	f := lenVal.ToFloat()
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f {
		panic(vm.NewTypeError(fmt.Sprintf("%s: invalid array length %v", fnSig, f)))
	}
	if f > float64(maxLen) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: array length %.0f exceeds maximum of %d", fnSig, f, maxLen)))
	}
	return int(f)
}

func boundedSliceCap(n int) int {
	if n <= 0 {
		return 0
	}
	if n > maxJSArrayInitCap {
		return maxJSArrayInitCap
	}
	return n
}

func checkJSLoopCtx(vm *goja.Runtime, ctx context.Context, i int) {
	if ctx != nil && i&255 == 0 {
		if err := ctx.Err(); err != nil {
			panic(vm.NewGoError(err))
		}
	}
}

func extractStringSlice(vm *goja.Runtime, ctx context.Context, v goja.Value, fnSig string) []string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	if obj, ok := v.(*goja.Object); ok {
		if obj.ClassName() == "Array" {
			n := jsArrayLength(vm, obj, maxJSArrayLen, fnSig)
			out := make([]string, 0, boundedSliceCap(n))
			for i := range n {
				checkJSLoopCtx(vm, ctx, i)
				item := obj.Get(strconv.Itoa(i))
				if item != nil && !goja.IsUndefined(item) && !goja.IsNull(item) {
					out = append(out, item.String())
				}
			}
			return out
		}
		return nil
	}
	if s, ok := v.Export().(string); ok && s != "" {
		return []string{s}
	}
	return nil
}

func parseRegexArg(vm *goja.Runtime, arg0 goja.Value, fnSig string) (string, *regexp.Regexp) {
	if arg0 == nil || goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		panic(vm.NewTypeError(fnSig + " requires a string or RegExp as argument 1"))
	}
	var rawPattern string
	if obj, ok := arg0.(*goja.Object); ok {
		if obj.ClassName() == "RegExp" {
			src := obj.Get("source").String()
			flags := ""
			if fv := obj.Get("flags"); fv != nil && !goja.IsUndefined(fv) {
				flags = fv.String()
			}
			prefix := ""
			if strings.Contains(flags, "i") {
				prefix += "i"
			}
			if strings.Contains(flags, "m") {
				prefix += "m"
			}
			if prefix != "" {
				rawPattern = "(?" + prefix + ")" + src
			} else {
				rawPattern = src
			}
		} else {
			panic(vm.NewTypeError(fnSig + ": first argument must be a string or RegExp"))
		}
	} else if _, ok := arg0.Export().(string); ok {
		rawPattern = arg0.String()
	} else {
		panic(vm.NewTypeError(fnSig + ": first argument must be a string or RegExp"))
	}
	re, err := regexp.Compile(rawPattern)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%s invalid regex %q: %w", fnSig, rawPattern, err)))
	}
	return rawPattern, re
}

func toJSArrayWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	arr := vm.NewArray()
	for i, item := range items {
		_ = arr.Set(fmt.Sprintf("%d", i), vm.ToValue(item))
	}
	for k, v := range props {
		_ = arr.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	return arr
}

func formatCallerSnippet(line string) string {
	snip := strings.TrimSpace(line)
	if len(snip) > 160 {
		return snip[:160] + "..."
	}
	return snip
}

func flattenSearchResults[T any](perFile [][]T, maxCount int) ([]T, bool) {
	results := make([]T, 0, boundedSliceCap(maxCount))
	for _, batch := range perFile {
		for _, item := range batch {
			if len(results) >= maxCount {
				return results, true
			}
			results = append(results, item)
		}
	}
	return results, false
}

// checkSwappedGrepArgs catches swapped (filePath, regex) arguments instead of silently returning [].
func checkSwappedGrepArgs(vm *goja.Runtime, sb *sandbox, opts searchCallOpts, entries []walkedFile, rawPattern, fnName, sig string) {
	if opts.hasGlobArg && len(entries) == 0 {
		if abs0, _, rerr := sb.resolvePath(rawPattern); rerr == nil {
			if _, serr := os.Stat(abs0); serr == nil {
				panic(vm.NewTypeError(fmt.Sprintf("%s: globPattern %q matched 0 files, while first arg %q is an existing path — arguments look swapped; signature is %s", fnName, opts.globPat, rawPattern, sig)))
			}
		}
	}
}

func extractGitPathsOpt(vm *goja.Runtime, ctx context.Context, obj *goja.Object, fnName string) []string {
	if pv := obj.Get("path"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
		return extractStringSlice(vm, ctx, pv, fnName)
	}
	if pv := obj.Get("paths"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
		return extractStringSlice(vm, ctx, pv, fnName)
	}
	return nil
}

func runGitWithPaths(vm *goja.Runtime, sb *sandbox, args []string, paths []string, maxLines int) goja.Value {
	if len(paths) > 0 {
		args = append(args, "--")
		for _, p := range paths {
			_, rel, err := sb.resolvePath(p)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			args = append(args, rel)
		}
	}
	out, truncated, err := sb.runGitWithLimit(maxLines, args...)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if truncated {
		return vm.ToValue(strings.TrimSuffix(out, "\n") + fmt.Sprintf("\n... [truncated: showed %d/%d+ lines]", maxLines, maxLines+1))
	}
	return vm.ToValue(limitOutputLines(strings.TrimSpace(out), maxLines))
}

type searchCallOpts struct {
	globPat     string
	hasGlobArg  bool
	maxCount    int
	maxLines    int
	includeText bool
	ignore      []string
}

func parseSearchCallOpts(vm *goja.Runtime, ctx context.Context, args []goja.Value, sig string, defaultMax int, maxKeys ...string) searchCallOpts {
	res := searchCallOpts{
		globPat:  "**/*",
		maxCount: defaultMax,
		maxLines: 200,
	}
	applyObj := func(obj *goja.Object) {
		if gv := obj.Get("glob"); gv != nil && !goja.IsUndefined(gv) && !goja.IsNull(gv) {
			if _, isObj := gv.(*goja.Object); !isObj {
				if s, ok := gv.Export().(string); ok && s != "" {
					res.globPat = s
					res.hasGlobArg = true
				}
			}
		} else if pv := obj.Get("pattern"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
			if _, isObj := pv.(*goja.Object); !isObj {
				if s, ok := pv.Export().(string); ok && s != "" {
					res.globPat = s
					res.hasGlobArg = true
				}
			}
		}
		for _, k := range maxKeys {
			if mv := obj.Get(k); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
				if n := int(mv.ToInteger()); n > 0 {
					res.maxCount = n
					break
				}
			}
		}
		if ml := obj.Get("maxLines"); ml != nil && !goja.IsUndefined(ml) && !goja.IsNull(ml) {
			if n := int(ml.ToInteger()); n > 0 {
				res.maxLines = n
			}
		}
		if it := obj.Get("includeText"); it != nil && !goja.IsUndefined(it) && !goja.IsNull(it) {
			res.includeText = it.ToBoolean()
		}
		if ig := obj.Get("ignore"); ig != nil && !goja.IsUndefined(ig) && !goja.IsNull(ig) {
			res.ignore = extractStringSlice(vm, ctx, ig, sig)
		}
	}

	if len(args) >= 2 && !goja.IsUndefined(args[1]) && !goja.IsNull(args[1]) {
		arg1 := args[1]
		if obj, ok := arg1.(*goja.Object); ok {
			if obj.ClassName() != "RegExp" {
				applyObj(obj)
			} else {
				panic(vm.NewTypeError(sig + ": second argument must be a glob string, options object, or max count"))
			}
		} else {
			switch exp := arg1.Export().(type) {
			case string:
				if exp != "" {
					res.globPat = exp
					res.hasGlobArg = true
				}
			case int64, float64, int:
				if n := int(arg1.ToInteger()); n > 0 {
					res.maxCount = n
				}
			default:
				panic(vm.NewTypeError(sig + ": second argument must be a glob string, options object, or max count"))
			}
		}
	}
	if len(args) >= 3 && !goja.IsUndefined(args[2]) && !goja.IsNull(args[2]) {
		arg2 := args[2]
		if obj, ok := arg2.(*goja.Object); ok {
			applyObj(obj)
		} else if n := int(arg2.ToInteger()); n > 0 {
			res.maxCount = n
		}
	}
	return res
}

func (sb *sandbox) scanEntriesParallel(entries []walkedFile, maxCount int, fn func(idx int, rel string, data []byte) int) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	var skippedLarge atomic.Int64
	err := runParallelScan(sb.ctx, len(entries), maxCount, func(idx int, scratch []byte) (int, []byte, error) {
		entry := entries[idx]
		abs := entry.abs
		if !entry.verified || abs == "" {
			var err error
			abs, _, err = sb.resolvePath(entry.rel)
			if err != nil {
				return 0, scratch, nil
			}
		}
		var data []byte
		if stagedData, ok := sb.staged[abs]; ok {
			if int64(len(stagedData)) > maxScanFileBytes {
				skippedLarge.Add(1)
				return 0, scratch, nil
			}
			if bytes.IndexByte(stagedData, 0) != -1 {
				return 0, scratch, nil
			}
			data = stagedData
		} else {
			var isBinary bool
			var err error
			data, _, isBinary, err = sb.readDiskFileForScanInto(abs, scratch, maxScanFileBytes)
			scratch = data
			if err != nil {
				if errors.Is(err, errFileTooLarge) {
					skippedLarge.Add(1)
				} else if errors.Is(err, errReadQuotaExceeded) {
					return 0, scratch, err
				}
				return 0, scratch, nil
			}
			if isBinary {
				return 0, scratch, nil
			}
		}
		return fn(idx, entry.rel, data), scratch, nil
	})
	return int(skippedLarge.Load()), err
}

func extractBaseSymbolName(query string) string {
	s := strings.TrimSpace(query)
	if strings.HasPrefix(s, "(") {
		if idx := strings.LastIndex(s, ")."); idx >= 0 && idx+2 < len(s) {
			return strings.TrimSpace(s[idx+2:])
		}
	}
	prefix := s
	if p := strings.IndexByte(prefix, '('); p >= 0 {
		prefix = prefix[:p]
	}
	if idx := strings.LastIndexByte(prefix, '.'); idx >= 0 && idx+1 < len(s) {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}

func resolveCanonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("does not exist or is not a directory: %s", abs)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(real), nil
}

func resolveActiveConfiguredRoot(req ExecRequest) (string, error) {
	raw := strings.TrimSpace(req.ConfiguredRoot)
	if raw == "" {
		raw = strings.TrimSpace(getConfiguredRoot())
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("CODE_MODE_CWD"))
	}
	if raw == "" {
		return "", nil
	}
	return resolveCanonicalDir(raw)
}

var (
	syntaxLineColRe   = regexp.MustCompile(`Line (\d+):(\d+)`)
	syntaxAtLineColRe = regexp.MustCompile(`at [^:\s]*:(\d+):(\d+)`)
)

func toJSValue(vm *goja.Runtime, v any) goja.Value {
	switch x := v.(type) {
	case nil:
		return goja.Null()
	case map[string]any:
		obj := vm.NewObject()
		for k, val := range x {
			_ = obj.Set(k, toJSValue(vm, val))
		}
		return obj
	case map[string]string:
		obj := vm.NewObject()
		for k, val := range x {
			_ = obj.Set(k, val)
		}
		return obj
	case []any:
		arr := vm.NewArray()
		for i, item := range x {
			_ = arr.Set(strconv.Itoa(i), toJSValue(vm, item))
		}
		return arr
	case []string:
		arr := vm.NewArray()
		for i, item := range x {
			_ = arr.Set(strconv.Itoa(i), item)
		}
		return arr
	default:
		return vm.ToValue(v)
	}
}

func extractSyntaxErrorLocation(err error, errText string) (line, col int, ok bool) {
	var cse *goja.CompilerSyntaxError
	if errors.As(err, &cse) && cse.File != nil {
		pos := cse.File.Position(cse.Offset)
		if pos.Line > 0 {
			return pos.Line, pos.Column, true
		}
	}
	for _, re := range []*regexp.Regexp{syntaxLineColRe, syntaxAtLineColRe} {
		if m := re.FindStringSubmatch(errText); len(m) == 3 {
			l, errL := strconv.Atoi(m[1])
			c, errC := strconv.Atoi(m[2])
			if errL == nil && errC == nil && l > 0 {
				return l, c, true
			}
		}
	}
	return 0, 0, false
}

func formatSyntaxErrorSnippet(code string, line, col int) string {
	if line < 1 || code == "" {
		return ""
	}
	norm := strings.ReplaceAll(code, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) == 0 {
		return ""
	}

	errLine := line
	pastEOF := false
	if errLine > len(lines) {
		errLine = len(lines)
		pastEOF = true
	}

	startLine := max(1, errLine-1)
	if len(lines) >= 3 && (pastEOF || (errLine == len(lines) && strings.TrimSpace(lines[errLine-1]) == "")) {
		startLine = max(1, errLine-2)
	}
	endLine := min(len(lines), errLine+1)
	width := len(strconv.Itoa(endLine))

	const maxDisplayRunes = 160
	var b strings.Builder
	for ln := startLine; ln <= endLine; ln++ {
		rawRunes := []rune(lines[ln-1])
		if ln != errLine {
			display := string(rawRunes)
			if len(rawRunes) > maxDisplayRunes {
				display = string(rawRunes[:maxDisplayRunes]) + "..."
			}
			fmt.Fprintf(&b, "  %*d | %s\n", width, ln, display)
			continue
		}

		displayRunes := rawRunes
		caretCol := col
		if len(rawRunes) > maxDisplayRunes {
			c := col
			if c < 1 {
				c = 1
			}
			if c > len(rawRunes)+1 {
				c = len(rawRunes) + 1
			}
			winStart := max(0, c-1-60)
			winEnd := min(len(rawRunes), winStart+maxDisplayRunes)
			if winEnd == len(rawRunes) {
				winStart = max(0, winEnd-maxDisplayRunes)
			}
			prefixDots := ""
			if winStart > 0 {
				prefixDots = "..."
			}
			suffixDots := ""
			if winEnd < len(rawRunes) {
				suffixDots = "..."
			}
			displayRunes = []rune(prefixDots + string(rawRunes[winStart:winEnd]) + suffixDots)
			if col >= 1 {
				caretCol = col - winStart + len(prefixDots)
			}
		}

		fmt.Fprintf(&b, "> %*d | %s\n", width, ln, string(displayRunes))
		if !pastEOF && caretCol >= 1 {
			caretIdx := caretCol - 1
			if caretIdx < 0 {
				caretIdx = 0
			}
			if caretIdx > len(displayRunes) {
				caretIdx = len(displayRunes)
			}
			var caret strings.Builder
			for i := 0; i < caretIdx; i++ {
				if displayRunes[i] == '\t' {
					caret.WriteByte('\t')
				} else {
					caret.WriteByte(' ')
				}
			}
			caret.WriteByte('^')
			fmt.Fprintf(&b, "  %*s | %s\n", width, "", caret.String())
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatGojaSyntaxError(code string, err error, lineOffset int, readOnly bool) string {
	errText := err.Error()
	if line, col, ok := extractSyntaxErrorLocation(err, errText); ok {
		userLine := line - lineOffset
		if userLine < 1 {
			userLine = 1
		}
		if lineOffset > 0 && userLine != line {
			errText = strings.Replace(errText, fmt.Sprintf("Line %d:%d", line, col), fmt.Sprintf("Line %d:%d", userLine, col), 1)
			errText = strings.Replace(errText, fmt.Sprintf(":%d:%d", line, col), fmt.Sprintf(":%d:%d", userLine, col), 1)
		}
		if snip := formatSyntaxErrorSnippet(code, userLine, col); snip != "" {
			errText += "\n" + snip
		}
	}
	if strings.Contains(errText, "SyntaxError") {
		if readOnly {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid async/await, import/export, and check backtick/template escaping]"
		} else {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid async/await, import/export, and check backtick/template escaping (or pass raw text via vars/files)]"
		}
	}
	return errText
}

func compileScript(code string) (prog *goja.Program, lineOffset int, err error) {
	prog, err = goja.Compile("", code, false)
	if err != nil && strings.Contains(err.Error(), "Illegal return statement") {
		prog, err = goja.Compile("", "(function(){\n"+code+"\n})()", false)
		return prog, 1, err
	}
	return prog, 0, err
}

type execConfig struct {
	maxOut     int
	timeoutMs  int
	allowShell bool
	atomic     bool
	hasCode    bool
	sessionID  string
}

func prepareExecConfig(req ExecRequest, start time.Time) (execConfig, *ExecResult) {
	maxOut := req.MaxOutByte
	if maxOut <= 0 {
		maxOut = defaultMaxOutByte
	}
	if maxOut > maxOutByteLimit {
		maxOut = maxOutByteLimit
	}

	// Fast-path continuation read from in-memory output cache without re-executing a script.
	if strings.TrimSpace(req.OutputId) != "" {
		res := serveCachedOutput(req, maxOut, start)
		return execConfig{}, &res
	}

	if req.ReadOnly && len(req.Files) > 0 {
		res := ExecResult{Error: "files parameter is disabled in read-only mode (code_read)", DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}

	hasCode := strings.TrimSpace(req.Code) != ""
	if !hasCode && len(req.Files) == 0 {
		msg := "code or files is required (or pass outputId to read a cached chunk)"
		if req.ReadOnly {
			msg = "code is required (or pass outputId to read a cached chunk)"
		}
		res := ExecResult{Error: msg, DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}

	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		if req.ReadOnly {
			timeoutMs = defaultReadTimeoutMs
		} else {
			timeoutMs = defaultExecTimeoutMs
		}
	}
	if timeoutMs > maxTimeoutMs {
		timeoutMs = maxTimeoutMs
	}

	allowShell := !req.ReadOnly && !req.DryRun
	if req.AllowShell != nil && !req.ReadOnly && !req.DryRun {
		allowShell = *req.AllowShell
	}
	atomic := true
	if req.Atomic != nil {
		atomic = *req.Atomic
	}

	return execConfig{
		maxOut:     maxOut,
		timeoutMs:  timeoutMs,
		allowShell: allowShell,
		atomic:     atomic,
		hasCode:    hasCode,
		sessionID:  strings.TrimSpace(req.SessionId),
	}, nil
}

func resolveExecWorkspaceRoot(req ExecRequest, sess *vmSession) (string, string, error) {
	configuredRoot, err := resolveActiveConfiguredRoot(req)
	if err != nil {
		return "", "", fmt.Errorf("invalid configured workspace root: %v", err)
	}

	root := strings.TrimSpace(req.Cwd)
	if root == "" && sess != nil && sess.cwd != "" {
		root = sess.cwd
	}
	if root == "" {
		root = strings.TrimSpace(req.FallbackCwd)
	}
	if root == "" && configuredRoot != "" {
		root = configuredRoot
	}
	if root == "" {
		if wd, err := os.Getwd(); err == nil {
			root = wd
		}
	}
	if root != "" && !filepath.IsAbs(root) && configuredRoot != "" {
		root = filepath.Join(configuredRoot, root)
	}
	absRoot, err := resolveCanonicalDir(root)
	if err != nil {
		return "", "", fmt.Errorf("invalid cwd: %v", err)
	}
	if configuredRoot != "" && !safepath.IsWithinRoot(configuredRoot, absRoot) {
		return "", "", fmt.Errorf("cwd %q escapes configured workspace root %q", root, configuredRoot)
	}
	return absRoot, configuredRoot, nil
}

func prepareExecSessionVM(sess *vmSession, configuredRoot, absRoot string) (*goja.Runtime, *scratchConsole, *sandboxHolder) {
	if sess != nil {
		if configuredRoot == "" || safepath.IsWithinRoot(configuredRoot, absRoot) {
			sess.cwd = absRoot
		}
		sess.lastUsed = time.Now()
		sess.evalCount++
		vm := sess.vm
		vm.ClearInterrupt()
		if sess.holder == nil {
			sess.holder = &sandboxHolder{}
		}
		return vm, sess.scratch, sess.holder
	}
	return newConfiguredVM(), newScratchConsole(defaultScratchMaxLines), &sandboxHolder{}
}

func newExecSandbox(req ExecRequest, cfg execConfig, absRoot, configuredRoot string, pinnedRoot *safepath.Root, ctx context.Context, scratch *scratchConsole) *sandbox {
	sb := &sandbox{
		root:            absRoot,
		realRoot:        absRoot,
		pinnedRoot:      pinnedRoot,
		configuredRoot:  configuredRoot,
		dryRun:          req.DryRun,
		readOnly:        req.ReadOnly,
		atomic:          cfg.atomic,
		diffMode:        normalizeDiffMode(req.DiffMode, req.DryRun),
		allowShell:      cfg.allowShell,
		timeout:         time.Duration(cfg.timeoutMs) * time.Millisecond,
		out:             &boundedBuffer{limit: cfg.maxOut},
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		committedData:   make(map[string][]byte),
		staged:          make(map[string][]byte),
		netDiffCache:    make(map[string]cachedNetDiff),
		ctx:             ctx,
		ledger:          newExecLedger(),
		scratch:         scratch,
	}
	if globalJobs.HasRunningJobs() {
		sb.dirCache.Disable()
	}
	return sb
}

func bindExecHostAPIs(vm *goja.Runtime, sess *vmSession, holder *sandboxHolder, sb *sandbox) {
	if sess == nil {
		bindHostAPIs(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly, sb.allowShell)
	} else if !sess.hostAPIsBound || sess.boundReadOnly != sb.readOnly {
		sess.dollarFn = bindHostAPIs(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly, sb.allowShell)
		sess.hostAPIsBound = true
		sess.boundReadOnly = sb.readOnly
		sess.boundAllowShell = sb.allowShell
	} else if !sb.readOnly && sess.boundAllowShell != sb.allowShell {
		if sb.allowShell {
			_ = vm.Set("$", sess.dollarFn)
		} else {
			_ = vm.Set("$", goja.Undefined())
		}
		sess.boundAllowShell = sb.allowShell
	}
}

func bindExecGlobals(vm *goja.Runtime, req ExecRequest, sess *vmSession) {
	// Bind per-invocation vars global (always a fresh JS object so values never leak across session turns).
	if req.Vars != nil {
		_ = vm.Set("vars", toJSValue(vm, req.Vars))
	} else {
		_ = vm.Set("vars", vm.NewObject())
	}
	if len(req.Files) == 0 && sess != nil && sess.boundFilesGlobal {
		_ = vm.GlobalObject().Delete("files")
		sess.boundFilesGlobal = false
	}
}

func attachCommittedDiffs(sb *sandbox, res *ExecResult) {
	if len(sb.committedOnDisk) > 0 {
		edited, diffs := sb.computeNetDiffs(true)
		res.EditedFiles = edited
		res.Diffs = diffs
		res.SyntaxWarnings = sb.syntaxWarnings
	}
}

func stageRequestFiles(sb *sandbox, vm *goja.Runtime, sess *vmSession, req ExecRequest, cfg execConfig, start time.Time) *ExecResult {
	if len(req.Files) == 0 {
		return nil
	}
	// Stage optional top-level files map through the exact same workspace-jailed atomic/dryRun pipeline as fs.write.
	filePaths := make([]string, 0, len(req.Files))
	for p := range req.Files {
		filePaths = append(filePaths, p)
	}
	slices.Sort(filePaths)
	for _, relPath := range filePaths {
		if valErr := validateFilesMapPath(relPath); valErr != nil {
			res := ExecResult{
				DryRun:      sb.dryRun,
				SessionId:   cfg.sessionID,
				DurationMs:  time.Since(start).Milliseconds(),
				Error:       fmt.Sprintf("files[%q]: %v", relPath, valErr),
				maxOut:      cfg.maxOut,
				resolvedCwd: sb.root,
			}
			return &res
		}
	}
	_ = vm.Set("files", toJSValue(vm, req.Files))
	if sess != nil {
		sess.boundFilesGlobal = true
	}
	for _, relPath := range filePaths {
		data := []byte(req.Files[relPath])
		abs, rel, resolveErr := sb.resolvePath(relPath)
		var stageErr error
		if resolveErr != nil {
			stageErr = resolveErr
		} else if allowErr := sb.checkWriteAllowedData(abs, rel, data); allowErr != nil {
			stageErr = allowErr
		} else if wErr := sb.stageWriteResolved(abs, rel, data, nil, false); wErr != nil {
			stageErr = wErr
		}
		if stageErr != nil {
			rolledBack := sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0
			res := ExecResult{
				DryRun:               sb.dryRun,
				RolledBack:           rolledBack,
				CompletedBeforeError: sb.ledger.snapshotSteps(),
				SessionId:            cfg.sessionID,
				DurationMs:           time.Since(start).Milliseconds(),
				Error:                fmt.Sprintf("files[%q]: %v", relPath, stageErr),
				maxOut:               cfg.maxOut,
				resolvedCwd:          sb.root,
			}
			attachCommittedDiffs(sb, &res)
			return &res
		}
		sb.ledger.recordStep(fmt.Sprintf("files[%q]", rel))
	}
	return nil
}

func finalizeExecResult(sb *sandbox, val goja.Value, runErr error, cfg execConfig, start time.Time) ExecResult {
	stdout, truncated, totalBytes, shownBytes, nextOffset, fullText := sb.out.Render()
	outputId := ""
	if truncated && fullText != "" {
		outputId = globalOutputCache.put(fullText)
	}
	failedChecks := sb.ledger.formatFailedChecks()
	var runningJobs []JobSummary
	if !sb.readOnly && sb.allowShell {
		runningJobs = globalJobs.RunningSummaries()
	}

	res := ExecResult{
		Stdout:       stdout,
		Truncated:    truncated,
		TotalBytes:   totalBytes,
		ShownBytes:   shownBytes,
		OutputId:     outputId,
		NextOffset:   nextOffset,
		DryRun:       sb.dryRun,
		FailedChecks: failedChecks,
		RunningJobs:  runningJobs,
		SessionId:    cfg.sessionID,
		maxOut:       cfg.maxOut,
		resolvedCwd:  sb.root,
	}

	if runErr != nil {
		errText := runErr.Error()
		if strings.Contains(errText, "SyntaxError") {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid async/await, import/export, and check backtick/template escaping]"
		}
		res.RolledBack = sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0
		res.CompletedBeforeError = sb.ledger.snapshotSteps()
		res.DurationMs = time.Since(start).Milliseconds()
		res.Error = errText
		attachCommittedDiffs(sb, &res)
		return res
	}

	if commitErr := sb.commitStaged(); commitErr != nil {
		res.CompletedBeforeError = sb.ledger.snapshotSteps()
		res.DurationMs = time.Since(start).Milliseconds()
		res.Error = "atomic commit failed: " + commitErr.Error()
		return res
	}

	edited, diffs := sb.computeNetDiffs(false)
	res.EditedFiles = edited
	res.Diffs = diffs
	res.SyntaxWarnings = sb.syntaxWarnings
	res.DurationMs = time.Since(start).Milliseconds()
	if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
		res.Result = normalizeExportedResult(val.Export(), 0)
	}
	return res
}

func runCodeExec(req ExecRequest) ExecResult {
	start := time.Now()
	cfg, early := prepareExecConfig(req, start)
	if early != nil {
		return *early
	}

	var sess *vmSession
	if cfg.sessionID != "" {
		sess = globalSessionPool.acquire(cfg.sessionID, req.ReadOnly, req.ResetSession)
		sess.mu.Lock()
		defer sess.mu.Unlock()
	}

	absRoot, configuredRoot, err := resolveExecWorkspaceRoot(req, sess)
	if err != nil {
		return ExecResult{Error: err.Error(), maxOut: cfg.maxOut}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.timeoutMs)*time.Millisecond)
	defer cancel()

	vm, scratch, holder := prepareExecSessionVM(sess, configuredRoot, absRoot)

	var pinnedRoot *safepath.Root
	if !req.ReadOnly {
		pinnedRoot, err = safepath.OpenRoot(absRoot)
		if err != nil {
			return ExecResult{Error: fmt.Sprintf("invalid cwd: %v", err), maxOut: cfg.maxOut}
		}
		defer func() { _ = pinnedRoot.Close() }()
	}

	sb := newExecSandbox(req, cfg, absRoot, configuredRoot, pinnedRoot, ctx, scratch)
	defer sb.cleanupTmpDir()
	defer sb.closeZipCache()
	defer func() {
		if sb.allowShell && (sb.shellExecuted || globalJobs.HasRunningJobs()) {
			sb.invalidateGlobalWorkspaceCommonDirCache()
			sb.invalidateGlobalGitValidationCache()
		}
	}()

	timer := time.AfterFunc(sb.timeout, func() {
		vm.Interrupt(fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", cfg.timeoutMs, maxTimeoutMs))
	})
	defer timer.Stop()

	holder.set(sb)
	defer holder.set(nil)
	bindExecHostAPIs(vm, sess, holder, sb)
	bindExecGlobals(vm, req, sess)

	var prog *goja.Program
	if cfg.hasCode {
		var lineOffset int
		var compileErr error
		prog, lineOffset, compileErr = compileScript(req.Code)
		if compileErr != nil {
			return ExecResult{
				DryRun:      sb.dryRun,
				SessionId:   cfg.sessionID,
				DurationMs:  time.Since(start).Milliseconds(),
				Error:       formatGojaSyntaxError(req.Code, compileErr, lineOffset, sb.readOnly),
				maxOut:      cfg.maxOut,
				resolvedCwd: absRoot,
			}
		}
	}

	if stageRes := stageRequestFiles(sb, vm, sess, req, cfg, start); stageRes != nil {
		return *stageRes
	}

	var (
		val    goja.Value
		runErr error
	)
	if prog != nil {
		val, runErr = vm.RunProgram(prog)
	}
	return finalizeExecResult(sb, val, runErr, cfg, start)
}

func bindHostAPIs(vm *goja.Runtime, getSB func() *sandbox, readOnly bool, allowShell bool) goja.Value {
	// print / log / preview / console (with scratch ring buffer) / out budget helper
	printFn := func(call goja.FunctionCall) goja.Value {
		sb := getSB()
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = formatJSVal(a)
		}
		line := strings.Join(parts, " ")
		sb.out.WriteString(line + "\n")
		sb.scratch.Write(line)
		return goja.Undefined()
	}
	debugFn := func(call goja.FunctionCall) goja.Value {
		sb := getSB()
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = formatJSVal(a)
		}
		sb.scratch.Write(strings.Join(parts, " "))
		return goja.Undefined()
	}
	_ = vm.Set("print", printFn)
	_ = vm.Set("log", printFn)
	_ = vm.Set("preview", func(call goja.FunctionCall) goja.Value {
		_ = getSB()
		if len(call.Arguments) == 0 {
			return vm.ToValue("")
		}
		maxChars := 200
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			maxChars = int(call.Arguments[1].ToInteger())
		}
		return vm.ToValue(previewJSVal(call.Arguments[0], maxChars))
	})
	_ = vm.Set("console", map[string]any{
		"log":   printFn,
		"info":  printFn,
		"warn":  printFn,
		"error": printFn,
		"debug": debugFn,
		"tail": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			n := 20
			if len(call.Arguments) >= 1 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				n = int(call.Arguments[0].ToInteger())
			}
			return vm.ToValue(sb.scratch.Tail(n))
		},
		"buffer": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.scratch.Buffer())
		},
		"dropped": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.scratch.Dropped())
		},
		"clear": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			sb.scratch.Clear()
			return goja.Undefined()
		},
	})
	_ = vm.Set("out", map[string]any{
		"limit": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.out.limit)
		},
		"used": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.out.TotalBytes())
		},
		"remaining": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			rem := max(sb.out.limit-sb.out.TotalBytes(), 0)
			return vm.ToValue(rem)
		},
		"truncated": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.out.TotalBytes() > sb.out.limit)
		},
	})

	// fs API
	fsObj := map[string]any{
		"glob": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			pat := "**/*"
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				pat = call.Arguments[0].String()
			}
			maxFiles := 2000
			var ignore []string
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				arg1 := call.Arguments[1]
				if obj, ok := arg1.(*goja.Object); ok {
					if mv := obj.Get("maxFiles"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
						if n := int(mv.ToInteger()); n > 0 {
							maxFiles = n
						}
					}
					ignore = extractStringSlice(vm, sb.ctx, obj.Get("ignore"), "fs.glob")
				} else if n := int(arg1.ToInteger()); n > 0 {
					maxFiles = n
				}
			}
			files, truncated, err := sb.walkFiles(pat, maxFiles, ignore)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return toJSArrayWithProps(vm, files, map[string]any{"truncated": truncated})
		},
		"stat": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError("fs.stat(path) requires path"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if stagedData, ok := sb.staged[abs]; ok {
				return vm.ToValue(map[string]any{
					"exists": true,
					"path":   rel,
					"isDir":  false,
					"size":   int64(len(stagedData)),
					"lines":  bytes.Count(stagedData, []byte("\n")) + 1,
				})
			}
			info, err := os.Stat(abs)
			if err != nil {
				return vm.ToValue(map[string]any{"exists": false, "path": rel})
			}
			res := map[string]any{
				"exists": true,
				"path":   rel,
				"isDir":  info.IsDir(),
				"size":   info.Size(),
			}
			if info.Mode().IsRegular() && info.Size() <= maxStatLineCountBytes && info.Size() <= sb.ledger.remainingStatScanBytes() {
				if lines, ok := sb.countFileLinesForStat(abs, maxStatLineCountBytes); ok {
					res["lines"] = lines
				}
			}
			return vm.ToValue(res)
		},
		"read": func(call goja.FunctionCall) goja.Value {
			return readFileRange(vm, getSB(), call, "fs.read(path, startLine?, endLine?)", false)
		},
		"readLines": func(call goja.FunctionCall) goja.Value {
			return readFileRange(vm, getSB(), call, "fs.readLines(path, startLine?, endLine?)", true)
		},
		"json": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if len(call.Arguments) < 1 || call.Arguments[0] == nil || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
				panic(vm.NewTypeError("fs.json(path) requires path"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			data, err := sb.readFileBytes(abs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			var parsed any
			if err := json.Unmarshal(data, &parsed); err != nil {
				panic(vm.NewGoError(fmt.Errorf("fs.json: invalid JSON in %s: %w", rel, err)))
			}
			if parsed == nil {
				return goja.Null()
			}
			return vm.ToValue(parsed)
		},
		"readSmart": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "fs.readSmart(pathOrPaths, opts?)"
			if len(call.Arguments) < 1 || call.Arguments[0] == nil || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
				panic(vm.NewTypeError(sig + " requires path or string[]"))
			}
			var paths []string
			isArray := false
			arg0 := call.Arguments[0]
			if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() == "Array" {
				isArray = true
				n := jsArrayLength(vm, obj, maxJSArrayLen, sig)
				paths = make([]string, 0, boundedSliceCap(n))
				for i := range n {
					checkJSLoopCtx(vm, sb.ctx, i)
					item := obj.Get(strconv.Itoa(i))
					if item != nil && !goja.IsUndefined(item) && !goja.IsNull(item) {
						if s := strings.TrimSpace(item.String()); s != "" {
							paths = append(paths, s)
						}
					}
				}
				if len(paths) == 0 {
					return vm.ToValue("")
				}
			} else {
				p := strings.TrimSpace(arg0.String())
				if p == "" {
					panic(vm.NewTypeError(sig + " path cannot be empty"))
				}
				paths = []string{p}
			}

			defaultBytes := 8200
			if sb.out != nil && sb.out.limit > 0 {
				upper := sb.out.limit - 200
				if upper < 1000 {
					upper = sb.out.limit
				}
				avail := min(max(sb.out.limit-sb.out.TotalBytes()-400, 1000), upper)
				defaultBytes = avail
			}
			opts := readSmartOptions{
				MaxLines:  250,
				MaxBytes:  defaultBytes,
				HeadLines: 30,
				TailLines: 15,
				Symbols:   true,
				Optional:  isArray,
			}
			if len(call.Arguments) >= 2 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				if optObj := call.Arguments[1].ToObject(vm); optObj != nil {
					if v := optObj.Get("maxLines"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
						if n := int(v.ToInteger()); n > 0 {
							opts.MaxLines = n
						}
					}
					if v := optObj.Get("maxBytes"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
						if n := int(v.ToInteger()); n > 0 {
							opts.MaxBytes = n
						}
					}
					if v := optObj.Get("headLines"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
						if n := int(v.ToInteger()); n > 0 {
							opts.HeadLines = n
						}
					}
					if v := optObj.Get("tailLines"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
						if n := int(v.ToInteger()); n > 0 {
							opts.TailLines = n
						}
					}
					if v := optObj.Get("symbols"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
						opts.Symbols = v.ToBoolean()
					}
					if v := optObj.Get("optional"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
						opts.Optional = v.ToBoolean()
					}
				}
			}

			out, err := sb.readSmartFiles(paths, opts)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(out)
		},
		"symbols": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError("fs.symbols(path) requires path"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			data, err := sb.readFileBytes(abs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			syms := extractSymbols(rel, string(data))
			out := make([]map[string]any, len(syms))
			for i, sym := range syms {
				entry := map[string]any{
					"name":    sym.Name,
					"kind":    sym.Kind,
					"line":    sym.Line,
					"endLine": sym.EndLine,
				}
				if sym.Receiver != "" {
					entry["receiver"] = sym.Receiver
				}
				if sym.Signature != "" {
					entry["signature"] = sym.Signature
				}
				out[i] = entry
			}
			return vm.ToValue(out)
		},
		"readFn": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("fs.readFn(path, symbolOrArray, maxLines?) requires path and symbol(s)"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			maxLines := 200
			if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) && !goja.IsNull(call.Arguments[2]) {
				if n := int(call.Arguments[2].ToInteger()); n > 0 {
					maxLines = n
				}
			}
			data, err := sb.readFileBytes(abs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			arg1 := call.Arguments[1]
			if arg1 != nil && !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
				if obj, ok := arg1.(*goja.Object); ok && obj.ClassName() == "Array" {
					n := jsArrayLength(vm, obj, maxJSArrayLen, "fs.readFn")
					names := make([]string, 0, boundedSliceCap(n))
					for i := range n {
						checkJSLoopCtx(vm, sb.ctx, i)
						item := obj.Get(strconv.Itoa(i))
						if item != nil && !goja.IsUndefined(item) && !goja.IsNull(item) {
							names = append(names, item.String())
						} else {
							names = append(names, "")
						}
					}
					return toJSArrayWithProps(vm, extractFunctionsBatch(rel, string(data), names, maxLines), nil)
				}
			}
			symbol := strings.TrimSpace(arg1.String())
			if symbol == "" {
				panic(vm.NewTypeError("fs.readFn symbol cannot be empty"))
			}
			return vm.ToValue(extractFunction(rel, string(data), symbol, maxLines))
		},
		"readFnAt": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("fs.readFnAt(path, line, maxLines?) requires path and 1-based line number"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			lineNum := int(call.Arguments[1].ToInteger())
			if lineNum < 1 {
				panic(vm.NewTypeError("fs.readFnAt line must be a positive 1-based line number"))
			}
			maxLines := 200
			if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) {
				if n := int(call.Arguments[2].ToInteger()); n > 0 {
					maxLines = n
				}
			}
			data, err := sb.readFileBytes(abs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(extractFunctionAt(rel, string(data), lineNum, maxLines))
		},
		"grep": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "fs.grep(regex, globOrOpts?, optsOrMaxHits?)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
			}
			rawPattern, re := parseRegexArg(vm, call.Arguments[0], sig)
			matcher := newGrepMatcher(re)
			opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 200, "maxHits", "max")

			entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			checkSwappedGrepArgs(vm, sb, opts, entries, rawPattern, "fs.grep", sig)
			type hit struct {
				File string `json:"file"`
				Line int    `json:"line"`
				Text string `json:"text"`
			}
			perFile := make([][]hit, len(entries))
			skippedLarge, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
				var local []hit
				matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
					trimmed := strings.TrimSpace(string(lineBytes))
					if len(trimmed) > 200 {
						trimmed = trimmed[:200] + "..."
					}
					local = append(local, hit{File: rel, Line: lineNum, Text: trimmed})
					return len(local) < opts.maxCount+1
				})
				perFile[idx] = local
				return len(local)
			})
			if err != nil {
				panic(vm.NewGoError(err))
			}
			hits, truncated := flattenSearchResults(perFile, opts.maxCount)
			props := map[string]any{"truncated": truncated}
			if skippedLarge > 0 {
				props["skippedLargeFiles"] = skippedLarge
			}
			return toJSArrayWithProps(vm, hits, props)
		},
		"grepFn": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
			}
			rawPattern, re := parseRegexArg(vm, call.Arguments[0], sig)
			matcher := newGrepMatcher(re)
			opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 8, "maxFns", "max")
			if opts.maxCount > 30 {
				opts.maxCount = 30
			}

			entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			checkSwappedGrepArgs(vm, sb, opts, entries, rawPattern, "fs.grepFn", sig)

			type grepFnEntry struct {
				Found     bool   `json:"found"`
				File      string `json:"file"`
				Symbol    string `json:"symbol"`
				Receiver  string `json:"receiver,omitempty"`
				Signature string `json:"signature,omitempty"`
				StartLine int    `json:"startLine"`
				EndLine   int    `json:"endLine"`
				HitLines  []int  `json:"hitLines"`
				Truncated bool   `json:"truncated,omitempty"`
				Text      string `json:"text"`
			}
			perFile := make([][]*grepFnEntry, len(entries))
			if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
				var lines []string
				var cursor symbolCursor
				var local []*grepFnEntry
				var seen map[string]*grepFnEntry
				matcher.scanLines(data, func(lineNum int, _ []byte) bool {
					if lines == nil {
						text := string(data)
						lines = strings.Split(text, "\n")
						cursor = newSymbolCursor(extractSymbolsWithText(rel, text, lines))
						local = make([]*grepFnEntry, 0, 4)
						seen = make(map[string]*grepFnEntry)
					}
					fn := cursor.atMeta(rel, lines, lineNum, opts.maxLines)
					key := fmt.Sprintf("%s:%d:%d", rel, fn.StartLine, fn.EndLine)
					if existing, ok := seen[key]; ok {
						existing.HitLines = append(existing.HitLines, lineNum)
						return true
					}
					if len(local) >= opts.maxCount+1 {
						return false
					}
					entry := &grepFnEntry{
						Found:     fn.Found,
						File:      fn.File,
						Symbol:    fn.Symbol,
						Receiver:  fn.Receiver,
						Signature: fn.Signature,
						StartLine: fn.StartLine,
						EndLine:   fn.EndLine,
						HitLines:  []int{lineNum},
						Truncated: fn.Truncated,
						Text:      formatFnResultText(lines, fn.StartLine, fn.EndLine),
					}
					seen[key] = entry
					local = append(local, entry)
					return true
				})
				perFile[idx] = local
				return len(local)
			}); err != nil {
				panic(vm.NewGoError(err))
			}

			results, truncated := flattenSearchResults(perFile, opts.maxCount)
			return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
		},
		"findSymbol": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "fs.findSymbol(name, globOrOpts?, opts?)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires a symbol name as argument 1"))
			}
			query := strings.TrimSpace(call.Arguments[0].String())
			if query == "" {
				panic(vm.NewTypeError(sig + ": symbol name cannot be empty"))
			}
			baseName := extractBaseSymbolName(query)
			baseBytes := []byte(baseName)
			opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 20, "maxResults", "max")
			if opts.maxCount > 100 {
				opts.maxCount = 100
			}

			entries, _, err := sb.walkEntriesFiltered(opts.globPat, 2000, opts.ignore, supportsSymbolExtraction)
			if err != nil {
				panic(vm.NewGoError(err))
			}

			type symHit struct {
				File      string `json:"file"`
				Name      string `json:"name"`
				Kind      string `json:"kind"`
				Receiver  string `json:"receiver,omitempty"`
				Signature string `json:"signature,omitempty"`
				Line      int    `json:"line"`
				EndLine   int    `json:"endLine"`
				Truncated bool   `json:"truncated,omitempty"`
				Text      string `json:"text,omitempty"`
			}
			perFile := make([][]symHit, len(entries))
			if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
				if !bytes.Contains(data, baseBytes) {
					return 0
				}
				if strings.EqualFold(filepath.Ext(rel), ".go") && !mayDeclareGoSymbol(data, baseBytes) {
					return 0
				}
				text := string(data)
				syms := extractSymbols(rel, text)
				var lines []string
				var local []symHit
				for _, sym := range syms {
					if !matchesSymbolQuery(sym, query) {
						continue
					}
					h := symHit{
						File:      rel,
						Name:      sym.Name,
						Kind:      sym.Kind,
						Receiver:  sym.Receiver,
						Signature: sym.Signature,
						Line:      sym.Line,
						EndLine:   sym.EndLine,
					}
					if opts.includeText {
						if lines == nil {
							lines = strings.Split(text, "\n")
						}
						fn := buildFnResult(rel, sym.Name, lines, sym.Line-1, sym.EndLine-1, opts.maxLines, nil)
						h.Text = fn.Text
						h.Truncated = fn.Truncated
					}
					local = append(local, h)
					if len(local) >= opts.maxCount+1 {
						break
					}
				}
				perFile[idx] = local
				return len(local)
			}); err != nil {
				panic(vm.NewGoError(err))
			}

			results, truncated := flattenSearchResults(perFile, opts.maxCount)
			return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
		},
		"callers": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "fs.callers(symbol, globOrOpts?, opts?)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires a symbol name as argument 1"))
			}
			rawSym := strings.TrimSpace(call.Arguments[0].String())
			baseName := extractBaseSymbolName(rawSym)
			if baseName == "" {
				panic(vm.NewTypeError(sig + ": symbol name cannot be empty"))
			}
			matcher := newWordBoundaryMatcher(baseName)
			matcher.skipComments = true
			opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 30, "maxCallers", "max")
			if opts.maxCount > 100 {
				opts.maxCount = 100
			}

			entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
			if err != nil {
				panic(vm.NewGoError(err))
			}

			type callerEntry struct {
				File      string   `json:"file"`
				Caller    string   `json:"caller"`
				Receiver  string   `json:"receiver,omitempty"`
				StartLine int      `json:"startLine"`
				EndLine   int      `json:"endLine"`
				HitLines  []int    `json:"hitLines"`
				Snippets  []string `json:"snippets"`
				Text      string   `json:"text,omitempty"`
			}
			perFile := make([][]*callerEntry, len(entries))
			if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
				var lines []string
				var cursor symbolCursor
				var defLines map[int]bool
				var local []*callerEntry
				var seen map[string]*callerEntry

				matcher.scanLines(data, func(lineNum int, _ []byte) bool {
					if lines == nil {
						text := string(data)
						lines = strings.Split(text, "\n")
						syms := extractSymbolsWithText(rel, text, lines)
						cursor = newSymbolCursor(syms)
						defLines = make(map[int]bool)
						for _, s := range syms {
							if s.Name == baseName {
								defLines[s.Line] = true
							}
						}
						local = make([]*callerEntry, 0, 4)
						seen = make(map[string]*callerEntry)
					}
					if defLines[lineNum] {
						return true
					}
					fn := cursor.atMeta(rel, lines, lineNum, opts.maxLines)
					callerName := fn.Symbol
					if !fn.Found || callerName == "" {
						callerName = "<top-level>"
					}
					key := fmt.Sprintf("%s:%s:%d:%d", rel, callerName, fn.StartLine, fn.EndLine)
					if existing, ok := seen[key]; ok {
						existing.HitLines = append(existing.HitLines, lineNum)
						if len(existing.Snippets) < 3 {
							existing.Snippets = append(existing.Snippets, formatCallerSnippet(lines[lineNum-1]))
						}
						return true
					}
					if len(local) >= opts.maxCount+1 {
						return false
					}
					entry := &callerEntry{
						File:      rel,
						Caller:    callerName,
						Receiver:  fn.Receiver,
						StartLine: fn.StartLine,
						EndLine:   fn.EndLine,
						HitLines:  []int{lineNum},
						Snippets:  []string{formatCallerSnippet(lines[lineNum-1])},
					}
					if opts.includeText {
						entry.Text = formatFnResultText(lines, fn.StartLine, fn.EndLine)
					}
					seen[key] = entry
					local = append(local, entry)
					return true
				})
				perFile[idx] = local
				return len(local)
			}); err != nil {
				panic(vm.NewGoError(err))
			}

			results, truncated := flattenSearchResults(perFile, opts.maxCount)
			return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
		},
		"edit": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if sb.readOnly {
				panic(vm.NewGoError(errors.New("fs.edit is disabled in read-only mode (code_read)")))
			}
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("fs.edit(path, target, replacement, opts?) or fs.edit(path, [{target, replacement}], opts?)"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if err := sb.checkWriteAllowed(abs, rel); err != nil {
				panic(vm.NewGoError(err))
			}

			type editOpts struct {
				optional        bool
				soft            bool
				replaceAll      bool
				wholeWord       bool
				expectCount     int
				maxReplacements int
			}

			parseOpts := func(v goja.Value, def editOpts) editOpts {
				out := def
				if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
					return out
				}
				obj := v.ToObject(vm)
				if obj == nil {
					return out
				}
				if ov := obj.Get("optional"); ov != nil && !goja.IsUndefined(ov) {
					out.optional = ov.ToBoolean()
				}
				if sv := obj.Get("soft"); sv != nil && !goja.IsUndefined(sv) {
					out.soft = sv.ToBoolean()
				}
				if rv := obj.Get("replaceAll"); rv != nil && !goja.IsUndefined(rv) {
					out.replaceAll = rv.ToBoolean()
				}
				if wv := obj.Get("wholeWord"); wv != nil && !goja.IsUndefined(wv) {
					out.wholeWord = wv.ToBoolean()
				}
				if ev := obj.Get("expectCount"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
					if n := int(ev.ToInteger()); n > 0 {
						out.expectCount = n
					}
				}
				if mv := obj.Get("maxReplacements"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
					if n := int(mv.ToInteger()); n > 0 {
						out.maxReplacements = n
					}
				}
				return out
			}

			type editSpec struct {
				target      string
				replacement string
				opts        editOpts
			}

			isMulti := false
			var specs []editSpec

			arg1 := call.Arguments[1]
			if arg1 != nil && !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
				if obj, ok := arg1.(*goja.Object); ok && obj.ClassName() == "Array" {
					isMulti = true
					var topOpts goja.Value
					if len(call.Arguments) >= 3 {
						topOpts = call.Arguments[2]
					}
					def := parseOpts(topOpts, editOpts{})
					n := jsArrayLength(vm, obj, maxJSArrayLen, "fs.edit")
					if n == 0 {
						panic(vm.NewTypeError("fs.edit multi-edit array cannot be empty"))
					}
					specs = make([]editSpec, 0, boundedSliceCap(n))
					for i := range n {
						checkJSLoopCtx(vm, sb.ctx, i)
						itemVal := obj.Get(strconv.Itoa(i))
						if itemVal == nil || goja.IsUndefined(itemVal) || goja.IsNull(itemVal) {
							panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] must be an object", i)))
						}
						itemObj := itemVal.ToObject(vm)
						tVal := itemObj.Get("target")
						if tVal == nil || goja.IsUndefined(tVal) {
							tVal = itemObj.Get("old")
						}
						rVal := itemObj.Get("replacement")
						if rVal == nil || goja.IsUndefined(rVal) {
							rVal = itemObj.Get("new")
						}
						if tVal == nil || goja.IsUndefined(tVal) || rVal == nil || goja.IsUndefined(rVal) {
							panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] requires target and replacement", i)))
						}
						target := tVal.String()
						if target == "" {
							panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] target cannot be empty", i)))
						}
						specs = append(specs, editSpec{
							target:      target,
							replacement: rVal.String(),
							opts:        parseOpts(itemVal, def),
						})
					}
				}
			}

			if !isMulti {
				if len(call.Arguments) < 3 {
					panic(vm.NewTypeError("fs.edit(path, target, replacement, opts?) requires at least 3 arguments"))
				}
				target := call.Arguments[1].String()
				replacement := call.Arguments[2].String()
				if target == "" {
					panic(vm.NewTypeError("fs.edit target cannot be empty"))
				}
				var optsVal goja.Value
				if len(call.Arguments) >= 4 {
					optsVal = call.Arguments[3]
				}
				specs = []editSpec{{target: target, replacement: replacement, opts: parseOpts(optsVal, editOpts{})}}
			}

			_, wasStaged := sb.staged[abs]
			data, err := sb.readFileBytes(abs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			curBytes := data
			totalOcc := 0
			editsApplied := 0

			previewTarget := func(s string) string {
				clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\\n"))
				r := []rune(clean)
				if len(r) > 40 {
					return string(r[:40]) + "..."
				}
				return clean
			}

			errPrefix := func(idx int) string {
				if isMulti {
					return fmt.Sprintf("fs.edit: edit[%d] ", idx)
				}
				return "fs.edit: "
			}

			failEdit := func(soft bool, occ int, msg string) goja.Value {
				if soft {
					out := map[string]any{
						"ok":          false,
						"changed":     false,
						"occurrences": occ,
						"file":        rel,
						"dryRun":      sb.dryRun,
						"error":       msg,
					}
					if isMulti {
						out["editsApplied"] = 0
					}
					return vm.ToValue(out)
				}
				panic(vm.NewGoError(errors.New(msg)))
			}

			for idx, sp := range specs {
				spans := findLiteralMatchesBytes(curBytes, []byte(sp.target), sp.opts.wholeWord)
				count := len(spans)
				prev := previewTarget(sp.target)
				if sp.opts.expectCount > 0 && count != sp.opts.expectCount {
					hint := ""
					if count == 0 {
						hint = findClosestLineHint(string(curBytes), sp.target)
					}
					return failEdit(sp.opts.soft, count, fmt.Sprintf("%starget %q expected %d occurrences in %s, found %d%s", errPrefix(idx), prev, sp.opts.expectCount, rel, count, hint))
				}
				if count == 0 {
					if sp.opts.optional {
						continue
					}
					hint := findClosestLineHint(string(curBytes), sp.target)
					return failEdit(sp.opts.soft, 0, fmt.Sprintf("%starget %q not found in %s%s (pass { optional: true } to ignore)", errPrefix(idx), prev, rel, hint))
				}
				if sp.opts.maxReplacements > 0 && count > sp.opts.maxReplacements {
					return failEdit(sp.opts.soft, count, fmt.Sprintf("%starget %q matched %d times in %s, exceeds maxReplacements=%d", errPrefix(idx), prev, count, rel, sp.opts.maxReplacements))
				}
				if count > 1 && !sp.opts.replaceAll && sp.opts.expectCount == 0 {
					return failEdit(sp.opts.soft, count, fmt.Sprintf("%starget %q matched %d times in %s (pass { replaceAll: true } or add surrounding context)", errPrefix(idx), prev, count, rel))
				}
				if sp.opts.replaceAll || sp.opts.expectCount > 0 {
					curBytes = applySpanReplacementsBytes(curBytes, spans, []byte(sp.replacement))
					totalOcc += count
				} else {
					curBytes = applySpanReplacementsBytes(curBytes, spans[:1], []byte(sp.replacement))
					totalOcc += 1
				}
				editsApplied++
			}

			if editsApplied == 0 || bytes.Equal(curBytes, data) {
				out := map[string]any{"ok": true, "changed": false, "occurrences": 0, "file": rel, "dryRun": sb.dryRun}
				if isMulti {
					out["editsApplied"] = 0
				}
				return vm.ToValue(out)
			}

			if err := sb.stageWriteResolved(abs, rel, curBytes, data, !wasStaged); err != nil {
				panic(vm.NewGoError(err))
			}
			sb.ledger.recordStep(fmt.Sprintf("fs.edit(%q)", rel))
			return vm.NewDynamicObject(&lazyEditResult{
				vm:           vm,
				sb:           sb,
				abs:          abs,
				rel:          rel,
				oldBytes:     data,
				newBytes:     curBytes,
				occurrences:  totalOcc,
				editsApplied: editsApplied,
				isMulti:      isMulti,
				dryRun:       sb.dryRun,
				hasDiff:      sb.diffMode != "none",
			})
		},
		"editLines": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if sb.readOnly {
				panic(vm.NewGoError(errors.New("fs.editLines is disabled in read-only mode (code_read)")))
			}
			if len(call.Arguments) < 4 {
				panic(vm.NewTypeError("fs.editLines(path, startLine, endLine, replacement, opts?) requires 4 arguments"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if err := sb.checkWriteAllowed(abs, rel); err != nil {
				panic(vm.NewGoError(err))
			}
			startLine := int(call.Arguments[1].ToInteger())
			endLine := int(call.Arguments[2].ToInteger())
			replacement := call.Arguments[3].String()

			expectStart := ""
			expectEnd := ""
			soft := false
			if len(call.Arguments) >= 5 && !goja.IsUndefined(call.Arguments[4]) && !goja.IsNull(call.Arguments[4]) {
				if obj := call.Arguments[4].ToObject(vm); obj != nil {
					if ev := obj.Get("expectStart"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
						expectStart = ev.String()
					}
					if ev := obj.Get("expectEnd"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
						expectEnd = ev.String()
					}
					if sv := obj.Get("soft"); sv != nil && !goja.IsUndefined(sv) {
						soft = sv.ToBoolean()
					}
				}
			}

			failEditLines := func(msg string) goja.Value {
				if soft {
					return vm.ToValue(map[string]any{
						"ok":      false,
						"changed": false,
						"file":    rel,
						"dryRun":  sb.dryRun,
						"error":   msg,
					})
				}
				panic(vm.NewGoError(errors.New(msg)))
			}

			_, wasStaged := sb.staged[abs]
			data, err := sb.readFileBytes(abs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			oldText := string(data)
			lines := strings.Split(oldText, "\n")
			if startLine < 1 || endLine < startLine || endLine > len(lines) {
				return failEditLines(fmt.Sprintf("fs.editLines: invalid line range %d..%d for %s (%d lines)", startLine, endLine, rel, len(lines)))
			}
			if expectStart != "" && !strings.Contains(lines[startLine-1], expectStart) {
				return failEditLines(fmt.Sprintf("fs.editLines: line %d in %s does not contain expectStart %q (got %q)", startLine, rel, expectStart, strings.TrimSpace(lines[startLine-1])))
			}
			if expectEnd != "" && !strings.Contains(lines[endLine-1], expectEnd) {
				return failEditLines(fmt.Sprintf("fs.editLines: line %d in %s does not contain expectEnd %q (got %q)", endLine, rel, expectEnd, strings.TrimSpace(lines[endLine-1])))
			}

			var repLines []string
			if replacement != "" {
				repLines = strings.Split(replacement, "\n")
			}
			newLines := make([]string, 0, len(lines)-(endLine-startLine+1)+len(repLines))
			newLines = append(newLines, lines[:startLine-1]...)
			newLines = append(newLines, repLines...)
			newLines = append(newLines, lines[endLine:]...)
			newText := strings.Join(newLines, "\n")

			if newText == oldText {
				return vm.ToValue(map[string]any{"ok": true, "changed": false, "file": rel, "dryRun": sb.dryRun})
			}
			newBytes := []byte(newText)
			if err := sb.stageWriteResolved(abs, rel, newBytes, data, !wasStaged); err != nil {
				panic(vm.NewGoError(err))
			}
			sb.ledger.recordStep(fmt.Sprintf("fs.editLines(%q)", rel))
			return vm.NewDynamicObject(&lazyEditResult{
				vm:        vm,
				sb:        sb,
				abs:       abs,
				rel:       rel,
				oldBytes:  data,
				newBytes:  newBytes,
				startLine: startLine,
				endLine:   endLine,
				isLines:   true,
				dryRun:    sb.dryRun,
				hasDiff:   sb.diffMode != "none",
			})
		},
		"write": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if sb.readOnly {
				panic(vm.NewGoError(errors.New("fs.write is disabled in read-only mode (code_read)")))
			}
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("fs.write(path, content) requires 2 arguments"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if err := sb.checkWriteAllowed(abs, rel); err != nil {
				panic(vm.NewGoError(err))
			}
			content := call.Arguments[1].String()
			if err := sb.stageWriteResolved(abs, rel, []byte(content), nil, false); err != nil {
				panic(vm.NewGoError(err))
			}
			sb.ledger.recordStep(fmt.Sprintf("fs.write(%q)", rel))
			return vm.ToValue(map[string]any{"written": !sb.dryRun, "dryRun": sb.dryRun, "file": rel, "bytes": len(content)})
		},
		"commit": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if sb.readOnly {
				panic(vm.NewGoError(errors.New("fs.commit is disabled in read-only mode (code_read)")))
			}
			count := len(sb.stagedOrder)
			if err := sb.commitStaged(); err != nil {
				panic(vm.NewGoError(err))
			}
			if count > 0 {
				sb.ledger.recordStep(fmt.Sprintf("fs.commit(%d)", count))
			}
			return vm.ToValue(map[string]any{"committed": count, "dryRun": sb.dryRun})
		},
		"revert": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if sb.readOnly {
				panic(vm.NewGoError(errors.New("fs.revert is disabled in read-only mode (code_read)")))
			}
			count, err := sb.revertAll()
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if count > 0 {
				sb.ledger.recordStep(fmt.Sprintf("fs.revert(%d)", count))
			}
			return vm.ToValue(map[string]any{"reverted": count, "dryRun": sb.dryRun})
		},
	}
	if readOnly {
		delete(fsObj, "edit")
		delete(fsObj, "editLines")
		delete(fsObj, "write")
		delete(fsObj, "commit")
		delete(fsObj, "revert")
	}
	_ = vm.Set("fs", fsObj)

	// zip API (strictly read-only, available in both code_read and code_exec)
	_ = vm.Set("zip", buildZipAPI(vm, getSB))

	// git API (strictly read-only, available in both code_read and code_exec)
	_ = vm.Set("git", map[string]any{
		"status": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			out, err := sb.runGit("status", "--short", "--ignore-submodules=all")
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(strings.TrimSpace(out))
		},
		"diff": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			statOnly := false
			staged := false
			maxLines := 0
			var paths []string
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				arg0 := call.Arguments[0]
				if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() != "RegExp" {
					if sv := obj.Get("stat"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
						statOnly = sv.ToBoolean()
					}
					if cv := obj.Get("staged"); cv != nil && !goja.IsUndefined(cv) && !goja.IsNull(cv) {
						staged = cv.ToBoolean()
					} else if cv := obj.Get("cached"); cv != nil && !goja.IsUndefined(cv) && !goja.IsNull(cv) {
						staged = cv.ToBoolean()
					}
					if mv := obj.Get("maxLines"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
						if n := int(mv.ToInteger()); n > 0 {
							maxLines = n
						}
					}
					paths = extractGitPathsOpt(vm, sb.ctx, obj, "git.diff")
				} else {
					statOnly = arg0.ToBoolean()
				}
			}
			args := []string{"diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all"}
			if staged {
				args = append(args, "--cached")
			}
			if statOnly {
				args = append(args, "--stat")
			}
			return runGitWithPaths(vm, sb, args, paths, maxLines)
		},
		"log": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			n := 10
			stat := false
			patch := false
			onelineSet := false
			oneline := false
			rev := ""
			grepPat := ""
			author := ""
			since := ""
			maxLines := 0
			var paths []string

			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				arg0 := call.Arguments[0]
				if obj, ok := arg0.(*goja.Object); ok {
					if obj.ClassName() != "RegExp" {
						if nv := obj.Get("n"); nv != nil && !goja.IsUndefined(nv) && !goja.IsNull(nv) {
							if v := int(nv.ToInteger()); v > 0 {
								n = v
							}
						}
						if sv := obj.Get("stat"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
							stat = sv.ToBoolean()
						}
						if pv := obj.Get("patch"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
							patch = pv.ToBoolean()
						}
						if ov := obj.Get("oneline"); ov != nil && !goja.IsUndefined(ov) && !goja.IsNull(ov) {
							onelineSet = true
							oneline = ov.ToBoolean()
						}
						if rv := obj.Get("rev"); rv != nil && !goja.IsUndefined(rv) && !goja.IsNull(rv) {
							rev = strings.TrimSpace(rv.String())
						} else if rv := obj.Get("ref"); rv != nil && !goja.IsUndefined(rv) && !goja.IsNull(rv) {
							rev = strings.TrimSpace(rv.String())
						}
						if gv := obj.Get("grep"); gv != nil && !goja.IsUndefined(gv) && !goja.IsNull(gv) {
							grepPat = gv.String()
						}
						if av := obj.Get("author"); av != nil && !goja.IsUndefined(av) && !goja.IsNull(av) {
							author = av.String()
						}
						if sv := obj.Get("since"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
							since = sv.String()
						}
						if mv := obj.Get("maxLines"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
							if v := int(mv.ToInteger()); v > 0 {
								maxLines = v
							}
						}
						paths = extractGitPathsOpt(vm, sb.ctx, obj, "git.log")
					} else {
						panic(vm.NewTypeError("git.log(optsOrN?) expects an options object or positive integer"))
					}
				} else {
					switch arg0.Export().(type) {
					case int64, float64, int:
						if v := int(arg0.ToInteger()); v > 0 {
							n = v
						}
					default:
						panic(vm.NewTypeError("git.log(optsOrN?) expects an options object or positive integer"))
					}
				}
			}
			if n < 1 {
				n = 1
			}
			if n > 500 {
				n = 500
			}
			if !onelineSet {
				oneline = !stat && !patch
			}

			args := []string{"log", "--no-ext-diff", "--no-textconv", fmt.Sprintf("-n%d", n)}
			if oneline {
				args = append(args, "--oneline")
			}
			if stat {
				args = append(args, "--stat")
			}
			if patch {
				args = append(args, "-p")
			}
			if grepPat != "" {
				args = append(args, "--grep="+grepPat)
			}
			if author != "" {
				args = append(args, "--author="+author)
			}
			if since != "" {
				args = append(args, "--since="+since)
			}
			if rev != "" {
				if err := validateGitRef(rev, "git.log"); err != nil {
					panic(vm.NewGoError(err))
				}
				args = append(args, rev)
			}
			return runGitWithPaths(vm, sb, args, paths, maxLines)
		},
		"show": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			rev := "HEAD"
			stat := false
			patchSet := false
			patch := false
			maxLines := 0
			var paths []string
			var optsVal goja.Value

			if len(call.Arguments) >= 1 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				arg0 := call.Arguments[0]
				if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() != "RegExp" {
					optsVal = arg0
				} else {
					r := strings.TrimSpace(arg0.String())
					if r != "" {
						rev = r
					}
					if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
						optsVal = call.Arguments[1]
					}
				}
			}
			if optsVal != nil {
				if obj, ok := optsVal.(*goja.Object); ok && obj.ClassName() != "RegExp" {
					if sv := obj.Get("stat"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
						stat = sv.ToBoolean()
					}
					if pv := obj.Get("patch"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
						patchSet = true
						patch = pv.ToBoolean()
					}
					if mv := obj.Get("maxLines"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
						if v := int(mv.ToInteger()); v > 0 {
							maxLines = v
						}
					}
					paths = extractGitPathsOpt(vm, sb.ctx, obj, "git.show")
				}
			}

			if err := validateGitRef(rev, "git.show"); err != nil {
				panic(vm.NewGoError(err))
			}

			args := []string{"show", "--no-ext-diff", "--no-textconv"}
			if stat {
				args = append(args, "--stat")
				if patchSet && patch {
					args = append(args, "-p")
				}
			} else if patchSet && !patch {
				args = append(args, "--no-patch")
			}
			args = append(args, rev)
			return runGitWithPaths(vm, sb, args, paths, maxLines)
		},
	})

	// sh API (omitted entirely in read-only code_read mode)
	if readOnly {
		_ = vm.Set("sh", goja.Undefined())
		_ = vm.Set("$", goja.Undefined())
		return nil
	} else {
		requireShellAccess := func(method string) *sandbox {
			sb := getSB()
			if sb.readOnly {
				panic(vm.NewGoError(errors.New(method + " is disabled in read-only mode (code_read)")))
			}
			if sb.dryRun {
				panic(vm.NewGoError(errors.New(method + " is disabled in dry-run mode (dryRun=true)")))
			}
			if !sb.allowShell {
				panic(vm.NewGoError(errors.New(method + " is disabled (allowShell=false)")))
			}
			return sb
		}

		runShellWithOpts := func(sb *sandbox, cmdStr string, optsVal goja.Value) goja.Value {
			if err := sb.ledger.checkShellQuota(1); err != nil {
				panic(vm.NewGoError(err))
			}
			opts := parseShellRunOpts(vm, optsVal, "sh.run", true, true)
			t0 := time.Now()
			detached, job, code, stdout, stderr, timedOut, err := sb.execShellWithDetach(cmdStr, opts.stdin, opts.detachAfterMs)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if detached {
				if opts.autoPrint {
					sb.out.WriteString(fmt.Sprintf("[detached job #%d] %s\n", job.id, cmdStr))
				}
				sb.ledger.recordStep(fmt.Sprintf("sh.run(%q -> detached #%d)", shortStepArg(cmdStr, 40), job.id))
				return vm.ToValue(map[string]any{
					"detached":  true,
					"running":   true,
					"ok":        false,
					"jobId":     job.id,
					"code":      0,
					"stdout":    stdout,
					"stderr":    stderr,
					"timedOut":  false,
					"elapsedMs": time.Since(t0).Milliseconds(),
				})
			}
			stdout, stderr = filterShellStreams(stdout, stderr, code, opts, true)
			if opts.autoPrint {
				if stdout != "" {
					sb.out.WriteString(strings.TrimRight(stdout, "\n") + "\n")
				}
				if stderr != "" {
					sb.out.WriteString("[stderr]\n" + strings.TrimRight(stderr, "\n") + "\n")
				}
				if code != 0 {
					sb.out.WriteString(fmt.Sprintf("[exit code %d]\n", code))
				}
			}
			sb.ledger.recordStep(fmt.Sprintf("sh.run(%q)", shortStepArg(cmdStr, 40)))
			return makeShellResultObject(vm, code, stdout, stderr, timedOut, time.Since(t0).Milliseconds())
		}

		dollarFn := func(call goja.FunctionCall) goja.Value {
			sb := requireShellAccess("sh.$")
			cmdStr := buildShellTemplateCommand(vm, sb.ctx, call)
			return runShellWithOpts(sb, cmdStr, nil)
		}
		dollarVal := vm.ToValue(dollarFn)
		if allowShell {
			_ = vm.Set("$", dollarVal)
		} else {
			_ = vm.Set("$", goja.Undefined())
		}

		_ = vm.Set("sh", map[string]any{
			"$": dollarVal,
			"quote": func(call goja.FunctionCall) goja.Value {
				sb := getSB()
				if len(call.Arguments) == 0 {
					return vm.ToValue("''")
				}
				return vm.ToValue(shQuoteJSValue(vm, sb.ctx, call.Arguments[0]))
			},
			"tmpDir": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.tmpDir")
				dir, err := sb.ensureTmpDir()
				if err != nil {
					panic(vm.NewGoError(err))
				}
				return vm.ToValue(dir)
			},
			"tmpFile": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.tmpFile")
				if len(call.Arguments) < 2 {
					panic(vm.NewTypeError("sh.tmpFile(name, content) requires name and content"))
				}
				name := strings.TrimSpace(call.Arguments[0].String())
				if name == "" {
					panic(vm.NewTypeError("sh.tmpFile: name cannot be empty"))
				}
				if filepath.IsAbs(name) {
					panic(vm.NewTypeError("sh.tmpFile: name must be a relative filename, not an absolute path"))
				}
				dir, err := sb.ensureTmpDir()
				if err != nil {
					panic(vm.NewGoError(err))
				}
				target := filepath.Clean(filepath.Join(dir, name))
				rel, err := filepath.Rel(dir, target)
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == "." {
					panic(vm.NewGoError(fmt.Errorf("sh.tmpFile: filename %q escapes temp directory", name)))
				}
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					panic(vm.NewGoError(err))
				}
				content := call.Arguments[1].String()
				if err := os.WriteFile(target, []byte(content), 0600); err != nil {
					panic(vm.NewGoError(err))
				}
				return vm.ToValue(target)
			},
			"run": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.run")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.run(command, opts?) requires command"))
				}
				var optsVal goja.Value
				if len(call.Arguments) >= 2 {
					optsVal = call.Arguments[1]
				}
				return runShellWithOpts(sb, call.Arguments[0].String(), optsVal)
			},
			"check": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.check")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.check(command, optsOrFilterRegex?) requires command"))
				}
				if err := sb.ledger.checkShellQuota(1); err != nil {
					panic(vm.NewGoError(err))
				}
				var optsVal goja.Value
				if len(call.Arguments) >= 2 {
					optsVal = call.Arguments[1]
				}
				opts := parseShellCheckOpts(vm, optsVal, "sh.check", true)
				cmdStr := call.Arguments[0].String()
				t0 := time.Now()
				detached, job, code, stdout, stderr, timedOut, err := sb.execShellWithDetach(cmdStr, opts.stdin, opts.detachAfterMs)
				if err != nil {
					panic(vm.NewGoError(err))
				}
				if detached {
					sb.ledger.recordStep(fmt.Sprintf("sh.check(%q -> detached #%d)", shortStepArg(cmdStr, 40), job.id))
					return vm.ToValue(map[string]any{
						"ok":         false,
						"detached":   true,
						"running":    true,
						"jobId":      job.id,
						"code":       0,
						"timedOut":   false,
						"totalLines": 0,
						"matchCount": 0,
						"matches":    []string{},
						"tail":       []string{},
					})
				}
				chk := distillCheckOutput(code, stdout, stderr, timedOut, opts.filterRe, opts.maxMatches, opts.tailLines, opts.contextLines)
				if !chk.OK {
					sb.ledger.recordFailedCheck(cmdStr, chk.Code, chk.TimedOut, chk.failureSummary(), chk.OutputId)
				}
				sb.ledger.recordStep(fmt.Sprintf("sh.check(%q)", shortStepArg(cmdStr, 40)))
				return vm.ToValue(chk.toMap(time.Since(t0).Milliseconds(), ""))
			},
			"parallel": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.parallel")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.parallel(commands, opts?) requires an array of commands"))
				}
				cmds := extractStringSlice(vm, sb.ctx, call.Arguments[0], "sh.parallel")
				if len(cmds) == 0 {
					return vm.ToValue([]any{})
				}
				if err := sb.ledger.checkShellQuota(len(cmds)); err != nil {
					panic(vm.NewGoError(err))
				}
				var optsVal goja.Value
				if len(call.Arguments) >= 2 {
					optsVal = call.Arguments[1]
				}
				opts := parseShellRunOpts(vm, optsVal, "sh.parallel", false, false)
				sb.shellExecuted = true
				if err := sb.commitStaged(); err != nil {
					panic(vm.NewGoError(err))
				}
				sb.invalidateCommittedData()
				rawResults := runParallelCommands(sb.ctx, sb.root, cmds, opts.stdin)
				sb.invalidateGlobalGitValidationCache()
				sb.ledger.recordStep(fmt.Sprintf("sh.parallel(%d cmds)", len(cmds)))
				outArr := make([]goja.Value, len(rawResults))
				for i, r := range rawResults {
					outStr, errStr := filterShellStreams(r.stdout, r.stderr, r.code, opts, false)
					if opts.autoPrint {
						sb.out.WriteString(fmt.Sprintf("[%d: %s -> code=%d]\n", i, r.cmd, r.code))
						if outStr != "" {
							sb.out.WriteString(strings.TrimRight(outStr, "\n") + "\n")
						}
						if errStr != "" {
							sb.out.WriteString("[stderr]\n" + strings.TrimRight(errStr, "\n") + "\n")
						}
					}
					outArr[i] = makeShellResultObject(vm, r.code, outStr, errStr, r.timedOut, r.durationMs)
				}
				return vm.ToValue(outArr)
			},
			"checkAll": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.checkAll")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.checkAll(commands, opts?) requires an array of commands"))
				}
				cmds := extractStringSlice(vm, sb.ctx, call.Arguments[0], "sh.checkAll")
				if len(cmds) == 0 {
					return vm.ToValue(map[string]any{"ok": true, "total": 0, "passedCount": 0, "failedCount": 0, "results": []any{}})
				}
				if err := sb.ledger.checkShellQuota(len(cmds)); err != nil {
					panic(vm.NewGoError(err))
				}
				var optsVal goja.Value
				if len(call.Arguments) >= 2 {
					optsVal = call.Arguments[1]
				}
				opts := parseShellCheckOpts(vm, optsVal, "sh.checkAll", false)
				sb.shellExecuted = true
				if err := sb.commitStaged(); err != nil {
					panic(vm.NewGoError(err))
				}
				sb.invalidateCommittedData()
				rawResults := runParallelCommands(sb.ctx, sb.root, cmds, opts.stdin)
				sb.invalidateGlobalGitValidationCache()
				results := make([]map[string]any, len(rawResults))
				passedCount, failedCount := 0, 0
				for i, r := range rawResults {
					chk := distillCheckOutput(r.code, r.stdout, r.stderr, r.timedOut, opts.filterRe, opts.maxMatches, opts.tailLines, opts.contextLines)
					if chk.OK {
						passedCount++
					} else {
						failedCount++
						sb.ledger.recordFailedCheck(r.cmd, chk.Code, chk.TimedOut, chk.failureSummary(), chk.OutputId)
					}
					results[i] = chk.toMap(r.durationMs, r.cmd)
				}
				sb.ledger.recordStep(fmt.Sprintf("sh.checkAll(%d cmds)", len(cmds)))
				return vm.ToValue(map[string]any{
					"ok":          failedCount == 0,
					"total":       len(results),
					"passedCount": passedCount,
					"failedCount": failedCount,
					"results":     results,
				})
			},
			"spawn": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.spawn")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.spawn(command, opts?) requires command"))
				}
				if err := sb.ledger.checkShellQuota(1); err != nil {
					panic(vm.NewGoError(err))
				}
				stdinStr := ""
				if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
					if obj, ok := call.Arguments[1].(*goja.Object); ok {
						if sv := obj.Get("stdin"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
							stdinStr = sv.String()
						}
					}
				}
				sb.shellExecuted = true
				if err := sb.commitStaged(); err != nil {
					panic(vm.NewGoError(err))
				}
				sb.disableCommittedData()
				cmdStr := call.Arguments[0].String()
				job, err := globalJobs.Spawn(sb.root, cmdStr, stdinStr)
				if err != nil {
					panic(vm.NewGoError(err))
				}
				sb.ledger.recordStep(fmt.Sprintf("sh.spawn(%q)", shortStepArg(cmdStr, 40)))
				return vm.ToValue(map[string]any{
					"jobId":   job.id,
					"running": true,
					"cmd":     cmdStr,
				})
			},
			"jobs": func(call goja.FunctionCall) goja.Value {
				_ = requireShellAccess("sh.jobs")
				return vm.ToValue(globalJobs.List())
			},
			"wait": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.wait")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.wait(jobId, waitMs?) requires jobId"))
				}
				id := int(call.Arguments[0].ToInteger())
				waitMs := 5000
				if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
					waitMs = int(call.Arguments[1].ToInteger())
				}
				sb.shellExecuted = true
				res, err := globalJobs.Wait(sb.ctx, id, waitMs)
				sb.invalidateCommittedData()
				if err != nil {
					panic(vm.NewGoError(err))
				}
				return vm.ToValue(res)
			},
			"kill": func(call goja.FunctionCall) goja.Value {
				sb := requireShellAccess("sh.kill")
				if len(call.Arguments) < 1 {
					panic(vm.NewTypeError("sh.kill(jobId) requires jobId"))
				}
				id := int(call.Arguments[0].ToInteger())
				sb.shellExecuted = true
				res, err := globalJobs.Kill(id)
				sb.invalidateCommittedData()
				if err != nil {
					panic(vm.NewGoError(err))
				}
				return vm.ToValue(res)
			},
		})
		return dollarVal
	}
}
