package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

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
	for i := range len(segs) - 1 {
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

const (
	pathSepStr = string(filepath.Separator)
	isSlashSep = filepath.Separator == '/'
)

func joinAbsChild(dirAbs, name string) string {
	if len(dirAbs) > 0 && dirAbs[len(dirAbs)-1] == filepath.Separator {
		return dirAbs + name
	}
	return dirAbs + pathSepStr + name
}

func joinRelChild(dirRel, name string) string {
	if dirRel == "" {
		return name
	}
	return dirRel + "/" + name
}

func childRelFromAbs(childAbs string, absRelStart int, dirRel, name string) string {
	if isSlashSep && absRelStart <= len(childAbs) {
		return childAbs[absRelStart:]
	}
	return joinRelChild(dirRel, name)
}

type walkDirTask struct {
	abs string
	rel string
}

type walkDirQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending []walkDirTask
	active  int
	done    bool
}

func newWalkDirQueue(initial []walkDirTask) *walkDirQueue {
	q := &walkDirQueue{pending: initial}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *walkDirQueue) pop() (walkDirTask, bool) {
	q.mu.Lock()
	for !q.done && len(q.pending) == 0 {
		if q.active == 0 {
			q.done = true
			q.cond.Broadcast()
			q.mu.Unlock()
			return walkDirTask{}, false
		}
		q.cond.Wait()
	}
	if q.done {
		q.mu.Unlock()
		return walkDirTask{}, false
	}
	idx := len(q.pending) - 1
	task := q.pending[idx]
	q.pending[idx] = walkDirTask{}
	q.pending = q.pending[:idx]
	q.active++
	q.mu.Unlock()
	return task, true
}

func (q *walkDirQueue) complete(dirs []walkDirTask, stopped bool) {
	q.mu.Lock()
	q.active--
	if stopped {
		q.done = true
		q.pending = q.pending[:0]
		q.cond.Broadcast()
	} else {
		if len(dirs) > 0 && !q.done {
			q.pending = append(q.pending, dirs...)
			if len(q.pending) == 1 {
				q.cond.Signal()
			} else {
				q.cond.Broadcast()
			}
		}
		if q.active == 0 && len(q.pending) == 0 {
			q.done = true
			q.cond.Broadcast()
		}
	}
	q.mu.Unlock()
}

func (s *sandbox) walkEntries(pattern string, maxFiles int, ignore []string) ([]walkedFile, bool, error) {
	return s.walkEntriesFiltered(pattern, maxFiles, ignore, nil)
}

// walkEntriesFiltered discovers workspace files matching pattern (and optional
// allow predicate) while pruning defaultSkipDirs and ignore patterns.
//
// Directories are traversed concurrently with up to maxWaveWorkers workers and
// results are sorted by slash-normalized relative path for deterministic output.
// When the match count exceeds maxFiles, traversal stops early and sets
// truncated=true; in parallel mode, the returned slice is a deterministic sorted
// subset of collected matches rather than guaranteeing the lexically first
// maxFiles entries across the entire tree.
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

	// Fast path for literal file paths: avoid directory traversal completely.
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

	// Narrow traversal root when pattern has a static directory prefix.
	walkRoot := realRoot
	walkRelRoot := ""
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
		walkRelRoot = relPrefix.String()
	}

	hasDirPrune := ignoreGlobs.hasDirPruning()
	absRelStart := len(realRoot)
	if absRelStart > 0 && realRoot[absRelStart-1] != filepath.Separator {
		absRelStart++
	}
	ctx := s.ctx
	var collected atomic.Int64
	var truncated atomic.Bool
	var stopped atomic.Bool

	scanDir := func(dir walkDirTask, localOut *[]walkedFile, childDirs *[]walkDirTask, relBuf *[]byte, initCap int) {
		if stopped.Load() {
			return
		}
		if ctx != nil && ctx.Err() != nil {
			stopped.Store(true)
			return
		}
		f, err := os.Open(dir.abs)
		if err != nil {
			return
		}
		entries, _ := f.ReadDir(-1)
		_ = f.Close()
		if len(entries) == 0 {
			return
		}

		buf := (*relBuf)[:0]
		if dir.rel != "" {
			buf = append(buf, dir.rel...)
			buf = append(buf, '/')
		}
		prefixLen := len(buf)

		for _, d := range entries {
			if stopped.Load() {
				break
			}
			if ctx != nil && ctx.Err() != nil {
				stopped.Store(true)
				break
			}
			name := d.Name()
			if d.IsDir() {
				if defaultSkipDirs[name] {
					continue
				}
				if hasDirPrune {
					buf = append(buf[:prefixLen], name...)
					relView := unsafe.String(unsafe.SliceData(buf), len(buf))
					if ignoreGlobs.shouldSkipDirNormalized(relView) {
						continue
					}
				}
				childAbs := joinAbsChild(dir.abs, name)
				*childDirs = append(*childDirs, walkDirTask{
					abs: childAbs,
					rel: childRelFromAbs(childAbs, absRelStart, dir.rel, name),
				})
				continue
			}
			typ := d.Type()
			isSymlink := typ&fs.ModeSymlink != 0
			if !isSymlink && !typ.IsRegular() {
				continue
			}
			buf = append(buf[:prefixLen], name...)
			if len(buf) == 0 {
				continue
			}
			relView := unsafe.String(unsafe.SliceData(buf), len(buf))
			if ignoreGlobs.matchNormalized(relView) {
				continue
			}
			if !includeGlob.matchNormalized(relView) {
				continue
			}
			if allow != nil && !allow(relView) {
				continue
			}
			var abs, childRel string
			if isSymlink {
				childRel = joinRelChild(dir.rel, name)
				resolvedAbs, _, err := s.resolvePath(childRel)
				if err != nil {
					continue
				}
				info, err := os.Stat(resolvedAbs)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				abs = resolvedAbs
			} else {
				abs = joinAbsChild(dir.abs, name)
				childRel = childRelFromAbs(abs, absRelStart, dir.rel, name)
			}
			if collected.Add(1) > int64(maxFiles) {
				truncated.Store(true)
				stopped.Store(true)
				break
			}
			if *localOut == nil {
				capHint := max(initCap, min(len(entries), maxFiles))
				*localOut = make([]walkedFile, 0, capHint)
			}
			*localOut = append(*localOut, walkedFile{rel: childRel, abs: abs, verified: true})
		}
		*relBuf = buf
	}

	var rootOut []walkedFile
	var rootSubdirs []walkDirTask
	var rootRelBuf []byte
	scanDir(walkDirTask{abs: walkRoot, rel: walkRelRoot}, &rootOut, &rootSubdirs, &rootRelBuf, 0)
	for len(rootSubdirs) == 1 && !stopped.Load() {
		next := rootSubdirs[0]
		rootSubdirs[0] = walkDirTask{}
		rootSubdirs = rootSubdirs[:0]
		scanDir(next, &rootOut, &rootSubdirs, &rootRelBuf, 0)
	}

	workers := min(runtime.GOMAXPROCS(0), maxWaveWorkers)
	var out []walkedFile

	if len(rootSubdirs) == 0 || stopped.Load() {
		out = rootOut
	} else if workers <= 1 {
		// Sequential fallback when only one worker is available.
		out = rootOut
		stack := rootSubdirs
		for len(stack) > 0 && !stopped.Load() {
			idx := len(stack) - 1
			task := stack[idx]
			stack[idx] = walkDirTask{}
			stack = stack[:idx]
			scanDir(task, &out, &stack, &rootRelBuf, min(maxFiles, 64))
		}
	} else {
		q := newWalkDirQueue(rootSubdirs)
		workerOuts := make([][]walkedFile, workers)
		workerInitCap := min(maxFiles, 128)

		runWorker := func(w int) {
			var localOut []walkedFile
			var childDirs []walkDirTask
			relBuf := make([]byte, 0, 128)
			for {
				task, ok := q.pop()
				if !ok {
					break
				}
				childDirs = childDirs[:0]
				scanDir(task, &localOut, &childDirs, &relBuf, workerInitCap)
				q.complete(childDirs, stopped.Load())
			}
			workerOuts[w] = localOut
		}

		var wg sync.WaitGroup
		wg.Add(workers - 1)
		for w := 1; w < workers; w++ {
			go func(w int) {
				defer wg.Done()
				runWorker(w)
			}(w)
		}
		runWorker(0)
		wg.Wait()

		total := len(rootOut)
		nonEmpty := 0
		var single []walkedFile
		if len(rootOut) > 0 {
			nonEmpty++
			single = rootOut
		}
		for _, wOut := range workerOuts {
			if len(wOut) > 0 {
				total += len(wOut)
				nonEmpty++
				single = wOut
			}
		}
		if nonEmpty == 1 {
			out = single
		} else if total > 0 {
			out = make([]walkedFile, 0, total)
			out = append(out, rootOut...)
			for _, wOut := range workerOuts {
				if len(wOut) > 0 {
					out = append(out, wOut...)
				}
			}
		}
	}

	if len(out) > 1 {
		slices.SortFunc(out, func(a, b walkedFile) int {
			return strings.Compare(a.rel, b.rel)
		})
	}
	if ctx != nil && ctx.Err() != nil {
		return out, truncated.Load(), ctx.Err()
	}
	return out, truncated.Load(), nil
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
