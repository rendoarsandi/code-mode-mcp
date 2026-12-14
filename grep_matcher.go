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
	re         *regexp.Regexp
	prefix     []byte
	complete   bool
	impossible bool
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

func extractRequiredLiteral(expr string) string {
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return ""
	}
	return extractRequiredLiteralSyntax(parsed)
}

// newGrepMatcher builds a grepMatcher from re by computing re.LiteralPrefix() once.
// When re.LiteralPrefix() is empty (for example `\bfoo\b`), it falls back to
// extracting a required case-sensitive literal substring from top-level
// concatenations while keeping complete=false so scanLines always verifies
// candidate lines with re.Match.
func newGrepMatcher(re *regexp.Regexp) grepMatcher {
	prefix, complete := re.LiteralPrefix()
	if prefix == "" {
		if lit := extractRequiredLiteral(re.String()); lit != "" {
			return grepMatcher{
				re:       re,
				prefix:   []byte(lit),
				complete: false,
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
			if m.re.Match(lineBytes) {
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
		if m.complete || m.re.Match(lineBytes) {
			if !fn(lineNum, lineBytes) {
				return
			}
		}
		if nextPos >= len(data) {
			return
		}
		pos = nextPos
		lineNum++
	}
}
