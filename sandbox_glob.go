package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
	maxDepth     int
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

// computeGlobMaxDepth returns the maximum number of slash-separated path
// segments that a normalized glob pattern can match, or 0 if depth is
// unbounded (match-all patterns or patterns containing "**").
func computeGlobMaxDepth(pattern string) int {
	if pattern == "" || pattern == "*" || strings.Contains(pattern, "**") {
		return 0
	}
	if strings.IndexByte(pattern, '{') < 0 {
		return strings.Count(pattern, "/") + 1
	}
	type braceFrame struct {
		best int
		cur  int
	}
	var stack []braceFrame
	best := 0
	cur := 0
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '/':
			cur++
		case '{':
			stack = append(stack, braceFrame{best: best, cur: cur})
			best = 0
			cur = 0
		case ',':
			if len(stack) > 0 {
				if cur > best {
					best = cur
				}
				cur = 0
			}
		case '}':
			if len(stack) > 0 {
				if cur > best {
					best = cur
				}
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				cur = top.cur + best
				best = top.best
			}
		}
	}
	for len(stack) > 0 {
		if cur > best {
			best = cur
		}
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		cur = top.cur + best
		best = top.best
	}
	return cur + 1
}

func compileGlob(pattern string) compiledGlob {
	pattern = normalizeGlobPath(pattern)
	if pattern == "" || pattern == "*" || pattern == "**" || pattern == "**/*" {
		return compiledGlob{globMatcher: globMatcher{kind: globKindMatchAll}}
	}
	literal, staticPrefix := analyzeGlobPrefix(pattern)
	maxDepth := computeGlobMaxDepth(pattern)

	if strings.IndexByte(pattern, '?') < 0 {
		if !strings.ContainsAny(pattern, "{}") {
			if m, ok := classifySimpleGlob(pattern); ok {
				if m.kind == globKindMatchAll {
					maxDepth = 0
				}
				return compiledGlob{
					globMatcher:  m,
					literal:      literal,
					staticPrefix: staticPrefix,
					maxDepth:     maxDepth,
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
						maxDepth:     maxDepth,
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
						maxDepth:     maxDepth,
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
						maxDepth:     maxDepth,
					}
				}
				return compiledGlob{
					globMatcher:  globMatcher{kind: globKindMulti},
					sub:          sub,
					literal:      literal,
					staticPrefix: staticPrefix,
					maxDepth:     maxDepth,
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
		maxDepth:     maxDepth,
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
	if rest, ok := strings.CutPrefix(p, realRoot); ok {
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

func (s *sandbox) resolveWalkRealRoot() (string, bool, error) {
	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	return filepath.Clean(realRoot), true, nil
}

func (s *sandbox) verifyWalkedRegularFile(relSlash, absPath string, mode fs.FileMode) (string, bool) {
	if mode&fs.ModeSymlink != 0 {
		resolvedAbs, _, err := s.resolvePath(relSlash)
		if err != nil {
			return "", false
		}
		info, err := os.Stat(resolvedAbs)
		if err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		return resolvedAbs, true
	}
	if !mode.IsRegular() {
		return "", false
	}
	return absPath, true
}

func (s *sandbox) walkLiteralEntry(realRoot, lit string, ignoreGlobs compiledGlobSet, allow func(rel string) bool) (walkedFile, bool) {
	if ignoreGlobs.matchNormalized(lit) {
		return walkedFile{}, false
	}
	if allow != nil && !allow(lit) {
		return walkedFile{}, false
	}
	segs := strings.Split(lit, "/")
	cur := realRoot
	for _, seg := range segs[:len(segs)-1] {
		if defaultSkipDirs[seg] {
			return walkedFile{}, false
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return walkedFile{}, false
		}
	}
	cur = filepath.Join(cur, segs[len(segs)-1])
	fi, err := os.Lstat(cur)
	if err != nil {
		return walkedFile{}, false
	}
	abs, ok := s.verifyWalkedRegularFile(lit, cur, fi.Mode())
	if !ok {
		return walkedFile{}, false
	}
	return walkedFile{rel: lit, abs: abs, verified: true}, true
}

func narrowWalkRoot(realRoot, staticPrefix string, ignoreGlobs compiledGlobSet) (string, bool) {
	if staticPrefix == "" {
		return realRoot, true
	}
	segs := strings.Split(staticPrefix, "/")
	cur := realRoot
	var relPrefix strings.Builder
	for i, seg := range segs {
		if defaultSkipDirs[seg] {
			return "", false
		}
		if i > 0 {
			relPrefix.WriteByte('/')
		}
		relPrefix.WriteString(seg)
		if ignoreGlobs.hasDirPruning() && ignoreGlobs.shouldSkipDirNormalized(relPrefix.String()) {
			return "", false
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", false
		}
	}
	return cur, true
}

func shouldSkipWalkDir(p, walkRoot, realRoot, name string, maxDepth int, hasDirPrune bool, ignoreGlobs compiledGlobSet) bool {
	if p == walkRoot {
		return false
	}
	if defaultSkipDirs[name] {
		return true
	}
	if maxDepth > 0 || hasDirPrune {
		relDir := relFromRoot(realRoot, p)
		if maxDepth > 0 && relDir != "" && relDir != "." && strings.Count(relDir, "/")+1 >= maxDepth {
			return true
		}
		if hasDirPrune && ignoreGlobs.shouldSkipDirNormalized(relDir) {
			return true
		}
	}
	return false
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

	realRoot, ok, err := s.resolveWalkRealRoot()
	if err != nil || !ok {
		return nil, false, err
	}

	// Fast path for literal file paths: avoid filepath.WalkDir completely.
	if includeGlob.literal != "" {
		if entry, ok := s.walkLiteralEntry(realRoot, includeGlob.literal, ignoreGlobs, allow); ok {
			return []walkedFile{entry}, false, nil
		}
		return nil, false, nil
	}

	// Narrow WalkDir root when pattern has a static directory prefix.
	walkRoot, ok := narrowWalkRoot(realRoot, includeGlob.staticPrefix, ignoreGlobs)
	if !ok {
		return nil, false, nil
	}

	hasDirPrune := ignoreGlobs.hasDirPruning()
	maxDepth := includeGlob.maxDepth
	var out []walkedFile
	truncated := false
	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if s.ctx != nil && s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if d.IsDir() {
			if shouldSkipWalkDir(p, walkRoot, realRoot, d.Name(), maxDepth, hasDirPrune, ignoreGlobs) {
				return filepath.SkipDir
			}
			return nil
		}
		relSlash := relFromRoot(realRoot, p)
		if relSlash == "" || ignoreGlobs.matchNormalized(relSlash) || !includeGlob.matchNormalized(relSlash) {
			return nil
		}
		if allow != nil && !allow(relSlash) {
			return nil
		}
		abs, ok := s.verifyWalkedRegularFile(relSlash, p, d.Type())
		if !ok {
			return nil
		}
		if len(out) >= maxFiles {
			truncated = true
			return filepath.SkipAll
		}
		out = append(out, walkedFile{rel: relSlash, abs: abs, verified: true})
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
