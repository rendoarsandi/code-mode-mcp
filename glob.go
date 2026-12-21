package main

import (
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

func classifyPrefixAnySuffix(prefix, suffix string) globMatcher {
	switch {
	case prefix == "" && suffix == "":
		return globMatcher{kind: globKindMatchAll}
	case prefix == "":
		return globMatcher{kind: globKindSuffix, a: suffix}
	case suffix == "":
		return globMatcher{kind: globKindPrefix, a: prefix}
	default:
		return globMatcher{kind: globKindPrefixAnySuffix, a: prefix, b: suffix}
	}
}

func classifyDoubleStarSlashGlob(prefix, rest string) (globMatcher, bool) {
	if strings.IndexByte(rest, '*') < 0 {
		if prefix == "" {
			return globMatcher{kind: globKindPathSuffix, a: rest}, true
		}
		return globMatcher{kind: globKindPrefixPathSuffix, a: prefix, b: rest}, true
	}
	if rest[0] == '*' && strings.IndexByte(rest[1:], '*') < 0 {
		return classifyPrefixAnySuffix(prefix, rest[1:]), true
	}
	if prefix == "" {
		mid, ok := strings.CutSuffix(rest, "/**/*")
		if !ok {
			mid, ok = strings.CutSuffix(rest, "/**")
		}
		if ok && mid != "" && strings.IndexByte(mid, '*') < 0 {
			return globMatcher{kind: globKindAnySegment, a: mid + "/", b: "/" + mid + "/"}, true
		}
	}
	return globMatcher{}, false
}

func classifyDoubleStarGlob(prefix, rest string) (globMatcher, bool) {
	if strings.IndexByte(rest, '*') >= 0 {
		return globMatcher{}, false
	}
	return classifyPrefixAnySuffix(prefix, rest), true
}

func classifySingleStarGlob(prefix, rest string) (globMatcher, bool) {
	if strings.IndexByte(rest, '*') >= 0 {
		return globMatcher{}, false
	}
	return globMatcher{kind: globKindPrefixSingleStarSuffix, a: prefix, b: rest}, true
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
	if firstStar+2 < len(p) && p[firstStar+1] == '*' && p[firstStar+2] == '/' {
		return classifyDoubleStarSlashGlob(p[:firstStar], p[firstStar+3:])
	}
	if firstStar+1 < len(p) && p[firstStar+1] == '*' {
		return classifyDoubleStarGlob(p[:firstStar], p[firstStar+2:])
	}
	return classifySingleStarGlob(p[:firstStar], p[firstStar+1:])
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
// Brace-expanded match-all forms such as "{a,}" are handled by compileGlob.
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
	for i := range len(pattern) {
		switch pattern[i] {
		case '/':
			cur++
		case '{':
			stack = append(stack, braceFrame{best: best, cur: cur})
			best = 0
			cur = 0
		case ',':
			if len(stack) > 0 {
				best = max(best, cur)
				cur = 0
			}
		case '}':
			if len(stack) > 0 {
				best = max(best, cur)
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				cur = top.cur + best
				best = top.best
			}
		}
	}
	for len(stack) > 0 {
		best = max(best, cur)
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		cur = top.cur + best
		best = top.best
	}
	return cur + 1
}

func compileExpandedBraces(expanded []string, literal, staticPrefix string, maxDepth int) (compiledGlob, bool) {
	sub := make([]globMatcher, 0, len(expanded))
	allSuffix := true
	allExact := true
	for _, ep := range expanded {
		m, ok := classifySimpleGlob(ep)
		if !ok {
			return compiledGlob{}, false
		}
		if m.kind == globKindMatchAll {
			return compiledGlob{
				globMatcher:  globMatcher{kind: globKindMatchAll},
				literal:      literal,
				staticPrefix: staticPrefix,
			}, true
		}
		if m.kind != globKindSuffix {
			allSuffix = false
		}
		if m.kind != globKindExact {
			allExact = false
		}
		sub = append(sub, m)
	}
	if len(sub) == 0 {
		return compiledGlob{}, false
	}
	if len(sub) == 1 {
		return compiledGlob{
			globMatcher:  sub[0],
			literal:      literal,
			staticPrefix: staticPrefix,
			maxDepth:     maxDepth,
		}, true
	}
	if allSuffix || allExact {
		kind := globKindExactSet
		if allSuffix {
			kind = globKindSuffixSet
		}
		list := make([]string, len(sub))
		for i, m := range sub {
			list[i] = m.a
		}
		return compiledGlob{
			globMatcher:  globMatcher{kind: kind},
			list:         list,
			literal:      literal,
			staticPrefix: staticPrefix,
			maxDepth:     maxDepth,
		}, true
	}
	return compiledGlob{
		globMatcher:  globMatcher{kind: globKindMulti},
		sub:          sub,
		literal:      literal,
		staticPrefix: staticPrefix,
		maxDepth:     maxDepth,
	}, true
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
			if g, ok := compileExpandedBraces(expanded, literal, staticPrefix, maxDepth); ok {
				return g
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
