package main

import (
	"bytes"
	"regexp"
	"regexp/syntax"
	"strings"
)

var newlineByteSlice = []byte{'\n'}

// grepMatcher precomputes literal-prefix metadata for a compiled regexp and
// scans single-line slices from a file buffer without mutating state, making it
// safe for concurrent use across parallel scan workers.
type grepMatcher struct {
	re           *regexp.Regexp
	prefix       []byte
	complete     bool
	impossible   bool
	wordBoundary bool
	skipComments bool
}

// isASCIIWordByte reports whether b is an ASCII word byte ([0-9A-Za-z_]),
// matching Go regexp (RE2) \b word-character semantics.
func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// isCommentOnlyLine reports whether lineBytes is empty/whitespace-only or
// begins (after leading whitespace) with a common comment prefix (#, *, //, /*).
// It scans only from the start of the line for ASCII whitespace and falls back
// to bytes.TrimSpace only when a leading non-ASCII byte (>= 0x80) is seen.
func isCommentOnlyLine(lineBytes []byte) bool {
	i := 0
	for i < len(lineBytes) {
		b := lineBytes[i]
		if b == ' ' || (b >= '\t' && b <= '\r') {
			i++
			continue
		}
		var rem []byte
		if b >= 0x80 {
			rem = bytes.TrimSpace(lineBytes[i:])
			if len(rem) == 0 {
				return true
			}
		} else {
			rem = lineBytes[i:]
		}
		return rem[0] == '#' || rem[0] == '*' ||
			(len(rem) >= 2 && rem[0] == '/' && (rem[1] == '/' || rem[1] == '*'))
	}
	return true
}

// isPureLiteralSyntax reports whether r matches only an unanchored,
// case-sensitive literal sequence with no zero-width assertions (such as ^, $,
// or \b). Go's (*regexp.Regexp).LiteralPrefix can return complete=true for
// anchored literals like "^foo$" or `\bfoo\b`, which still require re.Match
// verification on candidate lines.
func isPureLiteralSyntax(r *syntax.Regexp) bool {
	switch r.Op {
	case syntax.OpLiteral:
		return r.Flags&syntax.FoldCase == 0
	case syntax.OpConcat, syntax.OpCapture:
		for _, sub := range r.Sub {
			if !isPureLiteralSyntax(sub) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isPureLiteralRegexp(expr string) bool {
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return false
	}
	return isPureLiteralSyntax(parsed)
}

// extractRequiredLiteralSyntax returns the longest required case-sensitive
// single-line literal substring from a parsed regexp AST. It only inspects
// direct literals, capturing groups, and top-level concatenations, never
// descending into optional, repeated, or alternation subexpressions.
func extractRequiredLiteralSyntax(r *syntax.Regexp) string {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 || len(r.Rune) == 0 {
			return ""
		}
		s := string(r.Rune)
		if strings.IndexByte(s, '\n') >= 0 {
			return ""
		}
		return s
	case syntax.OpCapture:
		if len(r.Sub) == 1 {
			return extractRequiredLiteralSyntax(r.Sub[0])
		}
		return ""
	case syntax.OpConcat:
		best := ""
		for _, sub := range r.Sub {
			if lit := extractRequiredLiteralSyntax(sub); len(lit) > len(best) {
				best = lit
			}
		}
		return best
	default:
		return ""
	}
}

// appendPureLiteralSyntax appends the exact case-sensitive, single-line literal
// bytes of r to b if r consists solely of case-sensitive literals, captures,
// and concatenations.
func appendPureLiteralSyntax(r *syntax.Regexp, b *strings.Builder) bool {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 {
			return false
		}
		for _, ru := range r.Rune {
			if ru == '\n' {
				return false
			}
			b.WriteRune(ru)
		}
		return true
	case syntax.OpConcat, syntax.OpCapture:
		for _, sub := range r.Sub {
			if !appendPureLiteralSyntax(sub, b) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// extractWordBoundaryLiteralSyntax reports whether r is strictly a
// \b<literal>\b pattern (optionally wrapped in capturing groups) where
// <literal> is a non-empty, single-line, case-sensitive literal sequence.
func extractWordBoundaryLiteralSyntax(r *syntax.Regexp) (string, bool) {
	for r.Op == syntax.OpCapture && len(r.Sub) == 1 {
		r = r.Sub[0]
	}
	if r.Op != syntax.OpConcat || len(r.Sub) < 3 {
		return "", false
	}
	if r.Sub[0].Op != syntax.OpWordBoundary || r.Sub[len(r.Sub)-1].Op != syntax.OpWordBoundary {
		return "", false
	}
	var b strings.Builder
	for _, sub := range r.Sub[1 : len(r.Sub)-1] {
		if !appendPureLiteralSyntax(sub, &b) {
			return "", false
		}
	}
	if b.Len() == 0 {
		return "", false
	}
	return b.String(), true
}

// newWordBoundaryMatcher builds a grepMatcher that matches symbol as an ASCII
// word-boundary literal (\b<symbol>\b) using direct byte scanning without
// compiling a regular expression.
func newWordBoundaryMatcher(symbol string) grepMatcher {
	if symbol == "" {
		return newGrepMatcher(regexp.MustCompile(`\b\b`))
	}
	if strings.IndexByte(symbol, '\n') >= 0 {
		return grepMatcher{impossible: true}
	}
	return grepMatcher{
		prefix:       []byte(symbol),
		wordBoundary: true,
	}
}

// newGrepMatcher builds a grepMatcher from re by computing re.LiteralPrefix() once.
// When re.LiteralPrefix() is empty (for example `\bfoo\b`), it first checks for
// a strict `\b<literal>\b` pattern (enabling direct byte-level word-boundary
// scanning while keeping complete=false), and otherwise falls back to
// extracting a required case-sensitive literal substring from top-level
// concatenations verified with re.Match.
func newGrepMatcher(re *regexp.Regexp) grepMatcher {
	prefix, complete := re.LiteralPrefix()
	if prefix == "" {
		if parsed, err := syntax.Parse(re.String(), syntax.Perl); err == nil {
			if lit, ok := extractWordBoundaryLiteralSyntax(parsed); ok {
				return grepMatcher{
					re:           re,
					prefix:       []byte(lit),
					complete:     false,
					wordBoundary: true,
				}
			}
			if lit := extractRequiredLiteralSyntax(parsed); lit != "" {
				return grepMatcher{
					re:       re,
					prefix:   []byte(lit),
					complete: false,
				}
			}
		}
		return grepMatcher{re: re}
	}
	if strings.IndexByte(prefix, '\n') >= 0 {
		return grepMatcher{re: re, impossible: true}
	}
	if complete {
		complete = isPureLiteralRegexp(re.String())
	}
	return grepMatcher{
		re:       re,
		prefix:   []byte(prefix),
		complete: complete,
	}
}

// matchWordBoundary reports whether m.prefix occurs in lineBytes (starting at
// or after firstHit, where lineBytes[firstHit:] begins with m.prefix) with
// ASCII word boundaries (\b) on both sides.
func (m grepMatcher) matchWordBoundary(lineBytes []byte, firstHit int) bool {
	pLen := len(m.prefix)
	firstWord := isASCIIWordByte(m.prefix[0])
	lastWord := isASCIIWordByte(m.prefix[pLen-1])

	idx := firstHit
	for {
		prevWord := idx > 0 && isASCIIWordByte(lineBytes[idx-1])
		end := idx + pLen
		nextWord := end < len(lineBytes) && isASCIIWordByte(lineBytes[end])
		if prevWord != firstWord && lastWord != nextWord {
			return true
		}
		next := idx + 1
		if next+pLen > len(lineBytes) {
			return false
		}
		rel := bytes.Index(lineBytes[next:], m.prefix)
		if rel < 0 {
			return false
		}
		idx = next + rel
	}
}

// scanLines invokes fn(lineNum, lineBytes) for each matching 1-based line in
// data. Returning false from fn stops scanning immediately.
//
// When the regexp has a non-empty literal prefix without '\n', scanLines uses
// bytes.Index to skip non-matching buffers in a single pass and jump directly
// between candidate lines. When the prefix is empty, it falls back to the
// per-line re.Match loop without calling whole-buffer re.Match(data).
func (m grepMatcher) scanLines(data []byte, fn func(lineNum int, lineBytes []byte) bool) {
	if m.impossible {
		return
	}
	if len(m.prefix) == 0 {
		lineNum := 1
		rem := data
		for {
			nl := bytes.IndexByte(rem, '\n')
			var lineBytes []byte
			if nl >= 0 {
				lineBytes = rem[:nl]
			} else {
				lineBytes = rem
			}
			if (!m.skipComments || !isCommentOnlyLine(lineBytes)) && m.re.Match(lineBytes) {
				if !fn(lineNum, lineBytes) {
					return
				}
			}
			if nl < 0 {
				return
			}
			rem = rem[nl+1:]
			lineNum++
		}
	}

	pos := 0
	lineNum := 1
	for pos < len(data) {
		rel := bytes.Index(data[pos:], m.prefix)
		if rel < 0 {
			return
		}
		hit := pos + rel
		lineStart := pos
		if prevNL := bytes.LastIndexByte(data[pos:hit], '\n'); prevNL >= 0 {
			lineNum += bytes.Count(data[pos:pos+prevNL+1], newlineByteSlice)
			lineStart = pos + prevNL + 1
		}
		afterPrefix := hit + len(m.prefix)
		lineEnd := len(data)
		nextPos := len(data)
		if nextNL := bytes.IndexByte(data[afterPrefix:], '\n'); nextNL >= 0 {
			lineEnd = afterPrefix + nextNL
			nextPos = lineEnd + 1
		}
		lineBytes := data[lineStart:lineEnd]
		if !m.skipComments || !isCommentOnlyLine(lineBytes) {
			matched := m.complete
			if !matched {
				if m.wordBoundary {
					matched = m.matchWordBoundary(lineBytes, hit-lineStart)
				} else {
					matched = m.re.Match(lineBytes)
				}
			}
			if matched {
				if !fn(lineNum, lineBytes) {
					return
				}
			}
		}
		if nextPos >= len(data) {
			return
		}
		pos = nextPos
		lineNum++
	}
}
