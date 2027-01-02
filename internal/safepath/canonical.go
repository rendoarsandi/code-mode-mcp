package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	maxSymlinkHops = 40

	// DefaultMaxDirCacheEntries bounds per-sandbox canonical directory caches
	// to prevent unbounded memory growth in large repositories.
	DefaultMaxDirCacheEntries = 4096
)

type pathKind uint8

const (
	pathKindMissing pathKind = iota
	pathKindDir
	pathKindSymlink
	pathKindOther
)

// ErrPathEscapesRoot is returned by root-bounded canonical path resolution
// when the target path or any intermediate/leaf symlink hop leaves realRoot.
var ErrPathEscapesRoot = errors.New("path escapes workspace root")

// CanonicalDirCache is a concurrency-safe, zero-value-usable cache mapping
// cleaned absolute directory paths to their verified canonical directory paths
// inside a workspace root. Only verified existing directories inside the
// workspace root are stored; negative lookups, non-existent suffix paths, and
// paths outside the workspace root are never cached.
type CanonicalDirCache struct {
	mu         sync.RWMutex
	entries    map[string]string
	order      []string
	orderHead  int
	canonToLog map[string]map[string]struct{}
	childDirs  map[string]map[string]struct{}
	subtreeRef map[string]int
	seededRoot string
	disabled   bool
	maxSize    int
}

func (c *CanonicalDirCache) addPathIndexLocked(p string) {
	cur := p
	for {
		c.subtreeRef[cur]++
		parent, _, ok := splitCleanAbs(cur)
		if !ok {
			parent = filepath.Dir(cur)
			if parent == cur {
				break
			}
		}
		if c.subtreeRef[cur] == 1 {
			children := c.childDirs[parent]
			if children == nil {
				children = make(map[string]struct{}, 2)
				c.childDirs[parent] = children
			}
			children[cur] = struct{}{}
		}
		cur = parent
	}
}

func (c *CanonicalDirCache) removePathIndexLocked(p string) {
	cur := p
	for {
		ref := c.subtreeRef[cur] - 1
		if ref <= 0 {
			delete(c.subtreeRef, cur)
			parent, _, ok := splitCleanAbs(cur)
			if !ok {
				parent = filepath.Dir(cur)
				if parent == cur {
					break
				}
			}
			if children := c.childDirs[parent]; children != nil {
				delete(children, cur)
				if len(children) == 0 {
					delete(c.childDirs, parent)
				}
			}
			cur = parent
		} else {
			c.subtreeRef[cur] = ref
			parent, _, ok := splitCleanAbs(cur)
			if !ok {
				parent = filepath.Dir(cur)
				if parent == cur {
					break
				}
			}
			cur = parent
		}
	}
}

func (c *CanonicalDirCache) deleteEntryLocked(k string) {
	v, ok := c.entries[k]
	if !ok {
		return
	}
	delete(c.entries, k)
	if logs := c.canonToLog[v]; logs != nil {
		delete(logs, k)
		if len(logs) == 0 {
			delete(c.canonToLog, v)
		}
	}
	c.removePathIndexLocked(k)
	if v != k {
		c.removePathIndexLocked(v)
	}
}

func (c *CanonicalDirCache) evictOneLocked(limit int) {
	for c.orderHead < len(c.order) {
		oldest := c.order[c.orderHead]
		c.order[c.orderHead] = ""
		c.orderHead++
		if _, exists := c.entries[oldest]; exists {
			c.deleteEntryLocked(oldest)
			break
		}
	}
	if c.orderHead >= limit && c.orderHead > 0 {
		remaining := copy(c.order, c.order[c.orderHead:])
		clear(c.order[remaining:])
		c.order = c.order[:remaining]
		c.orderHead = 0
	}
	// Fallback if order ring was exhausted out-of-band.
	if len(c.entries) >= limit {
		for k := range c.entries {
			c.deleteEntryLocked(k)
			break
		}
	}
}

// SeedRoot records an already-verified canonical workspace root directory
// without allocating the backing map. If the cache is nil, disabled, or
// canonicalRoot is empty or not an absolute path, SeedRoot is a no-op.
func (c *CanonicalDirCache) SeedRoot(canonicalRoot string) {
	if c == nil || canonicalRoot == "" {
		return
	}
	clean := canonicalRoot
	if !IsCleanAbsPath(clean) {
		clean = filepath.Clean(canonicalRoot)
		if !filepath.IsAbs(clean) {
			return
		}
	}
	c.mu.Lock()
	if !c.disabled {
		c.seededRoot = clean
	}
	c.mu.Unlock()
}

// SeededRoot returns the currently seeded canonical workspace root, or "" if
// none is seeded or the cache is disabled.
func (c *CanonicalDirCache) SeededRoot() string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	root := ""
	if !c.disabled {
		root = c.seededRoot
	}
	c.mu.RUnlock()
	return root
}

// Clear removes all cached directory entries and the seeded root without
// changing disabled state.
func (c *CanonicalDirCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.order = nil
	c.orderHead = 0
	clear(c.canonToLog)
	clear(c.childDirs)
	clear(c.subtreeRef)
	c.seededRoot = ""
	c.mu.Unlock()
}

// Disable permanently disables caching for this cache instance and clears any
// existing entries and the seeded root.
func (c *CanonicalDirCache) Disable() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.disabled = true
	c.entries = nil
	c.order = nil
	c.orderHead = 0
	c.canonToLog = nil
	c.childDirs = nil
	c.subtreeRef = nil
	c.seededRoot = ""
	c.mu.Unlock()
}

// IsDisabled reports whether caching has been disabled.
func (c *CanonicalDirCache) IsDisabled() bool {
	if c == nil {
		return true
	}
	c.mu.RLock()
	disabled := c.disabled
	c.mu.RUnlock()
	return disabled
}

// Len returns the number of cached directory entries.
func (c *CanonicalDirCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}

// Invalidate removes any cached entry whose logical key or canonical value is
// equal to or contained within path, and clears the seeded root if it is equal
// to or contained within path.
func (c *CanonicalDirCache) Invalidate(path string) {
	if c == nil || path == "" {
		return
	}
	clean := filepath.Clean(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seededRoot != "" && (c.seededRoot == clean || IsWithinRoot(clean, c.seededRoot)) {
		c.seededRoot = ""
	}
	if len(c.entries) == 0 {
		return
	}
	_, hasLog := c.entries[clean]
	_, hasCanon := c.canonToLog[clean]
	_, hasChildren := c.childDirs[clean]
	if !hasLog && !hasCanon && !hasChildren {
		return
	}
	stack := []string{clean}
	var toDelete []string
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := c.entries[cur]; ok {
			toDelete = append(toDelete, cur)
		}
		if logs := c.canonToLog[cur]; logs != nil {
			for lk := range logs {
				toDelete = append(toDelete, lk)
			}
		}
		if children := c.childDirs[cur]; children != nil {
			for ch := range children {
				stack = append(stack, ch)
			}
		}
	}
	for _, k := range toDelete {
		c.deleteEntryLocked(k)
	}
}

type dirCacheEntry struct {
	logical   string
	canonical string
}

func (c *CanonicalDirCache) lookupDeepestAncestor(dir string) (string, string, []string, bool) {
	if c == nil {
		return "", "", nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.disabled || (len(c.entries) == 0 && c.seededRoot == "") {
		return "", "", nil, false
	}
	if c.seededRoot != "" && dir == c.seededRoot {
		return c.seededRoot, c.seededRoot, nil, true
	}
	if len(c.entries) == 0 {
		if rel, ok := relWithinCleanRoot(c.seededRoot, dir); ok {
			if rel == "." {
				return c.seededRoot, c.seededRoot, nil, true
			}
			return c.seededRoot, c.seededRoot, strings.Split(rel, string(filepath.Separator)), true
		}
		return "", "", nil, false
	}
	cur := dir
	var revSuffix []string
	for {
		if canon, ok := c.entries[cur]; ok {
			for i, j := 0, len(revSuffix)-1; i < j; i, j = i+1, j-1 {
				revSuffix[i], revSuffix[j] = revSuffix[j], revSuffix[i]
			}
			return cur, canon, revSuffix, true
		}
		if c.seededRoot != "" && cur == c.seededRoot {
			for i, j := 0, len(revSuffix)-1; i < j; i, j = i+1, j-1 {
				revSuffix[i], revSuffix[j] = revSuffix[j], revSuffix[i]
			}
			return c.seededRoot, c.seededRoot, revSuffix, true
		}
		parent, base, ok := splitCleanAbs(cur)
		if !ok {
			parent = filepath.Dir(cur)
			if parent == cur {
				return "", "", nil, false
			}
			base = filepath.Base(cur)
		}
		revSuffix = append(revSuffix, base)
		cur = parent
	}
}

func (c *CanonicalDirCache) putBatch(items []dirCacheEntry) {
	if c == nil || len(items) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disabled {
		return
	}
	limit := c.maxSize
	if limit <= 0 {
		limit = DefaultMaxDirCacheEntries
	}
	if c.entries == nil {
		initCap := min(max(len(items), 16), limit)
		c.entries = make(map[string]string, initCap)
		c.canonToLog = make(map[string]map[string]struct{}, initCap)
		c.childDirs = make(map[string]map[string]struct{}, initCap)
		c.subtreeRef = make(map[string]int, initCap*2)
	}
	for _, it := range items {
		if oldCanon, exists := c.entries[it.logical]; exists {
			if oldCanon == it.canonical {
				continue
			}
			c.deleteEntryLocked(it.logical)
		} else if len(c.entries) >= limit {
			c.evictOneLocked(limit)
		}
		c.entries[it.logical] = it.canonical
		c.order = append(c.order, it.logical)
		logs := c.canonToLog[it.canonical]
		if logs == nil {
			logs = make(map[string]struct{}, 1)
			c.canonToLog[it.canonical] = logs
		}
		logs[it.logical] = struct{}{}
		c.addPathIndexLocked(it.logical)
		if it.canonical != it.logical {
			c.addPathIndexLocked(it.canonical)
		}
	}
}

// ResolveCanonicalPath walks up target component by component until
// filepath.EvalSymlinks succeeds on an existing ancestor directory, then
// reattaches the non-existent suffix segments. Dangling symlinks are followed
// via os.Readlink (bounded by maxSymlinkHops) so their resolved target is
// validated rather than treated as a plain non-existent path. Non-ErrNotExist
// errors (e.g., symlink loops or permission errors) fail closed.
func ResolveCanonicalPath(target string) (string, error) {
	return resolveCanonicalPath(target, target)
}

func resolveCanonicalPath(origTarget, target string) (string, error) {
	cur := filepath.Clean(target)
	var suffixRev []string
	hops := 0

	joinWithSuffix := func(base string) string {
		if len(suffixRev) == 0 {
			return filepath.Clean(base)
		}
		parts := make([]string, 0, 1+len(suffixRev))
		parts = append(parts, base)
		for i := len(suffixRev) - 1; i >= 0; i-- {
			parts = append(parts, suffixRev[i])
		}
		return filepath.Clean(filepath.Join(parts...))
	}

	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return joinWithSuffix(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}

		fi, lerr := os.Lstat(cur)
		if lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				linkTarget, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(linkTarget) {
					parentReal, perr := filepath.EvalSymlinks(filepath.Dir(cur))
					if perr != nil {
						return "", perr
					}
					linkTarget = filepath.Join(parentReal, linkTarget)
				}
				hops++
				if hops > maxSymlinkHops {
					return "", fmt.Errorf("too many levels of symbolic links resolving %q", origTarget)
				}
				cur = joinWithSuffix(linkTarget)
				suffixRev = suffixRev[:0]
				continue
			}
			// cur exists and is not a symlink, yet EvalSymlinks returned ErrNotExist.
			// Fail closed rather than assuming safety.
			return "", err
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return "", lerr
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		suffixRev = append(suffixRev, filepath.Base(cur))
		cur = parent
	}
}

// ResolveCanonicalPathWithCache resolves target to its canonical path using
// cache to skip repeated root-to-parent symlink traversals for verified
// existing directories inside realRoot. The leaf segment is always inspected
// via os.Lstat or filepath.EvalSymlinks so leaf symlinks, dangling symlinks,
// symlink loops, and escapes fail closed identically to ResolveCanonicalPath.
func ResolveCanonicalPathWithCache(realRoot, target string, cache *CanonicalDirCache) (string, error) {
	if cache == nil || cache.IsDisabled() || realRoot == "" {
		return ResolveCanonicalPath(target)
	}
	cleanRoot := realRoot
	if !IsCleanAbsPath(cleanRoot) {
		cleanRoot = filepath.Clean(realRoot)
		if !filepath.IsAbs(cleanRoot) {
			return ResolveCanonicalPath(target)
		}
	}
	cleanTarget := target
	if !IsCleanAbsPath(cleanTarget) {
		cleanTarget = filepath.Clean(target)
		if !filepath.IsAbs(cleanTarget) {
			return ResolveCanonicalPath(target)
		}
	}
	parentDir, leaf, ok := splitCleanAbs(cleanTarget)
	if !ok {
		parentDir = filepath.Dir(cleanTarget)
		if parentDir == cleanTarget {
			return ResolveCanonicalPath(target)
		}
		leaf = filepath.Base(cleanTarget)
	}

	logicalCur, canonCur, parentSegs, hit := cache.lookupDeepestAncestor(parentDir)
	var pending []dirCacheEntry

	if !hit {
		if relParent, ok := RelWithinRoot(cleanRoot, parentDir); ok {
			canonRoot, err := filepath.EvalSymlinks(cleanRoot)
			if err != nil {
				return ResolveCanonicalPath(target)
			}
			fi, lerr := os.Lstat(canonRoot)
			if lerr != nil || !fi.IsDir() || !IsWithinRoot(cleanRoot, canonRoot) {
				return ResolveCanonicalPath(target)
			}
			logicalCur = cleanRoot
			canonCur = canonRoot
			pending = append(pending, dirCacheEntry{logical: cleanRoot, canonical: canonRoot})
			if relParent != "." {
				parentSegs = strings.Split(relParent, string(filepath.Separator))
			}
			hit = true
		}
	}

	if !hit {
		return resolveUncachedWithParentCache(cleanRoot, target, parentDir, cache)
	}

	if len(parentSegs) == 0 {
		return resolveCachedParentLeaf(cleanRoot, target, cleanTarget, parentDir, leaf, canonCur, pending, cache)
	}

	return walkCanonicalSegments(cleanRoot, target, logicalCur, canonCur, parentSegs, leaf, pending, cache)
}

func appendDirCacheEntries(dst []dirCacheEntry, logical, canonical string) []dirCacheEntry {
	dst = append(dst, dirCacheEntry{logical: logical, canonical: canonical})
	if canonical != logical {
		dst = append(dst, dirCacheEntry{logical: canonical, canonical: canonical})
	}
	return dst
}

func resolveUncachedWithParentCache(cleanRoot, target, parentDir string, cache *CanonicalDirCache) (string, error) {
	resolved, err := ResolveCanonicalPath(target)
	if err != nil {
		return "", err
	}
	// If target resolved inside realRoot (e.g. via a symlinked workspace root),
	// cache its verified existing parent directory for subsequent lookups.
	if IsWithinRoot(cleanRoot, resolved) {
		if canonParent, perr := filepath.EvalSymlinks(parentDir); perr == nil && IsWithinRoot(cleanRoot, canonParent) {
			if st, serr := os.Stat(canonParent); serr == nil && st.IsDir() {
				cache.putBatch(appendDirCacheEntries(nil, parentDir, canonParent))
			}
		}
	}
	return resolved, nil
}

// resolveCachedParentLeaf handles the fast path where parentDir itself was
// cached, so only the leaf segment needs inspection.
func resolveCachedParentLeaf(cleanRoot, target, cleanTarget, parentDir, leaf, canonCur string, pending []dirCacheEntry, cache *CanonicalDirCache) (string, error) {
	nextCanon := cleanTarget
	if canonCur != parentDir {
		nextCanon = joinCleanChild(canonCur, leaf)
	}
	fi, err := os.Lstat(nextCanon)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cache.putBatch(pending)
			return nextCanon, nil
		}
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		cache.putBatch(pending)
		return resolveCanonicalPath(target, nextCanon)
	}
	if fi.IsDir() && IsWithinRoot(cleanRoot, nextCanon) {
		pending = appendDirCacheEntries(pending, cleanTarget, nextCanon)
	}
	cache.putBatch(pending)
	return nextCanon, nil
}

// walkCanonicalSegments walks the remaining parent directory segments plus the
// leaf segment from a cached or root-seeded ancestor.
func walkCanonicalSegments(cleanRoot, target, logicalCur, canonCur string, parentSegs []string, leaf string, pending []dirCacheEntry, cache *CanonicalDirCache) (string, error) {
	segs := make([]string, 0, len(parentSegs)+1)
	segs = append(segs, parentSegs...)
	segs = append(segs, leaf)

	for i, seg := range segs {
		isLeaf := i == len(segs)-1
		nextLogical := joinCleanChild(logicalCur, seg)
		nextCanon := nextLogical
		if canonCur != logicalCur {
			nextCanon = joinCleanChild(canonCur, seg)
		}

		fi, err := os.Lstat(nextCanon)
		if err != nil {
			cache.putBatch(pending)
			if errors.Is(err, os.ErrNotExist) {
				rem := make([]string, 0, 1+len(segs)-i)
				rem = append(rem, canonCur)
				rem = append(rem, segs[i:]...)
				return filepath.Join(rem...), nil
			}
			return "", err
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			if !isLeaf {
				if resolvedDir, derr := filepath.EvalSymlinks(nextCanon); derr == nil && IsWithinRoot(cleanRoot, resolvedDir) {
					if st, serr := os.Stat(resolvedDir); serr == nil && st.IsDir() {
						pending = appendDirCacheEntries(pending, nextLogical, resolvedDir)
						canonCur = resolvedDir
						logicalCur = nextLogical
						continue
					}
				}
			}
			cache.putBatch(pending)
			rem := make([]string, 0, 1+len(segs)-i)
			rem = append(rem, canonCur)
			rem = append(rem, segs[i:]...)
			return resolveCanonicalPath(target, filepath.Join(rem...))
		}

		canonCur = nextCanon
		logicalCur = nextLogical
		if fi.IsDir() && IsWithinRoot(cleanRoot, canonCur) {
			pending = appendDirCacheEntries(pending, logicalCur, canonCur)
		}
	}

	cache.putBatch(pending)
	return canonCur, nil
}

// ResolveCanonicalPathWithinRoot resolves target to its canonical path while
// confining all filesystem inspection and symlink hops within realRoot.
// If target or any symlink hop leaves realRoot, it returns ErrPathEscapesRoot
// without probing paths outside realRoot.
func ResolveCanonicalPathWithinRoot(realRoot, target string) (string, error) {
	return ResolveCanonicalPathWithinRootWithCache(realRoot, target, nil)
}

// cleanAbsPath validates that p is a non-empty absolute path and returns its
// cleaned form. On POSIX platforms, inputs already satisfying IsCleanAbsPath
// take a zero-allocation fast path; across all platforms, other inputs are
// cleaned with filepath.Clean and verified with filepath.IsAbs.
func cleanAbsPath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if IsCleanAbsPath(p) {
		return p, true
	}
	cleaned := filepath.Clean(p)
	if !filepath.IsAbs(cleaned) {
		return "", false
	}
	return cleaned, true
}

// ResolveCanonicalPathWithinRootWithCache resolves target to its canonical path
// using cache to skip repeated root-to-parent symlink traversals for verified
// existing directories inside realRoot, while strictly confining all filesystem
// inspection and symlink hops within realRoot. If target or any symlink hop
// leaves realRoot, it returns ErrPathEscapesRoot without probing paths outside
// realRoot.
func ResolveCanonicalPathWithinRootWithCache(realRoot, target string, cache *CanonicalDirCache) (string, error) {
	resolved, _, err := ResolveCleanPathWithinRootWithCache(realRoot, target, cache)
	return resolved, err
}

// ResolveCleanPathWithinRootWithCache resolves an already-clean absolute
// target path within an already-clean canonical root, returning both the
// canonical absolute path and its root-relative path.
//
// Across all platforms, inputs are unconditionally cleaned and verified for
// absoluteness before containment checks so the exported API always fails
// closed. On POSIX platforms, callers passing inputs satisfying IsCleanAbsPath
// avoid extra cleaning allocations.
func ResolveCleanPathWithinRootWithCache(cleanRoot, cleanTarget string, cache *CanonicalDirCache) (string, string, error) {
	origTarget := cleanTarget
	var ok bool
	cleanRoot, ok = cleanAbsPath(cleanRoot)
	if !ok {
		return "", "", ErrPathEscapesRoot
	}
	cleanTarget, ok = cleanAbsPath(cleanTarget)
	if !ok {
		return "", "", ErrPathEscapesRoot
	}
	relTarget, ok := relWithinCleanRoot(cleanRoot, cleanTarget)
	if !ok {
		return "", "", ErrPathEscapesRoot
	}
	return resolveCleanCanonicalPathWithinRootWithCache(cleanRoot, origTarget, cleanTarget, relTarget, cache)
}

func resolveCleanCanonicalPathWithinRootWithCache(cleanRoot, origTarget, cleanTarget, relTarget string, cache *CanonicalDirCache) (string, string, error) {
	if relTarget == "." {
		return cleanRoot, ".", nil
	}

	var (
		resolved string
		err      error
	)
	if cache == nil || cache.IsDisabled() {
		segs := strings.Split(relTarget, string(filepath.Separator))
		hops := 0
		resolved, _, _, err = resolveBoundedSegments(cleanRoot, origTarget, cleanRoot, segs, &hops)
	} else {
		parentDir, leaf, ok := splitCleanAbs(cleanTarget)
		if !ok {
			parentDir = filepath.Dir(cleanTarget)
			if parentDir == cleanTarget {
				return cleanRoot, ".", nil
			}
			leaf = filepath.Base(cleanTarget)
		}

		logicalCur, canonCur, parentSegs, hit := cache.lookupDeepestAncestor(parentDir)
		if hit && !isWithinCleanRoot(cleanRoot, canonCur) {
			hit = false
			logicalCur = ""
			canonCur = ""
			parentSegs = nil
		}
		var pending []dirCacheEntry

		if !hit {
			relParent, ok := relWithinCleanRoot(cleanRoot, parentDir)
			if !ok {
				return "", "", ErrPathEscapesRoot
			}
			canonRoot, evalErr := filepath.EvalSymlinks(cleanRoot)
			if evalErr != nil {
				return "", "", evalErr
			}
			kind, lerr := lstatPathKind(canonRoot)
			if lerr != nil {
				return "", "", lerr
			}
			if kind == pathKindMissing {
				return "", "", &os.PathError{Op: "lstat", Path: canonRoot, Err: os.ErrNotExist}
			}
			if kind != pathKindDir || !isWithinCleanRoot(cleanRoot, canonRoot) {
				return "", "", ErrPathEscapesRoot
			}
			logicalCur = cleanRoot
			canonCur = canonRoot
			pending = append(pending, dirCacheEntry{logical: cleanRoot, canonical: canonRoot})
			if relParent != "." {
				parentSegs = strings.Split(relParent, string(filepath.Separator))
			}
		}

		if len(parentSegs) == 0 {
			resolved, err = resolveCachedParentLeafBounded(cleanRoot, origTarget, cleanTarget, parentDir, leaf, canonCur, pending, cache)
		} else {
			resolved, err = walkCanonicalSegmentsBounded(cleanRoot, origTarget, logicalCur, canonCur, parentSegs, leaf, pending, cache)
		}
	}
	if err != nil {
		return "", "", err
	}
	if resolved == cleanTarget {
		return resolved, relTarget, nil
	}
	relOut, ok := relWithinCleanRoot(cleanRoot, resolved)
	if !ok {
		return "", "", ErrPathEscapesRoot
	}
	return resolved, relOut, nil
}

func resolveCachedParentLeafBounded(cleanRoot, target, cleanTarget, parentDir, leaf, canonCur string, pending []dirCacheEntry, cache *CanonicalDirCache) (string, error) {
	nextCanon := cleanTarget
	if canonCur != parentDir {
		nextCanon = joinCleanChild(canonCur, leaf)
	}
	kind, err := lstatPathKind(nextCanon)
	if err != nil {
		return "", err
	}
	if kind == pathKindMissing {
		cache.putBatch(pending)
		return nextCanon, nil
	}
	if kind == pathKindSymlink {
		cache.putBatch(pending)
		hops := 0
		resolved, _, _, serr := resolveBoundedSegments(cleanRoot, target, canonCur, []string{leaf}, &hops)
		return resolved, serr
	}
	if kind == pathKindDir && isWithinCleanRoot(cleanRoot, nextCanon) {
		pending = appendDirCacheEntries(pending, cleanTarget, nextCanon)
	}
	cache.putBatch(pending)
	return nextCanon, nil
}

func walkCanonicalSegmentsBounded(cleanRoot, target, logicalCur, canonCur string, parentSegs []string, leaf string, pending []dirCacheEntry, cache *CanonicalDirCache) (string, error) {
	segs := make([]string, 0, len(parentSegs)+1)
	segs = append(segs, parentSegs...)
	segs = append(segs, leaf)

	hops := 0
	for i, seg := range segs {
		isLeaf := i == len(segs)-1
		nextLogical := joinCleanChild(logicalCur, seg)
		nextCanon := nextLogical
		if canonCur != logicalCur {
			nextCanon = joinCleanChild(canonCur, seg)
		}

		kind, err := lstatPathKind(nextCanon)
		if err != nil {
			cache.putBatch(pending)
			return "", err
		}
		if kind == pathKindMissing {
			cache.putBatch(pending)
			rem := make([]string, 0, 1+len(segs)-i)
			rem = append(rem, canonCur)
			rem = append(rem, segs[i:]...)
			return filepath.Join(rem...), nil
		}

		if kind == pathKindSymlink {
			if !isLeaf {
				resolvedDir, exists, isDir, serr := resolveBoundedSegments(cleanRoot, target, canonCur, []string{seg}, &hops)
				if serr != nil {
					cache.putBatch(pending)
					return "", serr
				}
				if exists && isDir && isWithinCleanRoot(cleanRoot, resolvedDir) {
					pending = appendDirCacheEntries(pending, nextLogical, resolvedDir)
					canonCur = resolvedDir
					logicalCur = nextLogical
					continue
				}
				cache.putBatch(pending)
				if !exists {
					rem := make([]string, 0, len(segs)-i)
					rem = append(rem, resolvedDir)
					rem = append(rem, segs[i+1:]...)
					return filepath.Join(rem...), nil
				}
				// Existing non-directory symlink target followed by further segments;
				// continue bounded resolution so in-workspace ENOTDIR is reported cleanly.
				resolved, _, _, rerr := resolveBoundedSegments(cleanRoot, target, resolvedDir, segs[i+1:], &hops)
				return resolved, rerr
			}
			cache.putBatch(pending)
			resolved, _, _, serr := resolveBoundedSegments(cleanRoot, target, canonCur, []string{seg}, &hops)
			return resolved, serr
		}

		canonCur = nextCanon
		logicalCur = nextLogical
		if kind == pathKindDir && isWithinCleanRoot(cleanRoot, canonCur) {
			pending = appendDirCacheEntries(pending, logicalCur, canonCur)
		}
	}

	cache.putBatch(pending)
	return canonCur, nil
}

// resolveBoundedSegments walks segs starting from a verified in-root directory
// startDir (within cleanRoot), validating every symlink hop against cleanRoot
// via lstatPathKind and os.Readlink before descending.
func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// normalizeWindowsExtendedPath strips Windows extended-length/NT junction prefixes
// (`\\?\`, `\??\`, `\\?\UNC\`, `\??\UNC\`) and normalizes `/` to `\`.
func normalizeWindowsExtendedPath(p string) string {
	s := strings.ReplaceAll(p, "/", `\`)
	switch {
	case len(s) >= 8 && (strings.EqualFold(s[:8], `\\?\UNC\`) || strings.EqualFold(s[:8], `\??\UNC\`)):
		return `\\` + s[8:]
	case len(s) >= 4 && (strings.HasPrefix(s, `\\?\`) || strings.HasPrefix(s, `\??\`)):
		return s[4:]
	default:
		return s
	}
}

func windowsPathEqual(a, b string) bool {
	na := strings.TrimRight(normalizeWindowsExtendedPath(a), `\`)
	nb := strings.TrimRight(normalizeWindowsExtendedPath(b), `\`)
	if len(na) == 2 && isASCIIAlpha(na[0]) && na[1] == ':' {
		na += `\`
	}
	if len(nb) == 2 && isASCIIAlpha(nb[0]) && nb[1] == ':' {
		nb += `\`
	}
	return strings.EqualFold(na, nb)
}

func windowsMatchRootPrefix(normRoot, normTarget string) (string, bool) {
	isDriveRoot := len(normRoot) == 3 && isASCIIAlpha(normRoot[0]) && normRoot[1] == ':' && normRoot[2] == '\\'
	rTrim := normRoot
	if !isDriveRoot {
		rTrim = strings.TrimRight(normRoot, `\`)
	}
	tTrim := normTarget
	if !(len(tTrim) == 3 && isASCIIAlpha(tTrim[0]) && tTrim[1] == ':' && tTrim[2] == '\\') {
		tTrim = strings.TrimRight(tTrim, `\`)
	}
	if strings.EqualFold(tTrim, rTrim) {
		return "", true
	}
	if isDriveRoot {
		if len(normTarget) >= 3 && strings.EqualFold(normTarget[:3], normRoot) {
			return normTarget[3:], true
		}
		return "", false
	}
	if len(normTarget) > len(rTrim) && strings.EqualFold(normTarget[:len(rTrim)], rTrim) && normTarget[len(rTrim)] == '\\' {
		return normTarget[len(rTrim)+1:], true
	}
	return "", false
}

// parseSymlinkTargetWithinRoot parses a raw symlink target under POSIX or
// Windows path semantics, validating absolute/drive-relative/UNC/junction
// containment against cleanRoot before any filesystem probe occurs.
func parseSymlinkTargetWithinRoot(cleanRoot, linkTarget string, windowsMode bool) (isAbs bool, targetSegs []string, err error) {
	if !windowsMode {
		if strings.HasPrefix(linkTarget, "/") {
			if linkTarget == cleanRoot {
				return true, nil, nil
			}
			rootPrefix := cleanRoot
			if !strings.HasSuffix(rootPrefix, "/") {
				rootPrefix += "/"
			}
			if strings.HasPrefix(linkTarget, rootPrefix) {
				return true, strings.Split(linkTarget[len(rootPrefix):], "/"), nil
			}
			return true, nil, ErrPathEscapesRoot
		}
		return false, strings.Split(linkTarget, "/"), nil
	}

	normRoot := normalizeWindowsExtendedPath(cleanRoot)
	normTarget := normalizeWindowsExtendedPath(linkTarget)
	if normTarget == "" {
		return false, nil, nil
	}

	// UNC absolute target: \\server\share\...
	if strings.HasPrefix(normTarget, `\\`) {
		if !strings.HasPrefix(normRoot, `\\`) {
			return true, nil, ErrPathEscapesRoot
		}
		rest, ok := windowsMatchRootPrefix(normRoot, normTarget)
		if !ok {
			return true, nil, ErrPathEscapesRoot
		}
		if rest == "" {
			return true, nil, nil
		}
		return true, strings.Split(rest, `\`), nil
	}

	// Drive-prefixed target: either drive-absolute (C:\...) or drive-relative (C:foo).
	if len(normTarget) >= 2 && isASCIIAlpha(normTarget[0]) && normTarget[1] == ':' {
		if len(normTarget) < 3 || normTarget[2] != '\\' {
			// Drive-relative target (e.g. "C:foo") depends on per-drive process CWD; fail closed.
			return true, nil, ErrPathEscapesRoot
		}
		rest, ok := windowsMatchRootPrefix(normRoot, normTarget)
		if !ok {
			return true, nil, ErrPathEscapesRoot
		}
		if rest == "" {
			return true, nil, nil
		}
		return true, strings.Split(rest, `\`), nil
	}

	// Root-relative target (\foo\bar) resolves against the root volume on Windows.
	if strings.HasPrefix(normTarget, `\`) {
		if len(normRoot) >= 2 && isASCIIAlpha(normRoot[0]) && normRoot[1] == ':' {
			resolved := normRoot[:2] + normTarget
			rest, ok := windowsMatchRootPrefix(normRoot, resolved)
			if !ok {
				return true, nil, ErrPathEscapesRoot
			}
			if rest == "" {
				return true, nil, nil
			}
			return true, strings.Split(rest, `\`), nil
		}
		return true, nil, ErrPathEscapesRoot
	}

	// Relative target: "/" was already normalized to "\", so both "/" and "\"
	// separators are split and validated segment-by-segment against cleanRoot.
	return false, strings.Split(normTarget, `\`), nil
}

func resolveBoundedSegments(cleanRoot, origTarget, startDir string, segs []string, hops *int) (string, bool, bool, error) {
	canonCur := startDir
	rem := make([]string, len(segs))
	copy(rem, segs)

	exists := true
	isDir := true
	sepStr := string(filepath.Separator)
	windowsMode := runtime.GOOS == "windows"
	isAtRoot := func(cur string) bool {
		if windowsMode {
			return windowsPathEqual(cur, cleanRoot)
		}
		return cur == cleanRoot
	}

	for len(rem) > 0 {
		seg := rem[0]
		rest := rem[1:]
		if seg == "" || seg == "." {
			if !isDir {
				probe := joinRawProbe(canonCur, ".")
				kind, err := lstatPathKind(probe)
				if err != nil {
					return "", false, false, err
				}
				if kind == pathKindMissing {
					return "", false, false, &os.PathError{Op: "lstat", Path: probe, Err: os.ErrNotExist}
				}
				return "", false, false, &os.PathError{Op: "lstat", Path: probe, Err: ErrNotDirectory}
			}
			rem = rest
			continue
		}
		if seg == ".." {
			if !isDir {
				probe := joinRawProbe(canonCur, "..")
				kind, err := lstatPathKind(probe)
				if err != nil {
					return "", false, false, err
				}
				if kind == pathKindMissing {
					return "", false, false, &os.PathError{Op: "lstat", Path: probe, Err: os.ErrNotExist}
				}
				return "", false, false, &os.PathError{Op: "lstat", Path: probe, Err: ErrNotDirectory}
			}
			if isAtRoot(canonCur) {
				return "", false, false, ErrPathEscapesRoot
			}
			parent := filepath.Dir(canonCur)
			if !isWithinCleanRoot(cleanRoot, parent) {
				return "", false, false, ErrPathEscapesRoot
			}
			canonCur = parent
			exists = true
			isDir = true
			rem = rest
			continue
		}
		nextCanon := joinCleanChild(canonCur, seg)

		kind, err := lstatPathKind(nextCanon)
		if err != nil {
			return "", false, false, err
		}
		if kind == pathKindMissing {
			if len(rest) == 0 {
				return nextCanon, false, false, nil
			}
			parts := make([]string, 0, 1+len(rest))
			parts = append(parts, nextCanon)
			parts = append(parts, rest...)
			joined := filepath.Join(parts...)
			relJoined, ok := relWithinCleanRoot(cleanRoot, joined)
			if !ok {
				return "", false, false, ErrPathEscapesRoot
			}
			// If ".." segments backed out of the missing segment into an existing
			// ancestor, re-validate from cleanRoot so we never skip a symlink there.
			if !isWithinCleanRoot(nextCanon, joined) {
				*hops++
				if *hops > maxSymlinkHops {
					return "", false, false, fmt.Errorf("too many levels of symbolic links resolving %q", origTarget)
				}
				canonCur = cleanRoot
				exists = true
				isDir = true
				if relJoined == "." {
					rem = nil
				} else {
					rem = strings.Split(relJoined, sepStr)
				}
				continue
			}
			return joined, false, false, nil
		}

		if kind == pathKindSymlink {
			*hops++
			if *hops > maxSymlinkHops {
				return "", false, false, fmt.Errorf("too many levels of symbolic links resolving %q", origTarget)
			}
			linkTarget, rerr := os.Readlink(nextCanon)
			if rerr != nil {
				return "", false, false, rerr
			}
			isAbs, targetSegs, perr := parseSymlinkTargetWithinRoot(cleanRoot, linkTarget, windowsMode)
			if perr != nil {
				return "", false, false, perr
			}
			if isAbs {
				canonCur = cleanRoot
				exists = true
				isDir = true
			}
			nextRem := make([]string, 0, len(targetSegs)+len(rest))
			nextRem = append(nextRem, targetSegs...)
			nextRem = append(nextRem, rest...)
			rem = nextRem
			continue
		}

		canonCur = nextCanon
		exists = true
		isDir = kind == pathKindDir
		rem = rest
	}

	return canonCur, exists, isDir, nil
}

// IsCleanRelPath reports whether p is a non-empty, already-clean POSIX relative
// path (not ".", not "..", no leading/trailing/duplicate slashes, and no "." or
// ".." segments) on POSIX platforms without allocating.
func IsCleanRelPath(p string) bool {
	if filepath.Separator != '/' || len(p) == 0 || p[0] == '/' || p[len(p)-1] == '/' {
		return false
	}
	segStart := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			segLen := i - segStart
			if segLen == 0 {
				return false
			}
			if segLen == 1 && p[segStart] == '.' {
				return false
			}
			if segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.' {
				return false
			}
			segStart = i + 1
		}
	}
	return true
}

// IsCleanAbsPath reports whether p is an already-clean POSIX absolute path
// (filepath.IsAbs(p) && filepath.Clean(p) == p) on POSIX platforms without
// allocating.
func IsCleanAbsPath(p string) bool {
	if filepath.Separator != '/' || len(p) == 0 || p[0] != '/' {
		return false
	}
	if len(p) == 1 {
		return true
	}
	return IsCleanRelPath(p[1:])
}

// splitCleanAbs splits a clean non-root POSIX absolute path into its parent
// directory and leaf segment without allocating. It returns ok=false for "/",
// non-POSIX separators, or malformed inputs so callers can fall back to
// filepath.Dir and filepath.Base.
func splitCleanAbs(p string) (parent, leaf string, ok bool) {
	if filepath.Separator != '/' || len(p) <= 1 || p[0] != '/' || p[len(p)-1] == '/' {
		return "", "", false
	}
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 {
		return "", "", false
	}
	if idx == 0 {
		return "/", p[1:], true
	}
	return p[:idx], p[idx+1:], true
}

// joinCleanChild joins a clean POSIX absolute directory with a single clean
// child segment without filepath.Join/Clean overhead. It falls back to
// filepath.Join for non-POSIX separators, empty inputs, or non-clean segments.
func joinRawProbe(dir, seg string) string {
	sep := string(filepath.Separator)
	if strings.HasSuffix(dir, sep) {
		return dir + seg
	}
	return dir + sep + seg
}

func joinCleanChild(dir, child string) string {
	if filepath.Separator == '/' && len(dir) > 0 && dir[0] == '/' &&
		len(child) > 0 && child != "." && child != ".." &&
		strings.IndexByte(child, '/') < 0 {
		if dir == "/" {
			return "/" + child
		}
		if dir[len(dir)-1] != '/' {
			return dir + "/" + child
		}
	}
	return filepath.Join(dir, child)
}

// relWithinCleanRoot computes target relative to root assuming both inputs are
// already-clean POSIX absolute paths (i.e. IsCleanAbsPath(root) and
// IsCleanAbsPath(target) are true). On non-POSIX platforms it falls back to
// RelWithinRoot.
func relWithinCleanRoot(cleanRoot, cleanTarget string) (string, bool) {
	if filepath.Separator != '/' {
		return RelWithinRoot(cleanRoot, cleanTarget)
	}
	if cleanTarget == cleanRoot {
		return ".", true
	}
	if cleanRoot == "/" {
		if len(cleanTarget) > 1 && cleanTarget[0] == '/' {
			return cleanTarget[1:], true
		}
		return "", false
	}
	if len(cleanTarget) > len(cleanRoot) && cleanTarget[len(cleanRoot)] == '/' && strings.HasPrefix(cleanTarget, cleanRoot) {
		return cleanTarget[len(cleanRoot)+1:], true
	}
	return "", false
}

// isWithinCleanRoot reports whether target is contained within root assuming
// both inputs are already-clean POSIX absolute paths. On non-POSIX platforms
// it falls back to IsWithinRoot.
func isWithinCleanRoot(cleanRoot, cleanTarget string) bool {
	if filepath.Separator != '/' {
		return IsWithinRoot(cleanRoot, cleanTarget)
	}
	if cleanTarget == cleanRoot {
		return true
	}
	if cleanRoot == "/" {
		return len(cleanTarget) > 0 && cleanTarget[0] == '/'
	}
	return len(cleanTarget) > len(cleanRoot) && cleanTarget[len(cleanRoot)] == '/' && strings.HasPrefix(cleanTarget, cleanRoot)
}

// RelWithinRoot computes the path of target relative to root and reports
// whether target is contained within root (including root itself). It fails
// closed on filepath.Rel errors and rejects ".." or "../"-prefixed relative
// paths while allowing legitimate filenames starting with ".." (such as
// "..env.local").
func RelWithinRoot(root, target string) (string, bool) {
	if IsCleanAbsPath(root) && IsCleanAbsPath(target) {
		return relWithinCleanRoot(root, target)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// IsWithinRoot reports whether target is contained within root (including root
// itself).
func IsWithinRoot(root, target string) bool {
	_, ok := RelWithinRoot(root, target)
	return ok
}
