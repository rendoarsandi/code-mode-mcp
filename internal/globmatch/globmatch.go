package globmatch

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Kind identifies the specialized fast-path matcher selected by compileGlob.
type Kind uint8

const (
	globKindNone Kind = iota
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
	globKindMultiCompiled          // any g in subCompiled: g.MatchNormalized(relPath)
	globKindSegments               // allocation-free segment matcher with *, **, ?
	globKindRegex                  // re != nil && re.MatchString(relPath)
)

const MaxBraceExpansion = 16

type globMatcher struct {
	kind Kind
	a    string
	b    string
}

func NormalizePath(p string) string {
	return normalizePathWithSep(p, filepath.Separator)
}

func normalizePathWithSep(p string, sep byte) string {
	if sep != '/' {
		p = strings.ReplaceAll(p, string(sep), "/")
	}
	return strings.TrimPrefix(p, "./")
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
		prevIsDoubleStar := openPos >= 2 && pattern[openPos-1] == '*' && pattern[openPos-2] == '*'
		nextIsStar := closePos+1 < len(pattern) && pattern[closePos+1] == '*'
		nextIsSlash := closePos+1 < len(pattern) && pattern[closePos+1] == '/'
		for _, alt := range alts {
			if alt == "" && (prevIsStar || nextIsStar || nextIsSlash) {
				return nil, false
			}
			if prevIsStar && strings.HasPrefix(alt, "*") {
				return nil, false
			}
			if nextIsStar && strings.HasSuffix(alt, "*") {
				return nil, false
			}
			if nextIsSlash && strings.HasSuffix(alt, "**") {
				return nil, false
			}
			if prevIsDoubleStar && strings.HasPrefix(alt, "/") {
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

// CompiledGlob is a reusable glob matcher compiled once from a pattern.
// It supports "**" recursive segments and "{a,b,c}" brace alternation.
type globSeg struct {
	pat        string
	doubleStar bool
	exact      bool
}

func compileGlobSegments(pattern string) ([]globSeg, bool) {
	if strings.ContainsAny(pattern, "{}") {
		return nil, false
	}
	raw := strings.Split(pattern, "/")
	segs := make([]globSeg, len(raw))
	for i, s := range raw {
		if s == "**" {
			segs[i] = globSeg{doubleStar: true}
			continue
		}
		if strings.Contains(s, "**") {
			return nil, false
		}
		segs[i] = globSeg{
			pat:   s,
			exact: !strings.ContainsAny(s, "*?"),
		}
	}
	return segs, true
}

func matchGlobSegment(pat, s string) bool {
	pi, si := 0, 0
	starP, starS := -1, -1
	for si < len(s) {
		if pi < len(pat) && pat[pi] == '*' {
			starP = pi
			starS = si
			pi++
			continue
		}
		if pi < len(pat) && pat[pi] == '?' {
			_, size := utf8.DecodeRuneInString(s[si:])
			pi++
			si += size
			continue
		}
		if pi < len(pat) && pat[pi] == s[si] {
			pi++
			si++
			continue
		}
		if starP >= 0 {
			pi = starP + 1
			_, size := utf8.DecodeRuneInString(s[starS:])
			starS += size
			si = starS
			continue
		}
		return false
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

// matchGlobSegments matches slash-separated segments with zero heap allocations.
// Non-trailing "**" matches 0+ segments (matching (?:.*/)?). Trailing "**"
// matches 1+ segments (matching .*) because its preceding '/' is literal.
func matchGlobSegments(segs []globSeg, relPath string) bool {
	nPat := len(segs)
	pi := 0
	off := 0
	hasSeg := true
	starPi := -1
	starOff := 0
	starHasSeg := false
	for hasSeg {
		if pi < nPat && segs[pi].doubleStar {
			if pi == nPat-1 {
				return true
			}
			starPi = pi
			starOff = off
			starHasSeg = hasSeg
			pi++
			continue
		}
		slash := strings.IndexByte(relPath[off:], '/')
		var cur string
		var nextOff int
		var nextHas bool
		if slash < 0 {
			cur = relPath[off:]
			nextOff = len(relPath)
			nextHas = false
		} else {
			cur = relPath[off : off+slash]
			nextOff = off + slash + 1
			nextHas = true
		}
		if pi < nPat {
			sg := segs[pi]
			var ok bool
			if sg.exact {
				ok = cur == sg.pat
			} else {
				ok = matchGlobSegment(sg.pat, cur)
			}
			if ok {
				pi++
				off = nextOff
				hasSeg = nextHas
				continue
			}
		}
		if starPi >= 0 {
			// Advance the most recent non-trailing ** by one segment.
			sSlash := strings.IndexByte(relPath[starOff:], '/')
			if sSlash < 0 {
				starOff = len(relPath)
				starHasSeg = false
			} else {
				starOff = starOff + sSlash + 1
				starHasSeg = true
			}
			pi = starPi + 1
			off = starOff
			hasSeg = starHasSeg
			continue
		}
		return false
	}
	for pi < nPat && pi < nPat-1 && segs[pi].doubleStar {
		pi++
	}
	return pi == nPat
}

type CompiledGlob struct {
	globMatcher
	list           []string
	sub            []globMatcher
	subCompiled    []CompiledGlob
	segs           []globSeg
	re             *regexp.Regexp
	literal        string
	staticPrefix   string
	staticPrefixes []string
	maxDepth       int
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

func collectExpandedStaticPrefixes(expanded []string) []string {
	if len(expanded) == 0 {
		return nil
	}
	raw := make([]string, 0, len(expanded))
	for _, ep := range expanded {
		_, p := analyzeGlobPrefix(ep)
		if p == "" {
			return nil
		}
		raw = append(raw, p)
	}
	slices.Sort(raw)
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		covered := false
		for _, existing := range out {
			if p == existing || strings.HasPrefix(p, existing+"/") {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

func compileExpandedBraces(expanded []string, literal, staticPrefix string, maxDepth int) (CompiledGlob, bool) {
	prefixes := collectExpandedStaticPrefixes(expanded)
	if staticPrefix == "" && len(prefixes) == 1 {
		staticPrefix = prefixes[0]
	}

	sub := make([]globMatcher, 0, len(expanded))
	subCompiled := make([]CompiledGlob, 0, len(expanded))
	allSimple := true
	allSuffix := true
	allExact := true
	for _, ep := range expanded {
		if strings.IndexByte(ep, '?') < 0 {
			if m, ok := classifySimpleGlob(ep); ok {
				if m.kind == globKindMatchAll {
					return CompiledGlob{
						globMatcher:    globMatcher{kind: globKindMatchAll},
						literal:        literal,
						staticPrefix:   staticPrefix,
						staticPrefixes: prefixes,
					}, true
				}
				if m.kind != globKindSuffix {
					allSuffix = false
				}
				if m.kind != globKindExact {
					allExact = false
				}
				sub = append(sub, m)
				subCompiled = append(subCompiled, CompiledGlob{globMatcher: m})
				continue
			}
		}
		segs, ok := compileGlobSegments(ep)
		if !ok {
			return CompiledGlob{}, false
		}
		allSimple = false
		allSuffix = false
		allExact = false
		subCompiled = append(subCompiled, CompiledGlob{
			globMatcher: globMatcher{kind: globKindSegments},
			segs:        segs,
		})
	}
	if len(subCompiled) == 0 {
		return CompiledGlob{}, false
	}
	if len(subCompiled) == 1 {
		only := subCompiled[0]
		only.literal = literal
		only.staticPrefix = staticPrefix
		only.staticPrefixes = prefixes
		only.maxDepth = maxDepth
		return only, true
	}
	if allSimple {
		if allSuffix || allExact {
			kind := globKindExactSet
			if allSuffix {
				kind = globKindSuffixSet
			}
			list := make([]string, len(sub))
			for i, m := range sub {
				list[i] = m.a
			}
			return CompiledGlob{
				globMatcher:    globMatcher{kind: kind},
				list:           list,
				literal:        literal,
				staticPrefix:   staticPrefix,
				staticPrefixes: prefixes,
				maxDepth:       maxDepth,
			}, true
		}
		return CompiledGlob{
			globMatcher:    globMatcher{kind: globKindMulti},
			sub:            sub,
			literal:        literal,
			staticPrefix:   staticPrefix,
			staticPrefixes: prefixes,
			maxDepth:       maxDepth,
		}, true
	}
	return CompiledGlob{
		globMatcher:    globMatcher{kind: globKindMultiCompiled},
		subCompiled:    subCompiled,
		literal:        literal,
		staticPrefix:   staticPrefix,
		staticPrefixes: prefixes,
		maxDepth:       maxDepth,
	}, true
}

func Compile(pattern string) CompiledGlob {
	pattern = NormalizePath(pattern)
	if pattern == "" || pattern == "*" || pattern == "**" || pattern == "**/*" {
		return CompiledGlob{globMatcher: globMatcher{kind: globKindMatchAll}}
	}
	literal, staticPrefix := analyzeGlobPrefix(pattern)
	maxDepth := computeGlobMaxDepth(pattern)

	if !strings.ContainsAny(pattern, "{}") {
		if strings.IndexByte(pattern, '?') < 0 {
			if m, ok := classifySimpleGlob(pattern); ok {
				if m.kind == globKindMatchAll {
					maxDepth = 0
				}
				return CompiledGlob{
					globMatcher:  m,
					literal:      literal,
					staticPrefix: staticPrefix,
					maxDepth:     maxDepth,
				}
			}
		}
	} else if expanded, ok := expandSimpleBraces(pattern, MaxBraceExpansion); ok {
		if g, ok := compileExpandedBraces(expanded, literal, staticPrefix, maxDepth); ok {
			return g
		}
	}

	if segs, ok := compileGlobSegments(pattern); ok {
		return CompiledGlob{
			globMatcher:  globMatcher{kind: globKindSegments},
			segs:         segs,
			literal:      literal,
			staticPrefix: staticPrefix,
			maxDepth:     maxDepth,
		}
	}

	compiled, err := compileGlobRegex(pattern)
	if err != nil {
		return CompiledGlob{}
	}
	return CompiledGlob{
		globMatcher:  globMatcher{kind: globKindRegex},
		re:           compiled,
		literal:      literal,
		staticPrefix: staticPrefix,
		maxDepth:     maxDepth,
	}
}

func (g CompiledGlob) MatchNormalized(relPath string) bool {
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
	case globKindMultiCompiled:
		for i := range g.subCompiled {
			if g.subCompiled[i].MatchNormalized(relPath) {
				return true
			}
		}
		return false
	case globKindSegments:
		return matchGlobSegments(g.segs, relPath)
	case globKindRegex:
		return g.re != nil && g.re.MatchString(relPath)
	default:
		return g.globMatcher.matchNormalized(relPath)
	}
}

// CompiledGlobSet matches a path against a pre-compiled list of non-empty glob patterns,
// and tracks directory-level prune matchers for patterns matching all descendants of a directory.
type CompiledGlobSet struct {
	matchAll    bool
	matchers    []CompiledGlob
	dirMatchAll bool
	dirMatchers []CompiledGlob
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

func CompileSet(patterns []string) CompiledGlobSet {
	var set CompiledGlobSet
	for _, p := range patterns {
		if p == "" {
			continue
		}
		g := Compile(p)
		if g.kind == globKindMatchAll {
			return CompiledGlobSet{matchAll: true}
		}
		if g.kind != globKindNone {
			set.matchers = append(set.matchers, g)
		}
		norm := NormalizePath(p)
		if dirPat := extractDirPrunePattern(norm); dirPat != "" {
			dg := Compile(dirPat)
			if dg.kind == globKindMatchAll {
				set.dirMatchAll = true
			} else if dg.kind != globKindNone {
				set.dirMatchers = append(set.dirMatchers, dg)
			}
		}
	}
	return set
}

func (s CompiledGlobSet) MatchNormalized(relPath string) bool {
	if s.matchAll {
		return true
	}
	for i := range s.matchers {
		if s.matchers[i].MatchNormalized(relPath) {
			return true
		}
	}
	return false
}

func (s CompiledGlobSet) HasDirPruning() bool {
	return s.matchAll || s.dirMatchAll || len(s.dirMatchers) > 0
}

func (s CompiledGlobSet) ShouldSkipDirNormalized(relDir string) bool {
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
		if s.dirMatchers[i].MatchNormalized(relDir) {
			return true
		}
	}
	return false
}

// IsRegex reports whether the compiled glob fell back to a regular expression.
func (g CompiledGlob) IsRegex() bool {
	return g.kind == globKindRegex || g.re != nil
}

// Literal returns the exact workspace-relative literal path if the pattern has no wildcards.
func (g CompiledGlob) Literal() string {
	return g.literal
}

// StaticPrefix returns the longest wildcard-free directory prefix for narrowing walks.
func (g CompiledGlob) StaticPrefix() string {
	return g.staticPrefix
}

// StaticPrefixes returns one or more non-overlapping wildcard-free directory
// prefixes that cover every match of the pattern (for example, "{cmd,internal}/**/*.go"
// returns ["cmd", "internal"]). Returns nil when matches may live at the repo root.
func (g CompiledGlob) StaticPrefixes() []string {
	if len(g.staticPrefixes) > 0 {
		return g.staticPrefixes
	}
	if g.staticPrefix != "" {
		return []string{g.staticPrefix}
	}
	return nil
}

// MaxDepth returns the maximum path depth matched by the pattern (0 if unbounded).
func (g CompiledGlob) MaxDepth() int {
	return g.maxDepth
}

// Matchers returns the compiled element matchers in the set.
func (s CompiledGlobSet) Matchers() []CompiledGlob {
	return s.matchers
}

// DirMatchers returns the compiled directory-prune matchers in the set.
func (s CompiledGlobSet) DirMatchers() []CompiledGlob {
	return s.dirMatchers
}

// MatchAll reports whether the set matches every path unconditionally.
func (s CompiledGlobSet) MatchAll() bool {
	return s.matchAll
}

// CompileExact returns a matcher that matches only the normalized literal path.
func CompileExact(normalizedPath string) CompiledGlob {
	return CompiledGlob{globMatcher: globMatcher{kind: globKindExact, a: normalizedPath}}
}

// CompileRegex exposes the reference regex compiler for parity testing.
func CompileRegex(pattern string) (*regexp.Regexp, error) {
	return compileGlobRegex(pattern)
}

// ExtractDirPrunePattern extracts a directory-level prune pattern when a normalized
// glob matches all descendants beneath a directory prefix.
func ExtractDirPrunePattern(normPattern string) string {
	return extractDirPrunePattern(normPattern)
}
