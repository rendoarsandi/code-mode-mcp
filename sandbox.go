package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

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
	FallbackCwd    string `json:"-"`
	ConfiguredRoot string `json:"-"`
	DryRun         bool   `json:"dryRun"`
	ReadOnly       bool   `json:"readOnly"`
	Atomic         *bool  `json:"atomic"`
	DiffMode       string `json:"diffMode"`
	AllowShell     *bool  `json:"allowShell"`
	TimeoutMs      int    `json:"timeoutMs"`
	MaxOutByte     int    `json:"maxOutputBytes"`
	OutputId       string `json:"outputId"`
	OutputOffset   int    `json:"outputOffset"`
	SessionId      string `json:"sessionId"`
	ResetSession   bool   `json:"resetSession"`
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

type outputCache struct {
	mu    sync.Mutex
	seq   int
	cap   int
	order []string
	items map[string]string
}

func newOutputCache(capacity int) *outputCache {
	return &outputCache{
		cap:   capacity,
		items: make(map[string]string, capacity),
	}
}

func (c *outputCache) put(full string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	id := fmt.Sprintf("out_%d", c.seq)
	c.items[id] = full
	c.order = append(c.order, id)
	for len(c.order) > c.cap {
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.items, evict)
	}
	return id
}

func (c *outputCache) get(id string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.items[id]
	return v, ok
}

var globalOutputCache = newOutputCache(maxCachedOutputs)

type boundedBuffer struct {
	mu           sync.Mutex
	full         bytes.Buffer
	tail         []byte
	limit        int
	totalBytes   int
	fullOverflow bool
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func snapHeadPrefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	prefix := trimUTF8Prefix(s, maxBytes)
	if nl := strings.LastIndexByte(prefix, '\n'); nl >= 0 && nl+1 >= maxBytes*3/4 {
		return prefix[:nl+1]
	}
	return prefix
}

func snapTailSuffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	suffix := trimUTF8Suffix(s, maxBytes)
	if nl := strings.IndexByte(suffix, '\n'); nl >= 0 && len(suffix)-(nl+1) >= maxBytes*3/5 {
		return suffix[nl+1:]
	}
	return suffix
}

func (b *boundedBuffer) WriteString(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.totalBytes += len(s)
	if !b.fullOverflow {
		remain := maxCacheBytes - b.full.Len()
		if len(s) <= remain {
			b.full.WriteString(s)
		} else {
			if remain > 0 {
				b.full.WriteString(trimUTF8Prefix(s, remain))
			}
			b.fullOverflow = true
		}
	}
	if b.fullOverflow {
		if len(s) >= maxTailPreserveBytes {
			b.tail = append(b.tail[:0], s[len(s)-maxTailPreserveBytes:]...)
		} else {
			b.tail = append(b.tail, s...)
			if len(b.tail) > maxTailPreserveBytes {
				b.tail = append(b.tail[:0], b.tail[len(b.tail)-maxTailPreserveBytes:]...)
			}
		}
	}
}

func (b *boundedBuffer) TotalBytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalBytes
}

func summarizeOmittedContent(omitted string) (int, []string) {
	if omitted == "" {
		return 0, nil
	}
	const maxScanBytes = 256 * 1024
	scan := omitted
	if len(scan) > maxScanBytes {
		scan = scan[:maxScanBytes]
	}
	lines := strings.Count(omitted, "\n")
	if !strings.HasSuffix(omitted, "\n") {
		lines++
	}

	var sections []string
	var decls []string
	seen := make(map[string]struct{}, 12)
	addUnique := func(dst *[]string, limit int, item string) {
		if len(*dst) >= limit {
			return
		}
		item = strings.TrimSpace(item)
		if item == "" {
			return
		}
		if len(item) > 64 {
			item = strings.TrimSpace(trimUTF8Prefix(item, 61)) + "..."
		}
		if _, dup := seen[item]; dup {
			return
		}
		seen[item] = struct{}{}
		*dst = append(*dst, item)
	}

	for len(scan) > 0 {
		var line string
		if nl := strings.IndexByte(scan, '\n'); nl >= 0 {
			line = scan[:nl]
			scan = scan[nl+1:]
		} else {
			line = scan
			scan = ""
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "=== ") || strings.HasPrefix(trimmed, "diff --git ") {
			addUnique(&sections, 6, trimmed)
			continue
		}
		if strings.HasPrefix(trimmed, "--- ") && !strings.HasPrefix(trimmed, "--- a/") && !strings.HasPrefix(trimmed, "--- /dev/null") {
			addUnique(&sections, 6, trimmed)
			continue
		}
		if len(sections) < 4 && len(decls) < 4 {
			// Strip optional 1-based line number prefix like "  210: "
			cand := trimmed
			if colon := strings.Index(cand, ": "); colon > 0 && colon <= 7 {
				allDigits := true
				for i := range colon {
					if cand[i] < '0' || cand[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					cand = strings.TrimSpace(cand[colon+2:])
				}
			}
			if strings.HasPrefix(cand, "func ") ||
				strings.HasPrefix(cand, "type ") ||
				strings.HasPrefix(cand, "class ") ||
				strings.HasPrefix(cand, "function ") ||
				strings.HasPrefix(cand, "export function ") ||
				strings.HasPrefix(cand, "export class ") ||
				strings.HasPrefix(cand, "def ") ||
				strings.HasPrefix(cand, "pub fn ") ||
				strings.HasPrefix(cand, ".method ") {
				if idx := strings.IndexAny(cand, "{"); idx > 0 {
					cand = strings.TrimSpace(cand[:idx])
				}
				addUnique(&decls, 4, cand)
			}
		}
	}

	highlights := make([]string, 0, 6)
	highlights = append(highlights, sections...)
	for _, d := range decls {
		if len(highlights) >= 6 {
			break
		}
		highlights = append(highlights, d)
	}
	return lines, highlights
}

func formatOmittedMarker(omittedBytes int, omittedLines int, highlights []string, maxMarkerBytes int) string {
	var base string
	if omittedLines > 0 {
		base = fmt.Sprintf("... [%d bytes omitted (%d lines)] ...", omittedBytes, omittedLines)
	} else {
		base = fmt.Sprintf("... [%d bytes omitted] ...", omittedBytes)
	}
	if len(highlights) == 0 || maxMarkerBytes < len(base)+32 {
		return base
	}
	var b strings.Builder
	if omittedLines > 0 {
		fmt.Fprintf(&b, "... [%d bytes omitted (%d lines) | missed: ", omittedBytes, omittedLines)
	} else {
		fmt.Fprintf(&b, "... [%d bytes omitted | missed: ", omittedBytes)
	}
	added := 0
	for i, h := range highlights {
		sep := ""
		if added > 0 {
			sep = "; "
		}
		remNote := ""
		if rem := len(highlights) - i - 1; rem > 0 {
			remNote = fmt.Sprintf(" (+%d more)", rem)
		}
		if b.Len()+len(sep)+len(h)+len(remNote)+len("] ...") > maxMarkerBytes {
			if added > 0 {
				fmt.Fprintf(&b, " (+%d more)", len(highlights)-i)
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(h)
		added++
	}
	if added == 0 {
		return base
	}
	b.WriteString("] ...")
	return b.String()
}

func (b *boundedBuffer) Render() (stdout string, truncated bool, totalBytes int, shownBytes int, nextOffset int, fullText string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	totalBytes = b.totalBytes
	fullStr := b.full.String()
	if totalBytes <= b.limit && !b.fullOverflow {
		return fullStr, false, totalBytes, totalBytes, 0, ""
	}
	// Preserve exact head-only truncation for small budgets (<512 bytes) where splitting makes no sense.
	if b.limit < 512 {
		head := snapHeadPrefix(fullStr, b.limit)
		return head, true, totalBytes, len(head), len(head), fullStr
	}

	// Head + tail preservation so trailing summaries/errors are never silently lost.
	tailBudget := min(max(b.limit/5, 200), 1500)
	maxMarkerBytes := 56
	if b.limit >= 1200 {
		maxMarkerBytes = 320
	}
	headBudget := b.limit - tailBudget - maxMarkerBytes - 2
	if headBudget < 200 {
		head := snapHeadPrefix(fullStr, b.limit)
		return head, true, totalBytes, len(head), len(head), fullStr
	}

	head := snapHeadPrefix(fullStr, headBudget)
	tailSource := fullStr
	if b.fullOverflow && len(b.tail) > 0 {
		tailSource = string(b.tail)
	}
	tail := snapTailSuffix(tailSource, tailBudget)
	if !b.fullOverflow && len(head)+len(tail) >= len(fullStr) {
		headOnly := snapHeadPrefix(fullStr, b.limit)
		return headOnly, true, totalBytes, len(headOnly), len(headOnly), fullStr
	}

	omitted := max(totalBytes-len(head)-len(tail), 0)
	omittedLines := 0
	var highlights []string
	if !b.fullOverflow && len(head) < len(fullStr)-len(tail) {
		omittedSlice := fullStr[len(head) : len(fullStr)-len(tail)]
		omittedLines, highlights = summarizeOmittedContent(omittedSlice)
	}
	marker := formatOmittedMarker(omitted, omittedLines, highlights, maxMarkerBytes)

	// Reclaim unused marker reserve back into headBudget when possible, staying strictly <= b.limit.
	if extra := maxMarkerBytes - len(marker); extra >= 64 && !b.fullOverflow {
		biggerHead := snapHeadPrefix(fullStr, headBudget+extra)
		if len(biggerHead) > len(head) && len(biggerHead)+len(tail) < len(fullStr) {
			head = biggerHead
			omitted = max(totalBytes-len(head)-len(tail), 0)
			omittedSlice := fullStr[len(head) : len(fullStr)-len(tail)]
			omittedLines, highlights = summarizeOmittedContent(omittedSlice)
			marker = formatOmittedMarker(omitted, omittedLines, highlights, min(maxMarkerBytes, b.limit-len(head)-len(tail)-2))
		}
	}

	headTrim := strings.TrimRight(head, "\n")
	tailTrim := strings.TrimLeft(tail, "\n")
	combined := fmt.Sprintf("%s\n%s\n%s", headTrim, marker, tailTrim)
	return combined, true, totalBytes, len(head) + len(tail), len(head), fullStr
}

type origFileSnap struct {
	existed bool
	data    []byte
}

type cachedNetDiff struct {
	rel         string
	postBytes   []byte
	added       int
	removed     int
	hasCounts   bool
	compactDiff string
	hasCompact  bool
	fullDiff    string
	hasFull     bool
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

func (s *sandbox) readDiskFileBoundedInto(abs string, dst []byte, maxFileBytes int64) ([]byte, error) {
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return s.readOpenFileBoundedInto(f, info, dst, maxFileBytes)
}

func (s *sandbox) readOpenFileBoundedInto(f *os.File, info os.FileInfo, dst []byte, maxFileBytes int64) ([]byte, error) {
	remaining := int64(maxReadBytesPerExec)
	if s.ledger != nil {
		remaining = s.ledger.remainingReadBytes()
	}
	if info.Mode().IsRegular() {
		if maxFileBytes > 0 && info.Size() > maxFileBytes {
			return nil, errFileTooLarge
		}
		if info.Size() > remaining {
			return nil, readQuotaExceededError()
		}
	}

	readLimit := remaining
	if maxFileBytes > 0 && maxFileBytes < readLimit {
		readLimit = maxFileBytes
	}
	maxRead := readLimit + 1

	buf := dst[:0]
	if info.Mode().IsRegular() && info.Size() > 0 {
		need := int(info.Size()) + 1
		if int64(need) > maxRead {
			need = int(maxRead)
		}
		if cap(buf) < need {
			newCap := max(cap(buf)*2, need)
			if int64(newCap) > maxRead {
				newCap = int(maxRead)
			}
			buf = make([]byte, 0, newCap)
		}
	}

	var readErr error
	for int64(len(buf)) < maxRead {
		if len(buf) == cap(buf) {
			newCap := max(cap(buf)*2, 512)
			if int64(newCap) > maxRead {
				newCap = int(maxRead)
			}
			next := make([]byte, len(buf), newCap)
			copy(next, buf)
			buf = next
		}
		avail := cap(buf) - len(buf)
		rem := maxRead - int64(len(buf))
		if int64(avail) > rem {
			avail = int(rem)
		}
		n, err := f.Read(buf[len(buf) : len(buf)+avail])
		if n > 0 {
			buf = buf[:len(buf)+n]
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			readErr = err
			break
		}
	}

	if s.ledger != nil {
		if qErr := s.ledger.recordReadBytes(int64(len(buf))); qErr != nil {
			return nil, qErr
		}
	} else if int64(len(buf)) > remaining {
		return nil, readQuotaExceededError()
	}

	if readErr != nil {
		return nil, readErr
	}
	if int64(len(buf)) > remaining {
		return nil, readQuotaExceededError()
	}
	if maxFileBytes > 0 && int64(len(buf)) > maxFileBytes {
		return nil, errFileTooLarge
	}
	if buf == nil {
		buf = []byte{}
	}
	return buf, nil
}

func (s *sandbox) readDiskFileForScanInto(abs string, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return buf, 0, false, err
	}
	defer f.Close()
	return s.readReaderForScanInto(f, info.Size(), info.Mode().IsRegular(), buf, maxFileBytes)
}

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	if isRegular && maxFileBytes > 0 && size > maxFileBytes {
		return buf, 0, false, errFileTooLarge
	}

	remaining := int64(maxReadBytesPerExec)
	if s.ledger != nil {
		remaining = s.ledger.remainingReadBytes()
	}

	readLimit := remaining
	if maxFileBytes > 0 && maxFileBytes < readLimit {
		readLimit = maxFileBytes
	}

	var (
		bytesRead int64
		isBinary  bool
		readErr   error
	)
	if isRegular && size > 0 {
		buf, bytesRead, isBinary, _, readErr = readRegularForScanInto(r, buf, readLimit, size, true)
	} else {
		buf, bytesRead, isBinary, _, readErr = readStreamForScanInto(r, buf, readLimit, 0, true)
	}

	if s.ledger != nil {
		if qErr := s.ledger.recordReadBytes(bytesRead); qErr != nil {
			return buf, bytesRead, false, qErr
		}
	} else if bytesRead > remaining {
		return buf, bytesRead, false, readQuotaExceededError()
	}

	if readErr != nil {
		return buf, bytesRead, false, readErr
	}
	if isBinary {
		return buf, bytesRead, true, nil
	}
	if bytesRead > remaining {
		return buf, bytesRead, false, readQuotaExceededError()
	}
	if maxFileBytes > 0 && bytesRead > maxFileBytes {
		return buf, bytesRead, false, errFileTooLarge
	}
	if buf == nil {
		buf = []byte{}
	}
	return buf, bytesRead, false, nil
}

func (s *sandbox) readDiskFileBounded(abs string) ([]byte, error) {
	return s.readDiskFileBoundedInto(abs, nil, 0)
}

func (s *sandbox) readFileBytes(abs string) ([]byte, error) {
	if data, ok := s.staged[abs]; ok {
		return data, nil
	}
	return s.readDiskFileBounded(abs)
}

const (
	readSmartMinWindowBytes = 4096
	readSmartMaxWindowBytes = 16384
)

func readAtMost(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		if n > 0 {
			total += n
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, nil
		}
	}
	return total, nil
}

func (s *sandbox) remainingReadQuota() int64 {
	if s.ledger != nil {
		return s.ledger.remainingReadBytes()
	}
	return maxReadBytesPerExec
}

func (s *sandbox) chargeReadQuota(n int64) error {
	if s.ledger != nil {
		return s.ledger.recordReadBytes(n)
	}
	if n > maxReadBytesPerExec {
		return readQuotaExceededError()
	}
	return nil
}

func (s *sandbox) readSmartBoundedFromOpenFile(f *os.File, rel string, fileSize int64, opts readSmartOptions, shareHint int) (readSmartEntry, error) {
	budget := shareHint
	if budget <= 0 || budget > opts.MaxBytes {
		budget = opts.MaxBytes
	}
	windowCap := int64(min(max(budget, readSmartMinWindowBytes), readSmartMaxWindowBytes))

	headCap := windowCap
	if opts.HeadLines <= 0 {
		headCap = 0
	}
	if headCap > fileSize {
		headCap = fileSize
	}

	var headBuf []byte
	if headCap > 0 {
		if headCap > s.remainingReadQuota() {
			return readSmartEntry{}, readQuotaExceededError()
		}
		headBuf = make([]byte, headCap)
		headN, err := readAtMost(f, headBuf)
		if qErr := s.chargeReadQuota(int64(headN)); qErr != nil {
			return readSmartEntry{}, qErr
		}
		if err != nil {
			return readSmartEntry{}, err
		}
		headBuf = headBuf[:headN]
		if int64(headN) >= fileSize {
			return readSmartEntry{Rel: rel, Data: headBuf}, nil
		}
	}

	tailCap := windowCap
	if opts.TailLines <= 0 {
		tailCap = 0
	}
	var tailBuf []byte
	if tailCap > 0 && int64(len(headBuf)) < fileSize {
		tailStart := fileSize - tailCap
		if tailStart <= int64(len(headBuf)) {
			// Tail window meets or overlaps headBuf; read the remaining bytes once to avoid double-reading.
			remBytes := fileSize - int64(len(headBuf))
			if remBytes > s.remainingReadQuota() {
				return readSmartEntry{}, readQuotaExceededError()
			}
			remBuf := make([]byte, remBytes)
			remN, err := readAtMost(f, remBuf)
			if qErr := s.chargeReadQuota(int64(remN)); qErr != nil {
				return readSmartEntry{}, qErr
			}
			if err != nil {
				return readSmartEntry{}, err
			}
			full := make([]byte, len(headBuf)+remN)
			copy(full, headBuf)
			copy(full[len(headBuf):], remBuf[:remN])
			return readSmartEntry{Rel: rel, Data: full}, nil
		}

		if tailCap > s.remainingReadQuota() {
			return readSmartEntry{}, readQuotaExceededError()
		}
		if _, err := f.Seek(tailStart, io.SeekStart); err != nil {
			return readSmartEntry{}, err
		}
		tailBuf = make([]byte, tailCap)
		tailN, err := readAtMost(f, tailBuf)
		if qErr := s.chargeReadQuota(int64(tailN)); qErr != nil {
			return readSmartEntry{}, qErr
		}
		if err != nil {
			return readSmartEntry{}, err
		}
		tailBuf = tailBuf[:tailN]
	}

	return readSmartEntry{
		Rel:       rel,
		Bounded:   true,
		ByteSize:  fileSize,
		HeadLines: extractBoundedHeadLines(headBuf, opts.HeadLines, int64(len(headBuf)) < fileSize),
		TailLines: extractBoundedTailLines(tailBuf, true, opts.TailLines),
	}, nil
}

func (s *sandbox) readSmartEntry(abs, rel string, opts readSmartOptions, shareHint int) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Data: data}, nil
	}
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	defer f.Close()

	needsSymbols := opts.Symbols && supportsSymbolExtraction(rel)
	if !needsSymbols && info.Size() > int64(opts.MaxBytes) {
		return s.readSmartBoundedFromOpenFile(f, rel, info.Size(), opts, shareHint)
	}

	data, err := s.readOpenFileBoundedInto(f, info, nil, 0)
	if err != nil {
		return readSmartEntry{}, err
	}
	return readSmartEntry{Rel: rel, Data: data}, nil
}

func (s *sandbox) readSmartEntryMetadataOnly(abs, rel string, opts readSmartOptions) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Bounded: true, ByteSize: int64(len(data))}, nil
	}
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	_ = f.Close()
	return readSmartEntry{Rel: rel, Bounded: true, ByteSize: info.Size()}, nil
}

func prepareSmartEntryWithSymbols(entry readSmartEntry, opts readSmartOptions, shareHint int) readSmartEntry {
	if !opts.Symbols || entry.Missing || entry.Bounded || !supportsSymbolExtraction(entry.Rel) {
		return entry
	}
	lineCount := bytes.Count(entry.Data, []byte{'\n'}) + 1
	if lineCount <= opts.MaxLines {
		hdrLen := len(fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", entry.Rel, lineCount, len(entry.Data)))
		fullBytes := hdrLen + numberedLinesByteLen(len(entry.Data), lineCount) + 1
		if fullBytes <= shareHint {
			return entry
		}
	}
	text := string(entry.Data)
	lines := strings.Split(text, "\n")
	entry.Lines = lines
	entry.Symbols = extractSymbolsWithText(entry.Rel, text, lines)
	entry.SymbolsReady = true
	return entry
}

func recordFirstErrIdx(firstErr *atomic.Int64, idx int) {
	target := int64(idx)
	for {
		cur := firstErr.Load()
		if cur <= target {
			return
		}
		if firstErr.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (s *sandbox) readSmartFiles(paths []string, opts readSmartOptions) (string, error) {
	opts = normalizeReadSmartOptions(opts)
	n := len(paths)
	if n == 0 {
		return "", nil
	}
	baseCtx := s.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if err := baseCtx.Err(); err != nil {
		return "", err
	}

	shareHint := opts.MaxBytes
	if n > 1 {
		shareHint = min(max(opts.MaxBytes/n, 400), opts.MaxBytes)
	}

	prep := make([]readSmartPrepared, n)
	allSmall := true
	totalFullBytes := 0
	formattedIdx := 0
	remaining := opts.MaxBytes
	var out strings.Builder

	flushFormatted := func(upto int) {
		if allSmall && totalFullBytes <= opts.MaxBytes {
			return
		}
		for formattedIdx < upto {
			p := prep[formattedIdx]
			if p.entry.Missing {
				remaining -= appendReadSmartSection(&out, p, 0, opts)
			} else {
				share := computeReadSmartShare(remaining, n, formattedIdx)
				remaining -= appendReadSmartSection(&out, p, share, opts)
			}
			prep[formattedIdx] = readSmartPrepared{}
			formattedIdx++
		}
	}

	if n <= 4 {
		for i, p := range paths {
			if err := baseCtx.Err(); err != nil {
				return "", err
			}
			abs, rel, err := s.resolvePath(p)
			if err != nil {
				return "", err
			}
			var entry readSmartEntry
			if (!allSmall || totalFullBytes > opts.MaxBytes) && remaining <= 0 {
				entry, err = s.readSmartEntryMetadataOnly(abs, rel, opts)
			} else {
				entry, err = s.readSmartEntry(abs, rel, opts, shareHint)
			}
			if err != nil {
				return "", err
			}
			pe, fullBytes := prepareReadSmartEntry(entry, opts)
			if !pe.isSmall {
				allSmall = false
			}
			prep[i] = pe
			totalFullBytes += fullBytes
			flushFormatted(i + 1)
		}
		if allSmall && totalFullBytes <= opts.MaxBytes {
			return formatReadSmartFull(prep, totalFullBytes), nil
		}
		return strings.TrimRight(out.String(), "\n"), nil
	}

	entries := make([]readSmartEntry, n)
	errs := make([]error, n)
	done := make([]bool, n)

	runRange := func(start, end int, metadataOnly bool) error {
		waveLen := end - start
		if waveLen <= 0 {
			return nil
		}
		waveCtx, cancelWave := context.WithCancel(baseCtx)
		defer cancelWave()

		var firstErr atomic.Int64
		firstErr.Store(int64(end))

		runParallelWaves(waveCtx, waveLen, 0, func(_, offset int) int {
			idx := start + offset
			if waveCtx.Err() != nil || int64(idx) >= firstErr.Load() {
				return 0
			}
			abs, rel, err := s.resolvePath(paths[idx])
			if err != nil {
				errs[idx] = err
				done[idx] = true
				recordFirstErrIdx(&firstErr, idx)
				if idx == start {
					cancelWave()
				}
				return 0
			}
			var entry readSmartEntry
			if metadataOnly {
				entry, err = s.readSmartEntryMetadataOnly(abs, rel, opts)
			} else {
				entry, err = s.readSmartEntry(abs, rel, opts, shareHint)
				if err == nil {
					entry = prepareSmartEntryWithSymbols(entry, opts, shareHint)
				}
			}
			if err != nil {
				errs[idx] = err
				done[idx] = true
				recordFirstErrIdx(&firstErr, idx)
				if idx == start {
					cancelWave()
				}
				return 0
			}
			entries[idx] = entry
			done[idx] = true
			return 1
		})

		for i := start; i < end; i++ {
			if errs[i] != nil {
				return errs[i]
			}
			if !done[i] {
				if err := baseCtx.Err(); err != nil {
					return err
				}
				return context.Canceled
			}
		}
		return nil
	}

	workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, n)
	waveSize := workers
	maxWave := workers * 4

	for start := 0; start < n; {
		if (!allSmall || totalFullBytes > opts.MaxBytes) && remaining <= 0 {
			if err := runRange(start, n, true); err != nil {
				return "", err
			}
			for i := start; i < n; i++ {
				pe, fullBytes := prepareReadSmartEntry(entries[i], opts)
				entries[i] = readSmartEntry{}
				if !pe.isSmall {
					allSmall = false
				}
				prep[i] = pe
				totalFullBytes += fullBytes
			}
			flushFormatted(n)
			break
		}

		curWave := waveSize
		if !allSmall || totalFullBytes > opts.MaxBytes {
			estFiles := max(remaining/400+1, workers)
			if curWave > estFiles {
				curWave = estFiles
			}
		}
		end := min(start+curWave, n)
		if err := runRange(start, end, false); err != nil {
			return "", err
		}
		for i := start; i < end; i++ {
			pe, fullBytes := prepareReadSmartEntry(entries[i], opts)
			entries[i] = readSmartEntry{}
			if !pe.isSmall {
				allSmall = false
			}
			prep[i] = pe
			totalFullBytes += fullBytes
		}
		flushFormatted(end)

		start = end
		if waveSize < maxWave {
			waveSize = min(waveSize*2, maxWave)
		}
	}

	if allSmall && totalFullBytes <= opts.MaxBytes {
		return formatReadSmartFull(prep, totalFullBytes), nil
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func (s *sandbox) recordOriginal(abs, rel string) error {
	if _, exists := s.originals[abs]; exists {
		return nil
	}
	data, err := s.readDiskFileBounded(abs)
	if err == nil {
		s.originals[abs] = origFileSnap{existed: true, data: data}
	} else if errors.Is(err, os.ErrNotExist) {
		s.originals[abs] = origFileSnap{existed: false}
	} else {
		return err
	}
	s.originalOrder = append(s.originalOrder, rel)
	s.absByRel[rel] = abs
	return nil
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

func (s *sandbox) checkWriteAllowed(abs, rel string) error {
	return s.checkWriteAllowedData(abs, rel, nil)
}

func (s *sandbox) checkWriteAllowedData(abs, rel string, pendingData []byte) error {
	if s.readOnly {
		return errors.New("write operations are disabled in read-only mode (code_read)")
	}
	if !s.allowShell && (isGitMetadataPath(rel) || isGitMetadataPath(abs) || s.isBareGitMetadataWriteWithData(abs, pendingData)) {
		display := rel
		if display == "" || (!isGitMetadataPath(rel) && isGitMetadataPath(abs) && abs != "") {
			display = abs
		}
		return fmt.Errorf("writing to %q is blocked when shell execution is disabled (allowShell=false)", display)
	}
	return nil
}

func (s *sandbox) invalidateDirCachePath(path string) {
	s.dirCache.Invalidate(path)
}

func (s *sandbox) invalidateCommittedData() {
	s.committedData = nil
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.closeZipCache()
	s.dirCache.Clear()
}

func (s *sandbox) disableCommittedData() {
	s.committedDataDisabled = true
	s.committedData = nil
	s.gitValidationCacheDisabled = true
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.closeZipCache()
	s.dirCache.Disable()
}

func (s *sandbox) writeContainedFile(abs string, data []byte) error {
	resolvedAbs, resolvedRel, err := s.resolvePath(abs)
	if err != nil {
		return err
	}
	if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
		return err
	}
	return s.writeResolvedFile(resolvedAbs, data)
}

func (s *sandbox) invalidateGitValidationForWrittenPath(resolvedAbs string, data []byte, lstatChecked, isSymlink bool) {
	if s.gitValidationCache == nil && globalGitValidation.isEmpty() {
		return
	}
	cp := filepath.Clean(resolvedAbs)
	if !lstatChecked {
		info, err := os.Lstat(cp)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
		}
	}
	if isSymlink || isGitMetadataPath(cp) || s.isBareGitMetadataWriteWithData(cp, data) {
		s.gitValidationCache = nil
		if isSymlink {
			s.invalidateGlobalGitValidationCache(filepath.Dir(cp), cp)
		} else {
			s.invalidateGlobalGitValidationCacheCanonical(filepath.Dir(cp))
		}
		return
	}
	if s.gitValidationCache != nil {
		for k, entry := range s.gitValidationCache {
			if entry.fingerprint == nil || entry.fingerprint.overflow || entry.fingerprint.tracksPath(cp) {
				delete(s.gitValidationCache, k)
			}
		}
		if len(s.gitValidationCache) == 0 {
			s.gitValidationCache = nil
		}
	}
	if globalGitValidation.invalidatePath(cp) {
		s.gitValidationCache = nil
	}
}

func (s *sandbox) afterWriteResolvedFile(resolvedAbs string, data []byte) {
	lstatChecked, isSymlink := s.invalidateCommonDirCacheForPath(resolvedAbs)
	s.invalidateZipCachePath(resolvedAbs)
	s.invalidateGitValidationForWrittenPath(resolvedAbs, data, lstatChecked, isSymlink)
}

func (s *sandbox) canonicalRoot() (string, error) {
	if s.realRoot != "" {
		return s.realRoot, nil
	}
	realRoot, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
	}
	return realRoot, nil
}

func (s *sandbox) writeResolvedFile(resolvedAbs string, data []byte) error {
	var (
		createdParents bool
		err            error
	)
	if s.pinnedRoot != nil {
		createdParents, err = s.pinnedRoot.WriteRegularFile(resolvedAbs, data, 0644)
	} else {
		realRoot, rerr := s.canonicalRoot()
		if rerr != nil {
			return rerr
		}
		createdParents, err = safepath.WriteRegularFileContained(realRoot, resolvedAbs, data, 0644)
	}
	if createdParents {
		s.invalidateDirCachePath(filepath.Dir(resolvedAbs))
	}
	if err != nil {
		return err
	}
	s.afterWriteResolvedFile(resolvedAbs, data)
	return nil
}

func (s *sandbox) removeResolvedFile(resolvedAbs string) error {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.RemoveFile(resolvedAbs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return err
	}
	return safepath.RemoveFileContained(realRoot, resolvedAbs)
}

// stageWriteResolved stages or writes a file whose path was already resolved and
// checked for write permission in the current synchronous host call.
// When hasOrig is true, origData is stored directly as the original snapshot if
// abs has not been recorded yet, avoiding a redundant disk read and copy.
// Callers must pass a fresh, unmutated data slice.
func (s *sandbox) stageWriteResolved(abs, rel string, data []byte, origData []byte, hasOrig bool) error {
	if _, exists := s.originals[abs]; !exists {
		if hasOrig {
			s.originals[abs] = origFileSnap{existed: true, data: origData}
			s.originalOrder = append(s.originalOrder, rel)
			s.absByRel[rel] = abs
		} else if err := s.recordOriginal(abs, rel); err != nil {
			return err
		}
	}
	delete(s.netDiffCache, abs)
	if s.dryRun || s.atomic {
		_, exists := s.staged[abs]
		if !exists {
			s.stagedOrder = append(s.stagedOrder, abs)
		}
		s.staged[abs] = data
		s.indexStagedPath(abs, data, !exists)
		return nil
	}
	if err := s.checkWriteAllowedData(abs, rel, data); err != nil {
		return err
	}
	if err := s.writeResolvedFile(abs, data); err != nil {
		return err
	}
	s.committedOnDisk[abs] = true
	s.indexCommittedPath(abs)
	if !s.committedDataDisabled {
		if s.committedData == nil {
			s.committedData = make(map[string][]byte)
		}
		s.committedData[abs] = data
	}
	return nil
}

func (s *sandbox) commitStaged() error {
	if s.dryRun || len(s.stagedOrder) == 0 {
		return nil
	}
	// Clear cached parent directories before re-verifying staged paths so any
	// external directory-to-symlink swap between stage and commit is caught.
	s.dirCache.Clear()
	type stagedCommit struct {
		origAbs     string
		resolvedAbs string
		resolvedRel string
		data        []byte
	}
	entries := make([]stagedCommit, 0, len(s.stagedOrder))
	// Pre-flight validate all staged paths before writing anything to disk
	// so atomic commits cannot partially materialize a bare Git repository.
	for _, abs := range s.stagedOrder {
		resolvedAbs, resolvedRel, err := s.resolvePath(abs)
		if err != nil {
			return err
		}
		data := s.staged[abs]
		if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
			return err
		}
		entries = append(entries, stagedCommit{
			origAbs:     abs,
			resolvedAbs: resolvedAbs,
			resolvedRel: resolvedRel,
			data:        data,
		})
	}
	if !s.committedDataDisabled && s.committedData == nil {
		s.committedData = make(map[string][]byte, len(entries))
	}
	for _, entry := range entries {
		if err := s.checkWriteAllowedData(entry.resolvedAbs, entry.resolvedRel, entry.data); err != nil {
			return err
		}
		if err := s.writeResolvedFile(entry.resolvedAbs, entry.data); err != nil {
			return err
		}
		s.committedOnDisk[entry.origAbs] = true
		s.indexCommittedPath(entry.origAbs)
		if !s.committedDataDisabled {
			s.committedData[entry.origAbs] = entry.data
		}
	}
	s.staged = make(map[string][]byte)
	s.stagedOrder = nil
	s.stagedCommonDirs = nil
	return nil
}

func (s *sandbox) revertAll() (int, error) {
	reverted := len(s.originalOrder)
	var firstErr error
	if !s.dryRun {
		// Clear cached parent directories before re-verifying reverted paths so
		// any directory-to-symlink swap prior to revert is caught.
		s.dirCache.Clear()
		for _, rel := range s.originalOrder {
			abs := s.absByRel[rel]
			if !s.committedOnDisk[abs] {
				continue
			}
			orig := s.originals[abs]
			if orig.existed {
				if err := s.writeContainedFile(abs, orig.data); err != nil && firstErr == nil {
					firstErr = err
				}
			} else {
				resolvedAbs, resolvedRel, rerr := s.resolvePath(abs)
				if rerr != nil {
					if firstErr == nil {
						firstErr = rerr
					}
					continue
				}
				if cerr := s.checkWriteAllowed(resolvedAbs, resolvedRel); cerr != nil {
					if firstErr == nil {
						firstErr = cerr
					}
					continue
				}
				if err := s.removeResolvedFile(resolvedAbs); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
					firstErr = err
				} else {
					s.invalidateDirCachePath(resolvedAbs)
					s.invalidateCommonDirCacheForPath(resolvedAbs)
				}
			}
		}
	}
	s.staged = make(map[string][]byte)
	s.stagedOrder = nil
	s.stagedOrCommittedLayout = nil
	s.stagedCommonDirs = nil
	s.committedCommonDirs = nil
	s.commonDirDiskCache = nil
	s.workspaceCommonDirs = nil
	s.invalidateGlobalWorkspaceCommonDirCache()
	s.originals = make(map[string]origFileSnap)
	s.originalOrder = nil
	s.absByRel = make(map[string]string)
	s.committedOnDisk = make(map[string]bool)
	s.invalidateCommittedData()
	s.netDiffCache = make(map[string]cachedNetDiff)
	s.diffBytes = 0
	return reverted, firstErr
}

const (
	maxSyntaxCheckWarnings   = 10
	maxSyntaxCheckFiles      = 20
	maxSyntaxCheckFileBytes  = 1024 * 1024     // 1 MiB per file
	maxSyntaxCheckTotalBytes = 2 * 1024 * 1024 // 2 MiB per turn
)

func isSyntaxCheckEligible(rel string, data []byte) bool {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return false
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go", ".json":
		return true
	default:
		return false
	}
}

func checkEditedFileSyntax(rel string, data []byte) string {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, rel, data, parser.SkipObjectResolution)
		if err == nil {
			return ""
		}
		msg := strings.TrimSpace(err.Error())
		if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
			msg = msg[:nl]
		}
		if len(msg) > 180 {
			msg = trimUTF8Prefix(msg, 177) + "..."
		}
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "string literal not terminated") || strings.Contains(lower, "newline in string") || strings.Contains(lower, "illegal character") {
			msg += " (hint: in JS template literals, escape \\n as \\\\n or use String.raw)"
		}
		return msg
	case ".json":
		if json.Valid(data) {
			return ""
		}
		var sink any
		if err := json.Unmarshal(data, &sink); err != nil {
			msg := strings.TrimSpace(err.Error())
			if len(msg) > 160 {
				msg = trimUTF8Prefix(msg, 157) + "..."
			}
			return fmt.Sprintf("%s: invalid JSON: %s", rel, msg)
		}
		return fmt.Sprintf("%s: invalid JSON", rel)
	default:
		return ""
	}
}

type syntaxCandidate struct {
	rel  string
	data []byte
}

func checkEditedFilesSyntaxParallel(candidates []syntaxCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), len(candidates), 8)
	if len(candidates) == 1 || workers <= 1 {
		var warnings []string
		for _, c := range candidates {
			if warn := checkEditedFileSyntax(c.rel, c.data); warn != "" {
				warnings = append(warnings, warn)
				if len(warnings) >= maxSyntaxCheckWarnings {
					break
				}
			}
		}
		return warnings
	}

	results := make([]string, len(candidates))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(candidates) {
					return
				}
				c := candidates[idx]
				results[idx] = checkEditedFileSyntax(c.rel, c.data)
			}
		}()
	}
	wg.Wait()

	var warnings []string
	for _, warn := range results {
		if warn == "" {
			continue
		}
		warnings = append(warnings, warn)
		if len(warnings) >= maxSyntaxCheckWarnings {
			break
		}
	}
	return warnings
}

// computeNetDiffs produces one clean net diff per modified file (original disk content vs final content).
func (s *sandbox) computeNetDiffs(committedOnly bool) (edited []string, diffs []string) {
	s.diffBytes = 0
	s.syntaxWarnings = nil
	omittedFiles := 0
	syntaxBytesChecked := 0
	syntaxBudgetExhausted := false
	var syntaxCandidates []syntaxCandidate
	for _, rel := range s.originalOrder {
		abs := s.absByRel[rel]
		if committedOnly && !s.committedOnDisk[abs] {
			continue
		}
		orig := s.originals[abs]
		var curBytes []byte
		var readErr error
		if !committedOnly {
			if stData, ok := s.staged[abs]; ok {
				curBytes = stData
			} else if cmData, ok := s.committedData[abs]; ok {
				curBytes = cmData
			} else {
				curBytes, readErr = s.readDiskFileBounded(abs)
			}
		} else if cmData, ok := s.committedData[abs]; ok {
			curBytes = cmData
		} else {
			curBytes, readErr = s.readDiskFileBounded(abs)
		}
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			edited = append(edited, rel)
			if s.diffMode != "none" {
				if len(diffs) < 20 {
					diffs = append(diffs, fmt.Sprintf("--- %s (diff skipped: %v)", rel, readErr))
				} else {
					omittedFiles++
				}
			}
			continue
		}
		if orig.existed && bytes.Equal(orig.data, curBytes) {
			continue
		}
		edited = append(edited, rel)
		if s.diffMode != "none" && !syntaxBudgetExhausted &&
			len(syntaxCandidates) < maxSyntaxCheckFiles &&
			isSyntaxCheckEligible(rel, curBytes) {
			if syntaxBytesChecked+len(curBytes) > maxSyntaxCheckTotalBytes {
				syntaxBudgetExhausted = true
			} else {
				syntaxBytesChecked += len(curBytes)
				syntaxCandidates = append(syntaxCandidates, syntaxCandidate{
					rel:  rel,
					data: curBytes,
				})
			}
		}
		if s.diffMode != "none" {
			if len(diffs) < 20 {
				if d := s.formatNetDiff(abs, rel, orig.data, curBytes); d != "" {
					diffs = append(diffs, d)
				}
			} else {
				omittedFiles++
			}
		}
	}
	if len(syntaxCandidates) > 0 {
		s.syntaxWarnings = checkEditedFilesSyntaxParallel(syntaxCandidates)
	}
	if omittedFiles > 0 {
		diffs = append(diffs, fmt.Sprintf("... (+%d more edited files omitted from diffs)", omittedFiles))
	}
	return edited, diffs
}

func normalizeDiffMode(raw string, dryRun bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "stat", "compact", "full", "auto":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		if dryRun {
			return "compact"
		}
		return "auto"
	}
}

func (s *sandbox) formatDiff(rel, oldText, newText string) string {
	return s.formatDiffWithCache("", rel, oldText, newText, nil, false)
}

func (s *sandbox) putNetDiffCache(abs string, entry cachedNetDiff) {
	if s.netDiffCache == nil {
		s.netDiffCache = make(map[string]cachedNetDiff)
	}
	s.netDiffCache[abs] = entry
}

// formatDiffForEdit formats a diff for fs.edit / fs.editLines and caches the result
// for computeNetDiffs when the pre-edit bytes match the recorded original file.
func (s *sandbox) formatDiffForEdit(abs, rel string, oldBytes []byte, oldText string, newBytes []byte, newText string) string {
	orig, hasOrig := s.originals[abs]
	canCache := hasOrig && bytes.Equal(oldBytes, orig.data)
	return s.formatDiffWithCache(abs, rel, oldText, newText, newBytes, canCache)
}

func (s *sandbox) formatDiffForEditBytes(abs, rel string, oldBytes, newBytes []byte) string {
	orig, hasOrig := s.originals[abs]
	canCache := hasOrig && bytes.Equal(oldBytes, orig.data)
	return s.formatDiffBytesWithCache(abs, rel, oldBytes, newBytes, canCache)
}

func (s *sandbox) formatDiffBytesWithCache(abs, rel string, oldBytes, newBytes []byte, canCache bool) string {
	if s.diffMode == "none" || bytes.Equal(oldBytes, newBytes) {
		return ""
	}
	ctxLines := 3
	if s.diffMode == "stat" || (s.diffMode != "compact" && s.diffMode != "full" && s.diffBytes >= 2600) {
		ctxLines = 0
	}
	origWin, curWin, baseLine := trimCommonLineWindowBytes(oldBytes, newBytes, ctxLines)
	oldText := string(origWin)
	newText := string(curWin)

	switch s.diffMode {
	case "stat":
		added, removed := diffStats(oldText, newText)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     added,
				removed:   removed,
				hasCounts: true,
			})
		}
		return formatDiffStat(rel, added, removed)
	case "compact":
		ops := myersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n"))
		d := formatSimpleDiffFromOpsWithOffset(rel, ops, 20, baseLine)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:         rel,
				postBytes:   newBytes,
				compactDiff: d,
				hasCompact:  true,
			})
		}
		return d
	case "full":
		ops := myersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n"))
		d := formatSimpleDiffFromOpsWithOffset(rel, ops, 60, baseLine)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				fullDiff:  d,
				hasFull:   true,
			})
		}
		return d
	default: // "auto": compact ±3-line diff for small edits while within inline budget, else stat
		maxTraceD := 25
		if s.diffBytes >= 2600 {
			maxTraceD = 0
		}
		res := myersLineDiffWithLimit(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), maxTraceD)
		if res.added+res.removed <= 25 && s.diffBytes < 2600 && res.hasOps {
			d := formatSimpleDiffFromOpsWithOffset(rel, res.ops, 20, baseLine)
			if canCache {
				s.putNetDiffCache(abs, cachedNetDiff{
					rel:         rel,
					postBytes:   newBytes,
					added:       res.added,
					removed:     res.removed,
					hasCounts:   true,
					compactDiff: d,
					hasCompact:  true,
				})
			}
			if s.diffBytes+len(d) <= 3200 {
				s.diffBytes += len(d)
				return d
			}
			st := formatDiffStat(rel, res.added, res.removed)
			s.diffBytes += len(st)
			return st
		}
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     res.added,
				removed:   res.removed,
				hasCounts: true,
			})
		}
		st := formatDiffStat(rel, res.added, res.removed)
		s.diffBytes += len(st)
		return st
	}
}

func (s *sandbox) formatDiffWithCache(abs, rel, oldText, newText string, newBytes []byte, canCache bool) string {
	switch s.diffMode {
	case "none":
		return ""
	case "stat":
		added, removed := diffStats(oldText, newText)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     added,
				removed:   removed,
				hasCounts: true,
			})
		}
		return formatDiffStat(rel, added, removed)
	case "compact":
		d := makeSimpleDiff(rel, oldText, newText, 20)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:         rel,
				postBytes:   newBytes,
				compactDiff: d,
				hasCompact:  true,
			})
		}
		return d
	case "full":
		d := makeSimpleDiff(rel, oldText, newText, 60)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				fullDiff:  d,
				hasFull:   true,
			})
		}
		return d
	default: // "auto": compact ±3-line diff for small edits while within inline budget, else stat
		if oldText == newText {
			return ""
		}
		maxTraceD := myersEarlyAbortProbeD
		if s.diffBytes >= 2600 {
			maxTraceD = 0
		}
		res := myersLineDiffWithLimit(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), maxTraceD)
		if res.added+res.removed <= myersEarlyAbortProbeD && s.diffBytes < 2600 && res.hasOps {
			d := formatSimpleDiffFromOps(rel, res.ops, 20)
			if canCache {
				s.putNetDiffCache(abs, cachedNetDiff{
					rel:         rel,
					postBytes:   newBytes,
					added:       res.added,
					removed:     res.removed,
					hasCounts:   true,
					compactDiff: d,
					hasCompact:  true,
				})
			}
			if s.diffBytes+len(d) <= 3200 {
				s.diffBytes += len(d)
				return d
			}
			st := formatDiffStat(rel, res.added, res.removed)
			s.diffBytes += len(st)
			return st
		}
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     res.added,
				removed:   res.removed,
				hasCounts: true,
			})
		}
		st := formatDiffStat(rel, res.added, res.removed)
		s.diffBytes += len(st)
		return st
	}
}

// formatNetDiff returns the net diff for computeNetDiffs, reusing netDiffCache when
// post-edit content matches and the cached representation satisfies current budget rules.
func (s *sandbox) formatNetDiff(abs, rel string, origBytes, curBytes []byte) string {
	if s.diffMode == "none" {
		return ""
	}
	if entry, ok := s.netDiffCache[abs]; ok && entry.rel == rel && bytes.Equal(entry.postBytes, curBytes) {
		switch s.diffMode {
		case "stat":
			if entry.hasCounts {
				return formatDiffStat(rel, entry.added, entry.removed)
			}
		case "compact":
			if entry.hasCompact {
				return entry.compactDiff
			}
		case "full":
			if entry.hasFull {
				return entry.fullDiff
			}
		default: // "auto"
			if entry.hasCounts {
				if entry.added+entry.removed <= 25 && s.diffBytes < 2600 {
					if entry.hasCompact {
						d := entry.compactDiff
						if s.diffBytes+len(d) <= 3200 {
							s.diffBytes += len(d)
							return d
						}
						st := formatDiffStat(rel, entry.added, entry.removed)
						s.diffBytes += len(st)
						return st
					}
					// Cached entry only has counts (e.g. fs.edit ran with diffBytes >= 2600),
					// while computeNetDiffs has budget for a compact diff; recompute below.
				} else {
					st := formatDiffStat(rel, entry.added, entry.removed)
					s.diffBytes += len(st)
					return st
				}
			}
		}
	}
	return s.formatDiffBytesWithCache("", rel, origBytes, curBytes, false)
}

// validateFilesMapPath rejects mis-serialized or malformed keys in the top-level
// code_exec `files` map (e.g. literal double quotes emitted by tool-call serializers
// around keys containing '/', control characters, or empty/whitespace-only keys).
func validateFilesMapPath(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return errors.New("empty path is not allowed")
	}
	for _, r := range relPath {
		if r == '"' {
			return errors.New(`path contains literal double quote '"' (likely a mis-serialized map key; pass raw contents via simple vars keys like vars.a + fs.write("path/to/file", vars.a) instead)`)
		}
		if unicode.IsControl(r) {
			return fmt.Errorf("path contains control character %U", r)
		}
	}
	return nil
}

func (s *sandbox) resolvePath(rel string) (string, string, error) {
	if s.resolveHook != nil {
		s.resolveHook()
	}
	if rel == "" {
		rel = "."
	}
	var target string
	if filepath.IsAbs(rel) {
		target = filepath.Clean(rel)
	} else {
		target = filepath.Clean(filepath.Join(s.root, rel))
	}
	// Resolve symlinks on root (using cached realRoot when already canonicalized) and fail closed.
	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			return "", "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	checkPath, err := safepath.ResolveCanonicalPathWithCache(realRoot, target, &s.dirCache)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve path %q: %w", rel, err)
	}

	relOut, ok := safepath.RelWithinRoot(realRoot, checkPath)
	if !ok {
		return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
	}
	return checkPath, filepath.ToSlash(relOut), nil
}

// globKind identifies the specialized fast-path matcher selected by compileGlob.
type globKind uint8

const (
	globKindNone globKind = iota
	globKindMatchAll
	globKindExact                  // relPath == a
	globKindPrefix                 // strings.HasPrefix(relPath, a)
	globKindSuffix                 // strings.HasSuffix(relPath, a)
	globKindPathSuffix             // matchPathSuffix(relPath, a)
	globKindAnySegment             // strings.HasPrefix(relPath, a) || strings.Contains(relPath, b)
	globKindPrefixSingleStarSuffix // prefix + [^/]* + suffix
	globKindPrefixAnySuffix        // prefix + .* + suffix
	globKindPrefixPathSuffix       // prefix + (?:.*/)? + suffix
	globKindSuffixSet              // any s in list: strings.HasSuffix(relPath, s)
	globKindExactSet               // any s in list: relPath == s
	globKindMulti                  // any m in sub: m.matchNormalized(relPath)
	globKindRegex                  // re != nil && re.MatchString(relPath)
)

const maxGlobBraceExpansion = 16

type globMatcher struct {
	kind globKind
	a    string
	b    string
}

func normalizeGlobPath(p string) string {
	return filepath.ToSlash(strings.TrimPrefix(p, "./"))
}

func matchPathSuffix(path, suffix string) bool {
	if !strings.HasSuffix(path, suffix) {
		return false
	}
	return len(path) == len(suffix) || path[len(path)-len(suffix)-1] == '/'
}

func (m globMatcher) matchNormalized(relPath string) bool {
	switch m.kind {
	case globKindMatchAll:
		return true
	case globKindExact:
		return relPath == m.a
	case globKindPrefix:
		return strings.HasPrefix(relPath, m.a)
	case globKindSuffix:
		return strings.HasSuffix(relPath, m.a)
	case globKindPathSuffix:
		return matchPathSuffix(relPath, m.a)
	case globKindAnySegment:
		return strings.HasPrefix(relPath, m.a) || strings.Contains(relPath, m.b)
	case globKindPrefixSingleStarSuffix:
		return len(relPath) >= len(m.a)+len(m.b) &&
			strings.HasPrefix(relPath, m.a) &&
			strings.HasSuffix(relPath, m.b) &&
			strings.IndexByte(relPath[len(m.a):len(relPath)-len(m.b)], '/') < 0
	case globKindPrefixAnySuffix:
		return len(relPath) >= len(m.a)+len(m.b) &&
			strings.HasPrefix(relPath, m.a) &&
			strings.HasSuffix(relPath, m.b)
	case globKindPrefixPathSuffix:
		return strings.HasPrefix(relPath, m.a) && matchPathSuffix(relPath[len(m.a):], m.b)
	default:
		return false
	}
}

// expandSimpleBraces expands non-nested, balanced {a,b} brace groups into
// candidate patterns when the expanded count stays within maxExpanded and
// expansion cannot alter wildcard tokenization.
func expandSimpleBraces(pattern string, maxExpanded int) ([]string, bool) {
	if maxExpanded <= 0 {
		return nil, false
	}
	results := []string{""}
	i := 0
	for i < len(pattern) {
		openIdx := strings.IndexByte(pattern[i:], '{')
		closeBeforeOpen := strings.IndexByte(pattern[i:], '}')
		if closeBeforeOpen >= 0 && (openIdx < 0 || closeBeforeOpen < openIdx) {
			return nil, false
		}
		if openIdx < 0 {
			tail := pattern[i:]
			for j := range results {
				results[j] += tail
			}
			break
		}
		openPos := i + openIdx
		prefix := pattern[i:openPos]
		closeIdx := strings.IndexByte(pattern[openPos+1:], '}')
		if closeIdx < 0 {
			return nil, false
		}
		closePos := openPos + 1 + closeIdx
		body := pattern[openPos+1 : closePos]
		if strings.IndexByte(body, '{') >= 0 {
			return nil, false
		}
		alts := strings.Split(body, ",")
		if len(results)*len(alts) > maxExpanded {
			return nil, false
		}
		prevIsStar := openPos > 0 && pattern[openPos-1] == '*'
		nextIsStarOrSlash := closePos+1 < len(pattern) && (pattern[closePos+1] == '*' || pattern[closePos+1] == '/')
		for _, alt := range alts {
			if strings.ContainsAny(alt, "*?/") {
				return nil, false
			}
			if alt == "" && (prevIsStar || nextIsStarOrSlash) {
				return nil, false
			}
		}
		next := make([]string, 0, len(results)*len(alts))
		for _, r := range results {
			base := r + prefix
			for _, alt := range alts {
				next = append(next, base+alt)
			}
		}
		results = next
		i = closePos + 1
	}
	return results, true
}

// classifySimpleGlob maps a normalized pattern containing no ?, {, or }
// into a specialized allocation-free globMatcher.
func classifySimpleGlob(p string) (globMatcher, bool) {
	if p == "" || p == "*" || p == "**" || p == "**/*" {
		return globMatcher{kind: globKindMatchAll}, true
	}
	firstStar := strings.IndexByte(p, '*')
	if firstStar < 0 {
		return globMatcher{kind: globKindExact, a: p}, true
	}
	// Check for **/
	if firstStar+2 < len(p) && p[firstStar+1] == '*' && p[firstStar+2] == '/' {
		prefix := p[:firstStar]
		rest := p[firstStar+3:]
		if strings.IndexByte(rest, '*') < 0 {
			if prefix == "" {
				return globMatcher{kind: globKindPathSuffix, a: rest}, true
			}
			return globMatcher{kind: globKindPrefixPathSuffix, a: prefix, b: rest}, true
		}
		if rest[0] == '*' && strings.IndexByte(rest[1:], '*') < 0 {
			suffix := rest[1:]
			if prefix == "" && suffix == "" {
				return globMatcher{kind: globKindMatchAll}, true
			}
			if prefix == "" {
				return globMatcher{kind: globKindSuffix, a: suffix}, true
			}
			if suffix == "" {
				return globMatcher{kind: globKindPrefix, a: prefix}, true
			}
			return globMatcher{kind: globKindPrefixAnySuffix, a: prefix, b: suffix}, true
		}
		if prefix == "" {
			if mid, ok := strings.CutSuffix(rest, "/**/*"); ok && mid != "" && strings.IndexByte(mid, '*') < 0 {
				return globMatcher{kind: globKindAnySegment, a: mid + "/", b: "/" + mid + "/"}, true
			}
			if mid, ok := strings.CutSuffix(rest, "/**"); ok && mid != "" && strings.IndexByte(mid, '*') < 0 {
				return globMatcher{kind: globKindAnySegment, a: mid + "/", b: "/" + mid + "/"}, true
			}
		}
		return globMatcher{}, false
	}
	// Check for ** (not followed by /)
	if firstStar+1 < len(p) && p[firstStar+1] == '*' {
		prefix := p[:firstStar]
		rest := p[firstStar+2:]
		if strings.IndexByte(rest, '*') >= 0 {
			return globMatcher{}, false
		}
		if prefix == "" && rest == "" {
			return globMatcher{kind: globKindMatchAll}, true
		}
		if prefix == "" {
			return globMatcher{kind: globKindSuffix, a: rest}, true
		}
		if rest == "" {
			return globMatcher{kind: globKindPrefix, a: prefix}, true
		}
		return globMatcher{kind: globKindPrefixAnySuffix, a: prefix, b: rest}, true
	}
	// Single *
	prefix := p[:firstStar]
	rest := p[firstStar+1:]
	if strings.IndexByte(rest, '*') >= 0 {
		return globMatcher{}, false
	}
	return globMatcher{kind: globKindPrefixSingleStarSuffix, a: prefix, b: rest}, true
}

func compileGlobRegex(pattern string) (*regexp.Regexp, error) {
	var re strings.Builder
	re.WriteString("^")
	braceDepth := 0
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				if i+2 < len(pattern) && pattern[i+2] == '/' {
					re.WriteString("(?:.*/)?")
					i += 2
				} else {
					re.WriteString(".*")
					i++
				}
			} else {
				re.WriteString("[^/]*")
			}
		case '?':
			re.WriteString("[^/]")
		case '{':
			braceDepth++
			re.WriteString("(?:")
		case '}':
			if braceDepth > 0 {
				braceDepth--
				re.WriteByte(')')
			} else {
				re.WriteString("\\}")
			}
		case ',':
			if braceDepth > 0 {
				re.WriteByte('|')
			} else {
				re.WriteByte(',')
			}
		case '.', '+', '(', ')', '|', '^', '$', '[', ']', '\\':
			re.WriteByte('\\')
			re.WriteByte(c)
		default:
			re.WriteByte(c)
		}
	}
	for braceDepth > 0 {
		re.WriteByte(')')
		braceDepth--
	}
	re.WriteString("$")
	return regexp.Compile(re.String())
}

// compiledGlob is a reusable glob matcher compiled once from a pattern.
// It supports "**" recursive segments and "{a,b,c}" brace alternation.
type compiledGlob struct {
	globMatcher
	list         []string
	sub          []globMatcher
	re           *regexp.Regexp
	literal      string
	staticPrefix string
}

func analyzeGlobPrefix(pattern string) (literal, staticPrefix string) {
	if pattern == "" {
		return "", ""
	}
	segs := strings.Split(pattern, "/")
	if !strings.ContainsAny(pattern, "*?{}") {
		for _, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				return "", ""
			}
		}
		if len(segs) > 1 {
			return pattern, strings.Join(segs[:len(segs)-1], "/")
		}
		return pattern, ""
	}
	var prefixSegs []string
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "*?{}") {
			break
		}
		prefixSegs = append(prefixSegs, seg)
	}
	return "", strings.Join(prefixSegs, "/")
}

func compileGlob(pattern string) compiledGlob {
	pattern = normalizeGlobPath(pattern)
	if pattern == "" || pattern == "*" || pattern == "**" || pattern == "**/*" {
		return compiledGlob{globMatcher: globMatcher{kind: globKindMatchAll}}
	}
	literal, staticPrefix := analyzeGlobPrefix(pattern)

	if strings.IndexByte(pattern, '?') < 0 {
		if !strings.ContainsAny(pattern, "{}") {
			if m, ok := classifySimpleGlob(pattern); ok {
				return compiledGlob{
					globMatcher:  m,
					literal:      literal,
					staticPrefix: staticPrefix,
				}
			}
		} else if expanded, ok := expandSimpleBraces(pattern, maxGlobBraceExpansion); ok {
			sub := make([]globMatcher, 0, len(expanded))
			allOK := true
			allSuffix := true
			allExact := true
			for _, ep := range expanded {
				m, mOK := classifySimpleGlob(ep)
				if !mOK {
					allOK = false
					break
				}
				if m.kind == globKindMatchAll {
					return compiledGlob{
						globMatcher:  globMatcher{kind: globKindMatchAll},
						literal:      literal,
						staticPrefix: staticPrefix,
					}
				}
				if m.kind != globKindSuffix {
					allSuffix = false
				}
				if m.kind != globKindExact {
					allExact = false
				}
				sub = append(sub, m)
			}
			if allOK && len(sub) > 0 {
				if len(sub) == 1 {
					return compiledGlob{
						globMatcher:  sub[0],
						literal:      literal,
						staticPrefix: staticPrefix,
					}
				}
				if allSuffix {
					list := make([]string, len(sub))
					for i, m := range sub {
						list[i] = m.a
					}
					return compiledGlob{
						globMatcher:  globMatcher{kind: globKindSuffixSet},
						list:         list,
						literal:      literal,
						staticPrefix: staticPrefix,
					}
				}
				if allExact {
					list := make([]string, len(sub))
					for i, m := range sub {
						list[i] = m.a
					}
					return compiledGlob{
						globMatcher:  globMatcher{kind: globKindExactSet},
						list:         list,
						literal:      literal,
						staticPrefix: staticPrefix,
					}
				}
				return compiledGlob{
					globMatcher:  globMatcher{kind: globKindMulti},
					sub:          sub,
					literal:      literal,
					staticPrefix: staticPrefix,
				}
			}
		}
	}

	compiled, err := compileGlobRegex(pattern)
	if err != nil {
		return compiledGlob{}
	}
	return compiledGlob{
		globMatcher:  globMatcher{kind: globKindRegex},
		re:           compiled,
		literal:      literal,
		staticPrefix: staticPrefix,
	}
}

func (g compiledGlob) matchNormalized(relPath string) bool {
	switch g.kind {
	case globKindSuffixSet:
		for _, s := range g.list {
			if strings.HasSuffix(relPath, s) {
				return true
			}
		}
		return false
	case globKindExactSet:
		return slices.Contains(g.list, relPath)
	case globKindMulti:
		for i := range g.sub {
			if g.sub[i].matchNormalized(relPath) {
				return true
			}
		}
		return false
	case globKindRegex:
		return g.re != nil && g.re.MatchString(relPath)
	default:
		return g.globMatcher.matchNormalized(relPath)
	}
}

// compiledGlobSet matches a path against a pre-compiled list of non-empty glob patterns,
// and tracks directory-level prune matchers for patterns matching all descendants of a directory.
type compiledGlobSet struct {
	matchAll    bool
	matchers    []compiledGlob
	dirMatchAll bool
	dirMatchers []compiledGlob
}

func extractDirPrunePattern(normPattern string) string {
	dirPat := normPattern
	stripped := false
	for {
		if before, ok := strings.CutSuffix(dirPat, "/**/*"); ok {
			dirPat = before
			stripped = true
		} else if before, ok := strings.CutSuffix(dirPat, "/**"); ok {
			dirPat = before
			stripped = true
		} else {
			break
		}
	}
	if !stripped || dirPat == "" {
		return ""
	}
	if strings.Count(dirPat, "{") != strings.Count(dirPat, "}") {
		return ""
	}
	return dirPat
}

func compileGlobSet(patterns []string) compiledGlobSet {
	var set compiledGlobSet
	for _, p := range patterns {
		if p == "" {
			continue
		}
		g := compileGlob(p)
		if g.kind == globKindMatchAll {
			return compiledGlobSet{matchAll: true}
		}
		if g.kind != globKindNone {
			set.matchers = append(set.matchers, g)
		}
		norm := normalizeGlobPath(p)
		if dirPat := extractDirPrunePattern(norm); dirPat != "" {
			dg := compileGlob(dirPat)
			if dg.kind == globKindMatchAll {
				set.dirMatchAll = true
			} else if dg.kind != globKindNone {
				set.dirMatchers = append(set.dirMatchers, dg)
			}
		}
	}
	return set
}

func (s compiledGlobSet) matchNormalized(relPath string) bool {
	if s.matchAll {
		return true
	}
	for i := range s.matchers {
		if s.matchers[i].matchNormalized(relPath) {
			return true
		}
	}
	return false
}

func (s compiledGlobSet) hasDirPruning() bool {
	return s.matchAll || s.dirMatchAll || len(s.dirMatchers) > 0
}

func (s compiledGlobSet) shouldSkipDirNormalized(relDir string) bool {
	if s.matchAll {
		return true
	}
	if relDir == "" || relDir == "." {
		return false
	}
	if s.dirMatchAll {
		return true
	}
	for i := range s.dirMatchers {
		if s.dirMatchers[i].matchNormalized(relDir) {
			return true
		}
	}
	return false
}

type walkedFile struct {
	rel      string
	abs      string
	verified bool
}

func relFromRoot(realRoot, p string) string {
	if p == realRoot {
		return ""
	}
	if strings.HasPrefix(p, realRoot) {
		rest := p[len(realRoot):]
		if len(rest) > 0 && rest[0] == filepath.Separator {
			return filepath.ToSlash(rest[1:])
		}
		if len(realRoot) > 0 && realRoot[len(realRoot)-1] == filepath.Separator {
			return filepath.ToSlash(rest)
		}
	}
	rel, err := filepath.Rel(realRoot, p)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

func (s *sandbox) walkEntries(pattern string, maxFiles int, ignore []string) ([]walkedFile, bool, error) {
	return s.walkEntriesFiltered(pattern, maxFiles, ignore, nil)
}

func (s *sandbox) walkEntriesFiltered(pattern string, maxFiles int, ignore []string, allow func(rel string) bool) ([]walkedFile, bool, error) {
	if maxFiles <= 0 {
		maxFiles = 2000
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return nil, false, s.ctx.Err()
	}
	includeGlob := compileGlob(pattern)
	ignoreGlobs := compileGlobSet(ignore)
	if ignoreGlobs.matchAll {
		return nil, false, nil
	}

	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	realRoot = filepath.Clean(realRoot)

	// Fast path for literal file paths: avoid filepath.WalkDir completely.
	if includeGlob.literal != "" {
		lit := includeGlob.literal
		if ignoreGlobs.matchNormalized(lit) {
			return nil, false, nil
		}
		if allow != nil && !allow(lit) {
			return nil, false, nil
		}
		segs := strings.Split(lit, "/")
		cur := realRoot
		for _, seg := range segs[:len(segs)-1] {
			if defaultSkipDirs[seg] {
				return nil, false, nil
			}
			cur = filepath.Join(cur, seg)
			fi, err := os.Lstat(cur)
			if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
				return nil, false, nil
			}
		}
		cur = filepath.Join(cur, segs[len(segs)-1])
		fi, err := os.Lstat(cur)
		if err != nil {
			return nil, false, nil
		}
		abs := cur
		if fi.Mode()&fs.ModeSymlink != 0 {
			resolvedAbs, _, err := s.resolvePath(lit)
			if err != nil {
				return nil, false, nil
			}
			info, err := os.Stat(resolvedAbs)
			if err != nil || !info.Mode().IsRegular() {
				return nil, false, nil
			}
			abs = resolvedAbs
		} else if !fi.Mode().IsRegular() {
			return nil, false, nil
		}
		return []walkedFile{{rel: lit, abs: abs, verified: true}}, false, nil
	}

	// Narrow WalkDir root when pattern has a static directory prefix.
	walkRoot := realRoot
	if includeGlob.staticPrefix != "" {
		segs := strings.Split(includeGlob.staticPrefix, "/")
		cur := realRoot
		var relPrefix strings.Builder
		for i, seg := range segs {
			if defaultSkipDirs[seg] {
				return nil, false, nil
			}
			if i > 0 {
				relPrefix.WriteByte('/')
			}
			relPrefix.WriteString(seg)
			if ignoreGlobs.hasDirPruning() && ignoreGlobs.shouldSkipDirNormalized(relPrefix.String()) {
				return nil, false, nil
			}
			cur = filepath.Join(cur, seg)
			fi, err := os.Lstat(cur)
			if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
				return nil, false, nil
			}
		}
		walkRoot = cur
	}

	hasDirPrune := ignoreGlobs.hasDirPruning()
	var out []walkedFile
	truncated := false
	err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if s.ctx != nil && s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if d.IsDir() {
			if p == walkRoot {
				return nil
			}
			if defaultSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			if hasDirPrune {
				relDir := relFromRoot(realRoot, p)
				if ignoreGlobs.shouldSkipDirNormalized(relDir) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		relSlash := relFromRoot(realRoot, p)
		if relSlash == "" {
			return nil
		}
		if ignoreGlobs.matchNormalized(relSlash) {
			return nil
		}
		if includeGlob.matchNormalized(relSlash) {
			if allow != nil && !allow(relSlash) {
				return nil
			}
			abs := p
			if d.Type()&fs.ModeSymlink != 0 {
				resolvedAbs, _, err := s.resolvePath(relSlash)
				if err != nil {
					return nil
				}
				info, err := os.Stat(resolvedAbs)
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				abs = resolvedAbs
			} else if !d.Type().IsRegular() {
				return nil
			}
			if len(out) >= maxFiles {
				truncated = true
				return filepath.SkipAll
			}
			out = append(out, walkedFile{rel: relSlash, abs: abs, verified: true})
		}
		return nil
	})
	return out, truncated, err
}

func (s *sandbox) walkFiles(pattern string, maxFiles int, ignore []string) ([]string, bool, error) {
	entries, truncated, err := s.walkEntries(pattern, maxFiles, ignore)
	if len(entries) == 0 {
		return nil, truncated, err
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.rel
	}
	return out, truncated, err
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

func limitOutputLines(text string, maxLines int) string {
	if maxLines <= 0 || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... [truncated: showed %d/%d lines]", maxLines, len(lines))
}

func filterShellOutput(raw string, grepRe *regexp.Regexp, head, tail int) (string, int) {
	if grepRe == nil && head <= 0 && tail <= 0 {
		return raw, 0
	}
	trimmed := strings.TrimRight(raw, "\n")
	if trimmed == "" {
		return "", 0
	}
	lines := strings.Split(trimmed, "\n")
	if grepRe != nil {
		filtered := make([]string, 0, len(lines))
		for _, l := range lines {
			if grepRe.MatchString(l) {
				filtered = append(filtered, l)
			}
		}
		lines = filtered
	}
	matchedCount := len(lines)
	if len(lines) == 0 {
		return "", 0
	}
	if head > 0 && tail > 0 {
		if len(lines) > head+tail {
			omitted := len(lines) - head - tail
			combined := make([]string, 0, head+tail+1)
			combined = append(combined, lines[:head]...)
			combined = append(combined, fmt.Sprintf("... [%d lines omitted] ...", omitted))
			combined = append(combined, lines[len(lines)-tail:]...)
			lines = combined
		}
	} else if head > 0 && len(lines) > head {
		omitted := len(lines) - head
		lines = append(lines[:head:head], fmt.Sprintf("... [%d more lines omitted] ...", omitted))
	} else if tail > 0 && len(lines) > tail {
		omitted := len(lines) - tail
		combined := make([]string, 0, tail+1)
		combined = append(combined, fmt.Sprintf("... [%d earlier lines omitted] ...", omitted))
		combined = append(combined, lines[len(lines)-tail:]...)
		lines = combined
	}
	out := strings.Join(lines, "\n")
	if strings.HasSuffix(raw, "\n") {
		out += "\n"
	}
	return out, matchedCount
}

type shellRunOpts struct {
	stdin         string
	head          int
	tail          int
	detachAfterMs int
	grepRe        *regexp.Regexp
	autoPrint     bool
}

func parseShellRunOpts(vm *goja.Runtime, optsVal goja.Value, label string, allowDetach, strictObject bool) shellRunOpts {
	var opts shellRunOpts
	if optsVal == nil || goja.IsUndefined(optsVal) || goja.IsNull(optsVal) {
		return opts
	}
	obj, ok := optsVal.(*goja.Object)
	if !ok || obj.ClassName() == "RegExp" {
		if strictObject {
			panic(vm.NewTypeError(fmt.Sprintf("%s(command, opts?): second argument must be an options object", label)))
		}
		return opts
	}
	if sv := obj.Get("stdin"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
		opts.stdin = sv.String()
	}
	if hv := obj.Get("head"); hv != nil && !goja.IsUndefined(hv) && !goja.IsNull(hv) {
		if n := int(hv.ToInteger()); n > 0 {
			opts.head = n
		}
	}
	if tv := obj.Get("tail"); tv != nil && !goja.IsUndefined(tv) && !goja.IsNull(tv) {
		if n := int(tv.ToInteger()); n > 0 {
			opts.tail = n
		}
	}
	if allowDetach {
		if dv := obj.Get("detachAfterMs"); dv != nil && !goja.IsUndefined(dv) && !goja.IsNull(dv) {
			if n := int(dv.ToInteger()); n > 0 {
				opts.detachAfterMs = n
			}
		}
	}
	if gv := obj.Get("grep"); gv != nil && !goja.IsUndefined(gv) && !goja.IsNull(gv) {
		_, opts.grepRe = parseRegexArg(vm, gv, label+" grep")
	}
	if pv := obj.Get("print"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
		opts.autoPrint = pv.ToBoolean()
	}
	return opts
}

func filterShellStreams(stdout, stderr string, code int, opts shellRunOpts, preserveStderrOnError bool) (string, string) {
	if opts.grepRe == nil && opts.head <= 0 && opts.tail <= 0 {
		return stdout, stderr
	}
	stdout, _ = filterShellOutput(stdout, opts.grepRe, opts.head, opts.tail)
	if stderr != "" {
		filtErr, matchedErr := filterShellOutput(stderr, opts.grepRe, opts.head, opts.tail)
		if preserveStderrOnError && opts.grepRe != nil && code != 0 && matchedErr == 0 {
			// Preserve bounded stderr on non-zero exit so errors aren't hidden by a stdout grep filter.
			errTail := opts.tail
			errHead := opts.head
			if errHead == 0 && errTail == 0 {
				errTail = 30
			}
			stderr, _ = filterShellOutput(stderr, nil, errHead, errTail)
		} else {
			stderr = filtErr
		}
	}
	return stdout, stderr
}

type shellCheckOpts struct {
	filterRe      *regexp.Regexp
	maxMatches    int
	tailLines     int
	contextLines  int
	stdin         string
	detachAfterMs int
}

func parseShellCheckOpts(vm *goja.Runtime, optsVal goja.Value, label string, allowDetach bool) shellCheckOpts {
	opts := shellCheckOpts{
		filterRe:     defaultCheckFailRe,
		maxMatches:   50,
		tailLines:    15,
		contextLines: 3,
	}
	if optsVal == nil || goja.IsUndefined(optsVal) || goja.IsNull(optsVal) {
		return opts
	}
	if obj, ok := optsVal.(*goja.Object); ok && obj.ClassName() != "RegExp" {
		if fv := obj.Get("filter"); fv != nil && !goja.IsUndefined(fv) && !goja.IsNull(fv) {
			_, opts.filterRe = parseRegexArg(vm, fv, label+" filter")
		}
		if mv := obj.Get("maxMatches"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
			if n := int(mv.ToInteger()); n > 0 {
				opts.maxMatches = n
			}
		}
		if tv := obj.Get("tailLines"); tv != nil && !goja.IsUndefined(tv) && !goja.IsNull(tv) {
			if n := int(tv.ToInteger()); n >= 0 {
				opts.tailLines = n
			}
		}
		if cv := obj.Get("contextLines"); cv != nil && !goja.IsUndefined(cv) && !goja.IsNull(cv) {
			if n := int(cv.ToInteger()); n >= 0 {
				opts.contextLines = n
			}
		}
		if sv := obj.Get("stdin"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
			opts.stdin = sv.String()
		}
		if allowDetach {
			if dv := obj.Get("detachAfterMs"); dv != nil && !goja.IsUndefined(dv) && !goja.IsNull(dv) {
				if n := int(dv.ToInteger()); n > 0 {
					opts.detachAfterMs = n
				}
			}
		}
	} else {
		_, opts.filterRe = parseRegexArg(vm, optsVal, label+" filter")
	}
	return opts
}

func (s *sandbox) runShellCommand(cmdStr, stdinStr string) (code int, stdout string, stderr string, timedOut bool, err error) {
	s.shellExecuted = true
	if err := s.commitStaged(); err != nil {
		return -1, "", "", false, err
	}
	s.invalidateCommittedData()
	code, stdout, stderr, timedOut = runShellCmdRaw(s.ctx, s.root, cmdStr, stdinStr)
	s.invalidateGlobalGitValidationCache()
	return code, stdout, stderr, timedOut, nil
}

func (s *sandbox) execShellWithDetach(cmdStr, stdinStr string, detachAfterMs int) (detached bool, job *bgJob, code int, stdout string, stderr string, timedOut bool, err error) {
	s.shellExecuted = true
	if detachAfterMs > 0 {
		if err := s.commitStaged(); err != nil {
			return false, nil, -1, "", "", false, err
		}
		s.invalidateCommittedData()
		detached, job, code, stdout, stderr, timedOut, err = globalJobs.RunWithDetach(s.ctx, s.root, cmdStr, stdinStr, detachAfterMs)
		if detached {
			s.disableCommittedData()
		} else {
			s.invalidateGlobalGitValidationCache()
		}
		return detached, job, code, stdout, stderr, timedOut, err
	}
	code, stdout, stderr, timedOut, err = s.runShellCommand(cmdStr, stdinStr)
	return false, nil, code, stdout, stderr, timedOut, err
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

const (
	readRangeBufSize      = 32 * 1024
	maxStatLineCountBytes = 2 * 1024 * 1024
)

var (
	statNewlineByte = []byte{'\n'}
	statLineBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, readRangeBufSize)
			return &b
		},
	}
)

// countFileLinesForStat streams a regular file in 32 KiB chunks using a pooled
// buffer, aborts early if a NUL byte appears in the first 8 KiB (binary sniff),
// honors context cancellation, and charges bytes against the isolated stat scan
// budget on execLedger rather than the shared 64 MiB fileReadBytes quota.
func (s *sandbox) countFileLinesForStat(abs string, maxBytes int64) (int, bool) {
	if s.ctx != nil && s.ctx.Err() != nil {
		return 0, false
	}
	remaining := s.ledger.remainingStatScanBytes()
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if info.Size() > maxBytes || info.Size() > remaining {
		return 0, false
	}
	return s.countReaderLinesForStat(f, maxBytes)
}

func (s *sandbox) countReaderLinesForStat(r io.Reader, maxBytes int64) (int, bool) {
	bufPtr := statLineBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer statLineBufPool.Put(bufPtr)

	var totalRead int64
	lines := 1
	for {
		if s.ctx != nil && s.ctx.Err() != nil {
			return 0, false
		}
		budgetRem := s.ledger.remainingStatScanBytes()
		fileRem := (maxBytes + 1) - totalRead
		if fileRem <= 0 {
			return 0, false
		}
		want := len(buf)
		if totalRead < scanStreamSniffBytes {
			if sniffRem := int(scanStreamSniffBytes - totalRead); sniffRem < want {
				want = sniffRem
			}
		}
		if int64(want) > fileRem {
			want = int(fileRem)
		}
		if int64(want) > budgetRem+1 {
			want = int(budgetRem + 1)
		}
		if want <= 0 {
			return 0, false
		}

		n, readErr := r.Read(buf[:want])
		if n > 0 {
			if err := s.ledger.recordStatScanBytes(int64(n)); err != nil {
				return 0, false
			}
			chunk := buf[:n]
			if totalRead < scanStreamSniffBytes && bytes.IndexByte(chunk, 0) != -1 {
				return 0, false
			}
			totalRead += int64(n)
			if totalRead > maxBytes {
				return 0, false
			}
			lines += bytes.Count(chunk, statNewlineByte)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return lines, true
			}
			return 0, false
		}
	}
}

type quotaContextReader struct {
	r      io.Reader
	ctx    context.Context
	ledger *execLedger
}

func (q *quotaContextReader) Read(p []byte) (int, error) {
	if q.ctx != nil {
		if err := q.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := q.r.Read(p)
	if n > 0 && q.ledger != nil {
		if qErr := q.ledger.recordReadBytes(int64(n)); qErr != nil {
			return 0, qErr
		}
	}
	return n, err
}

// extractLineRangeFromBytes slices 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// directly from data, splitting strictly on '\n' to match strings.Split(string(data), "\n").
func extractLineRangeFromBytes(data []byte, ctx context.Context, startLine, endLine int, hasEnd bool) ([]string, error) {
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	var lines []string
	if hasEnd {
		lines = make([]string, 0, min(endLine-startLine+1, 256))
	}
	pos := 0
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			if lineNum >= startLine {
				lines = append(lines, string(data[pos:]))
			}
			return lines, nil
		}
		if lineNum >= startLine {
			lines = append(lines, string(data[pos:pos+idx]))
		}
		if hasEnd && lineNum == endLine {
			return lines, nil
		}
		pos += idx + 1
		lineNum++
	}
}

// streamLineRange reads 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// from r using bufio.Reader.ReadSlice('\n'), charging ledger incrementally per disk read and
// preserving exact strings.Split(text, "\n") semantics including CRLF and trailing newlines.
func streamLineRange(r io.Reader, ctx context.Context, ledger *execLedger, startLine, endLine int, hasEnd bool) ([]string, error) {
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	qr := &quotaContextReader{r: r, ctx: ctx, ledger: ledger}
	br := bufio.NewReaderSize(qr, readRangeBufSize)

	var lines []string
	if hasEnd && endLine >= startLine {
		lines = make([]string, 0, min(endLine-startLine+1, 256))
	}

	var lineBuf []byte
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		collecting := lineNum >= startLine
		lineBuf = lineBuf[:0]
		multiChunk := false

		for {
			frag, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				if collecting {
					lineBuf = append(lineBuf, frag...)
					multiChunk = true
				}
				continue
			}
			if err != nil && err != io.EOF {
				return nil, err
			}

			if err == nil && len(frag) > 0 && frag[len(frag)-1] == '\n' {
				frag = frag[:len(frag)-1]
			}

			if collecting {
				if multiChunk {
					lineBuf = append(lineBuf, frag...)
					lines = append(lines, string(lineBuf))
				} else {
					lines = append(lines, string(frag))
				}
			}

			if err == io.EOF {
				return lines, nil
			}
			if hasEnd && lineNum == endLine {
				return lines, nil
			}
			lineNum++
			break
		}
	}
}

func (s *sandbox) readFileLineRange(abs string, startLine, endLine int, hasEnd bool) ([]string, error) {
	if data, ok := s.staged[abs]; ok {
		return extractLineRangeFromBytes(data, s.ctx, startLine, endLine, hasEnd)
	}
	f, _, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	return streamLineRange(f, s.ctx, s.ledger, startLine, endLine, hasEnd)
}

func readFileRange(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall, sig string, numbered bool) goja.Value {
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires path"))
	}
	abs, _, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if !numbered && (len(call.Arguments) == 1 || (goja.IsUndefined(call.Arguments[1]) && (len(call.Arguments) < 3 || goja.IsUndefined(call.Arguments[2])))) {
		data, err := sb.readFileBytes(abs)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(string(data))
	}
	startLine := 1
	if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) {
		startLine = int(call.Arguments[1].ToInteger())
	}
	hasEnd := len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2])
	endLine := 0
	if hasEnd {
		endLine = int(call.Arguments[2].ToInteger())
	}
	if startLine < 1 {
		startLine = 1
	}
	lines, err := sb.readFileLineRange(abs, startLine, endLine, hasEnd)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if len(lines) == 0 {
		return vm.ToValue("")
	}
	if numbered {
		return vm.ToValue(formatNumberedLines(lines, startLine))
	}
	return vm.ToValue(strings.Join(lines, "\n"))
}

func isIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$'
}

func findLiteralMatchesBytes(data, target []byte, wholeWord bool) [][2]int {
	if len(target) == 0 {
		return nil
	}
	var spans [][2]int
	pos := 0
	for pos <= len(data)-len(target) {
		idx := bytes.Index(data[pos:], target)
		if idx < 0 {
			break
		}
		start := pos + idx
		end := start + len(target)
		if wholeWord {
			if start > 0 {
				prevR, _ := utf8.DecodeLastRune(data[:start])
				if isIdentRune(prevR) {
					pos = start + 1
					continue
				}
			}
			if end < len(data) {
				nextR, _ := utf8.DecodeRune(data[end:])
				if isIdentRune(nextR) {
					pos = start + 1
					continue
				}
			}
		}
		spans = append(spans, [2]int{start, end})
		pos = end
	}
	return spans
}

func applySpanReplacementsBytes(data []byte, spans [][2]int, replacement []byte) []byte {
	outLen := len(data)
	for _, sp := range spans {
		outLen += len(replacement) - (sp[1] - sp[0])
	}
	out := make([]byte, 0, outLen)
	last := 0
	for _, sp := range spans {
		out = append(out, data[last:sp[0]]...)
		out = append(out, replacement...)
		last = sp[1]
	}
	out = append(out, data[last:]...)
	return out
}

// lazyEditResult backs the JS object returned by fs.edit and fs.editLines so that
// scripts ignoring res.diff pay zero diff-formatting cost while reading res.diff
// computes and memoizes the exact diff on demand.
type lazyEditResult struct {
	vm           *goja.Runtime
	sb           *sandbox
	abs          string
	rel          string
	oldBytes     []byte
	newBytes     []byte
	occurrences  int
	editsApplied int
	startLine    int
	endLine      int
	isMulti      bool
	isLines      bool
	dryRun       bool
	hasDiff      bool
	diffComputed bool
	cachedDiff   string
	extra        map[string]goja.Value
	deleted      map[string]bool
}

func (r *lazyEditResult) diffString() string {
	if !r.diffComputed {
		r.cachedDiff = r.sb.formatDiffForEditBytes(r.abs, r.rel, r.oldBytes, r.newBytes)
		r.diffComputed = true
	}
	return r.cachedDiff
}

func (r *lazyEditResult) toMap() map[string]any {
	out := make(map[string]any, 8+len(r.extra))
	if r.deleted == nil || !r.deleted["ok"] {
		out["ok"] = true
	}
	if r.deleted == nil || !r.deleted["changed"] {
		out["changed"] = true
	}
	if r.deleted == nil || !r.deleted["file"] {
		out["file"] = r.rel
	}
	if r.deleted == nil || !r.deleted["dryRun"] {
		out["dryRun"] = r.dryRun
	}
	if r.isLines {
		if r.deleted == nil || !r.deleted["startLine"] {
			out["startLine"] = int64(r.startLine)
		}
		if r.deleted == nil || !r.deleted["endLine"] {
			out["endLine"] = int64(r.endLine)
		}
	} else {
		if r.deleted == nil || !r.deleted["occurrences"] {
			out["occurrences"] = int64(r.occurrences)
		}
		if r.isMulti && (r.deleted == nil || !r.deleted["editsApplied"]) {
			out["editsApplied"] = int64(r.editsApplied)
		}
	}
	if r.hasDiff && (r.deleted == nil || !r.deleted["diff"]) {
		if d := r.diffString(); d != "" {
			out["diff"] = d
		}
	}
	for k, v := range r.extra {
		if v == nil || goja.IsUndefined(v) {
			out[k] = nil
		} else {
			out[k] = normalizeExportedResult(v.Export(), 0)
		}
	}
	return out
}

func normalizeExportedResult(v any, depth int) any {
	if depth > 16 || v == nil {
		return v
	}
	switch x := v.(type) {
	case *lazyEditResult:
		return x.toMap()
	case map[string]any:
		for k, val := range x {
			if norm := normalizeExportedResult(val, depth+1); norm != nil {
				x[k] = norm
			}
		}
		return x
	case []any:
		for i, val := range x {
			if norm := normalizeExportedResult(val, depth+1); norm != nil {
				x[i] = norm
			}
		}
		return x
	default:
		return v
	}
}

func (r *lazyEditResult) hasStandardKey(key string) bool {
	switch key {
	case "ok", "changed", "file", "dryRun":
		return true
	case "occurrences":
		return !r.isLines
	case "editsApplied":
		return !r.isLines && r.isMulti
	case "startLine", "endLine":
		return r.isLines
	case "diff":
		return r.hasDiff
	default:
		return false
	}
}

func (r *lazyEditResult) Get(key string) goja.Value {
	if r.deleted != nil && r.deleted[key] {
		return nil
	}
	if r.extra != nil {
		if v, ok := r.extra[key]; ok {
			return v
		}
	}
	switch key {
	case "ok", "changed":
		return r.vm.ToValue(true)
	case "file":
		return r.vm.ToValue(r.rel)
	case "dryRun":
		return r.vm.ToValue(r.dryRun)
	case "occurrences":
		if !r.isLines {
			return r.vm.ToValue(r.occurrences)
		}
	case "editsApplied":
		if !r.isLines && r.isMulti {
			return r.vm.ToValue(r.editsApplied)
		}
	case "startLine":
		if r.isLines {
			return r.vm.ToValue(r.startLine)
		}
	case "endLine":
		if r.isLines {
			return r.vm.ToValue(r.endLine)
		}
	case "diff":
		if !r.hasDiff {
			return nil
		}
		if d := r.diffString(); d != "" {
			return r.vm.ToValue(d)
		}
		return goja.Undefined()
	}
	return nil
}

func (r *lazyEditResult) Set(key string, val goja.Value) bool {
	if r.deleted != nil {
		delete(r.deleted, key)
	}
	if r.extra == nil {
		r.extra = make(map[string]goja.Value)
	}
	r.extra[key] = val
	return true
}

func (r *lazyEditResult) Has(key string) bool {
	if r.deleted != nil && r.deleted[key] {
		return false
	}
	if r.hasStandardKey(key) {
		return true
	}
	if r.extra != nil {
		_, ok := r.extra[key]
		return ok
	}
	return false
}

func (r *lazyEditResult) Delete(key string) bool {
	if r.extra != nil {
		delete(r.extra, key)
	}
	if r.deleted == nil {
		r.deleted = make(map[string]bool)
	}
	r.deleted[key] = true
	return true
}

func (r *lazyEditResult) Keys() []string {
	keys := make([]string, 0, 8+len(r.extra))
	addIfPresent := func(k string) {
		if r.deleted == nil || !r.deleted[k] {
			keys = append(keys, k)
		}
	}
	addIfPresent("ok")
	addIfPresent("changed")
	if r.isLines {
		addIfPresent("file")
		addIfPresent("startLine")
		addIfPresent("endLine")
		addIfPresent("dryRun")
	} else {
		addIfPresent("occurrences")
		addIfPresent("file")
		addIfPresent("dryRun")
		if r.isMulti {
			addIfPresent("editsApplied")
		}
	}
	if r.hasDiff {
		addIfPresent("diff")
	}
	for k := range r.extra {
		if !r.hasStandardKey(k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func serveCachedOutput(req ExecRequest, maxOut int, start time.Time) ExecResult {
	full, ok := globalOutputCache.get(strings.TrimSpace(req.OutputId))
	if !ok {
		return ExecResult{
			Error:      fmt.Sprintf("outputId %q not found or expired (cache holds last %d truncated outputs)", req.OutputId, maxCachedOutputs),
			DurationMs: time.Since(start).Milliseconds(),
			maxOut:     maxOut,
		}
	}
	offset := min(max(req.OutputOffset, 0), len(full))
	for offset < len(full) && !utf8.RuneStart(full[offset]) {
		offset++
	}
	rest := full[offset:]
	if len(rest) <= maxOut {
		return ExecResult{
			Stdout:       rest,
			Truncated:    false,
			TotalBytes:   len(full),
			ShownBytes:   len(rest),
			OutputId:     req.OutputId,
			OutputOffset: offset,
			DurationMs:   time.Since(start).Milliseconds(),
			maxOut:       maxOut,
		}
	}
	chunk := snapHeadPrefix(rest, maxOut)
	return ExecResult{
		Stdout:       chunk,
		Truncated:    true,
		TotalBytes:   len(full),
		ShownBytes:   len(chunk),
		OutputId:     req.OutputId,
		OutputOffset: offset,
		NextOffset:   offset + len(chunk),
		DurationMs:   time.Since(start).Milliseconds(),
		maxOut:       maxOut,
	}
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

func runCodeExec(req ExecRequest) ExecResult {
	start := time.Now()
	maxOut := req.MaxOutByte
	if maxOut <= 0 {
		maxOut = defaultMaxOutByte
	}
	if maxOut > maxOutByteLimit {
		maxOut = maxOutByteLimit
	}

	// Fast-path continuation read from in-memory output cache without re-executing a script.
	if strings.TrimSpace(req.OutputId) != "" {
		return serveCachedOutput(req, maxOut, start)
	}

	if req.ReadOnly && len(req.Files) > 0 {
		return ExecResult{Error: "files parameter is disabled in read-only mode (code_read)", DurationMs: 0, maxOut: maxOut}
	}

	hasCode := strings.TrimSpace(req.Code) != ""
	if !hasCode && len(req.Files) == 0 {
		if req.ReadOnly {
			return ExecResult{Error: "code is required (or pass outputId to read a cached chunk)", DurationMs: 0, maxOut: maxOut}
		}
		return ExecResult{Error: "code or files is required (or pass outputId to read a cached chunk)", DurationMs: 0, maxOut: maxOut}
	}

	var sess *vmSession
	sessionID := strings.TrimSpace(req.SessionId)
	if sessionID != "" {
		sess = globalSessionPool.acquire(sessionID, req.ReadOnly, req.ResetSession)
		sess.mu.Lock()
		defer sess.mu.Unlock()
	}

	configuredRoot, err := resolveActiveConfiguredRoot(req)
	if err != nil {
		return ExecResult{Error: fmt.Sprintf("invalid configured workspace root: %v", err), maxOut: maxOut}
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
		return ExecResult{Error: fmt.Sprintf("invalid cwd: %v", err), maxOut: maxOut}
	}
	if configuredRoot != "" && !safepath.IsWithinRoot(configuredRoot, absRoot) {
		return ExecResult{Error: fmt.Sprintf("cwd %q escapes configured workspace root %q", root, configuredRoot), maxOut: maxOut}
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

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	var vm *goja.Runtime
	var scratch *scratchConsole
	var holder *sandboxHolder
	if sess != nil {
		if configuredRoot == "" || safepath.IsWithinRoot(configuredRoot, absRoot) {
			sess.cwd = absRoot
		}
		sess.lastUsed = time.Now()
		sess.evalCount++
		vm = sess.vm
		vm.ClearInterrupt()
		scratch = sess.scratch
		if sess.holder == nil {
			sess.holder = &sandboxHolder{}
		}
		holder = sess.holder
	} else {
		vm = newConfiguredVM()
		scratch = newScratchConsole(defaultScratchMaxLines)
		holder = &sandboxHolder{}
	}

	var pinnedRoot *safepath.Root
	if !req.ReadOnly {
		pinnedRoot, err = safepath.OpenRoot(absRoot)
		if err != nil {
			return ExecResult{Error: fmt.Sprintf("invalid cwd: %v", err), maxOut: maxOut}
		}
		defer func() { _ = pinnedRoot.Close() }()
	}

	sb := &sandbox{
		root:            absRoot,
		realRoot:        absRoot,
		pinnedRoot:      pinnedRoot,
		configuredRoot:  configuredRoot,
		dryRun:          req.DryRun,
		readOnly:        req.ReadOnly,
		atomic:          atomic,
		diffMode:        normalizeDiffMode(req.DiffMode, req.DryRun),
		allowShell:      allowShell,
		timeout:         time.Duration(timeoutMs) * time.Millisecond,
		out:             &boundedBuffer{limit: maxOut},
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
	defer sb.cleanupTmpDir()
	defer sb.closeZipCache()
	defer func() {
		if sb.allowShell && (sb.shellExecuted || globalJobs.HasRunningJobs()) {
			sb.invalidateGlobalWorkspaceCommonDirCache()
			sb.invalidateGlobalGitValidationCache()
		}
	}()

	timer := time.AfterFunc(sb.timeout, func() {
		vm.Interrupt(fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", timeoutMs, maxTimeoutMs))
	})
	defer timer.Stop()

	holder.set(sb)
	defer holder.set(nil)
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

	var (
		prog       *goja.Program
		lineOffset int
		compileErr error
	)
	if hasCode {
		prog, lineOffset, compileErr = compileScript(req.Code)
		if compileErr != nil {
			return ExecResult{
				DryRun:      sb.dryRun,
				SessionId:   sessionID,
				DurationMs:  time.Since(start).Milliseconds(),
				Error:       formatGojaSyntaxError(req.Code, compileErr, lineOffset, sb.readOnly),
				maxOut:      maxOut,
				resolvedCwd: absRoot,
			}
		}
	}

	// Stage optional top-level files map through the exact same workspace-jailed atomic/dryRun pipeline as fs.write.
	if len(req.Files) > 0 {
		filePaths := make([]string, 0, len(req.Files))
		for p := range req.Files {
			filePaths = append(filePaths, p)
		}
		slices.Sort(filePaths)
		for _, relPath := range filePaths {
			if valErr := validateFilesMapPath(relPath); valErr != nil {
				return ExecResult{
					DryRun:      sb.dryRun,
					SessionId:   sessionID,
					DurationMs:  time.Since(start).Milliseconds(),
					Error:       fmt.Sprintf("files[%q]: %v", relPath, valErr),
					maxOut:      maxOut,
					resolvedCwd: absRoot,
				}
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
					SessionId:            sessionID,
					DurationMs:           time.Since(start).Milliseconds(),
					Error:                fmt.Sprintf("files[%q]: %v", relPath, stageErr),
					maxOut:               maxOut,
					resolvedCwd:          absRoot,
				}
				if len(sb.committedOnDisk) > 0 {
					edited, diffs := sb.computeNetDiffs(true)
					res.EditedFiles = edited
					res.Diffs = diffs
					res.SyntaxWarnings = sb.syntaxWarnings
				}
				return res
			}
			sb.ledger.recordStep(fmt.Sprintf("files[%q]", rel))
		}
	}

	var (
		val    goja.Value
		runErr error
	)
	if prog != nil {
		val, runErr = vm.RunProgram(prog)
	}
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

	if runErr != nil {
		rolledBack := sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0
		completedBeforeError := sb.ledger.snapshotSteps()
		errText := runErr.Error()
		if strings.Contains(errText, "SyntaxError") {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid async/await, import/export, and check backtick/template escaping]"
		}
		res := ExecResult{
			Stdout:               stdout,
			Truncated:            truncated,
			TotalBytes:           totalBytes,
			ShownBytes:           shownBytes,
			OutputId:             outputId,
			NextOffset:           nextOffset,
			DryRun:               sb.dryRun,
			RolledBack:           rolledBack,
			FailedChecks:         failedChecks,
			CompletedBeforeError: completedBeforeError,
			RunningJobs:          runningJobs,
			SessionId:            sessionID,
			DurationMs:           time.Since(start).Milliseconds(),
			Error:                errText,
			maxOut:               maxOut,
			resolvedCwd:          absRoot,
		}
		if len(sb.committedOnDisk) > 0 {
			edited, diffs := sb.computeNetDiffs(true)
			res.EditedFiles = edited
			res.Diffs = diffs
			res.SyntaxWarnings = sb.syntaxWarnings
		}
		return res
	}

	if commitErr := sb.commitStaged(); commitErr != nil {
		return ExecResult{
			Stdout:               stdout,
			Truncated:            truncated,
			TotalBytes:           totalBytes,
			ShownBytes:           shownBytes,
			OutputId:             outputId,
			NextOffset:           nextOffset,
			DryRun:               sb.dryRun,
			FailedChecks:         failedChecks,
			CompletedBeforeError: sb.ledger.snapshotSteps(),
			RunningJobs:          runningJobs,
			SessionId:            sessionID,
			DurationMs:           time.Since(start).Milliseconds(),
			Error:                "atomic commit failed: " + commitErr.Error(),
			maxOut:               maxOut,
			resolvedCwd:          absRoot,
		}
	}

	edited, diffs := sb.computeNetDiffs(false)
	res := ExecResult{
		Stdout:         stdout,
		Truncated:      truncated,
		TotalBytes:     totalBytes,
		ShownBytes:     shownBytes,
		OutputId:       outputId,
		NextOffset:     nextOffset,
		DryRun:         sb.dryRun,
		EditedFiles:    edited,
		Diffs:          diffs,
		SyntaxWarnings: sb.syntaxWarnings,
		FailedChecks:   failedChecks,
		RunningJobs:    runningJobs,
		SessionId:      sessionID,
		DurationMs:     time.Since(start).Milliseconds(),
		maxOut:         maxOut,
		resolvedCwd:    absRoot,
	}
	if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
		res.Result = normalizeExportedResult(val.Export(), 0)
	}
	return res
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
