package main

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPrefilterLiterals = 16
	swarLo               = uint64(0x0101010101010101)
	swarHi               = uint64(0x8080808080808080)
	swarFoldMask         = uint64(0x2020202020202020)
)

var newlineByteSlice = []byte{'\n'}

// prefilterLiteral represents an immutable required literal candidate for
// prefiltering buffers before invoking re.Match on candidate lines.
// When foldCase is true, needle is lowercase ASCII with at least one 'a'..'z'
// byte, anchor is the index of either a case-invariant byte in needle
// (preferred, for single-byte SIMD scanning) or the rarest ASCII letter in
// needle when every byte is an ASCII letter (for single-pass SWAR scanning),
// and secondaryAnchor is a second rare byte index distinct from anchor (when
// len(needle) >= 2) used to filter candidate hits before equalFoldASCII.
// When foldCase is false, anchor is the rarest byte index selected by
// selectExactAnchor for single-byte SIMD scanning in indexExactAnchored.
type prefilterLiteral struct {
	needle          []byte
	foldCase        bool
	anchor          int
	secondaryAnchor int
}

// grepMatcher precomputes literal-prefix metadata for a compiled regexp and
// scans single-line slices from a file buffer without mutating state, making it
// safe for concurrent use across parallel scan workers.
type grepMatcher struct {
	re           *regexp.Regexp
	prefix       []byte
	prefixAnchor int
	prefilter    []prefilterLiteral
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

// isASCIIOnlyFoldRune reports whether r is a single-line ASCII rune whose
// entire unicode.SimpleFold equivalence class stays within ASCII. This
// excludes '\n', non-ASCII runes, and ASCII letters whose Unicode fold orbits
// include non-ASCII code points ('k'/'K' -> U+212A, 's'/'S' -> U+017F).
func isASCIIOnlyFoldRune(r rune) bool {
	if r < 0 || r >= utf8.RuneSelf || r == '\n' {
		return false
	}
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// asciiLetterFreqRank ranks lowercase ASCII letters ('a'..'z') by approximate
// frequency in English/code text (0 = rarest, 25 = most common). Used to pick
// the rarest letter anchor for all-letter case-insensitive prefilter literals.
var asciiLetterFreqRank = [26]uint8{
	23, // a
	6,  // b
	14, // c
	15, // d
	25, // e
	11, // f
	9,  // g
	17, // h
	21, // i
	2,  // j
	4,  // k
	16, // l
	12, // m
	20, // n
	22, // o
	10, // p
	1,  // q
	18, // r
	19, // s
	24, // t
	13, // u
	5,  // v
	8,  // w
	3,  // x
	7,  // y
	0,  // z
}

// exactByteFreqRank ranks all 256 byte values by approximate frequency in
// source code and ASCII text (0 = rarest, 255 = most common).
// Non-ASCII bytes (0x80..0xFF) default to 0 (rarest), followed by control
// bytes, symbols/punctuation, uppercase letters, digits, rare lowercase
// letters, common lowercase letters, and whitespace last.
var exactByteFreqRank = [256]uint8{
	// Control bytes (excluding \t, \n, \r).
	0x00: 1, 0x01: 1, 0x02: 1, 0x03: 1, 0x04: 1, 0x05: 1, 0x06: 1, 0x07: 1,
	0x08: 1, 0x0B: 1, 0x0C: 1, 0x0E: 1, 0x0F: 1, 0x10: 1, 0x11: 1, 0x12: 1,
	0x13: 1, 0x14: 1, 0x15: 1, 0x16: 1, 0x17: 1, 0x18: 1, 0x19: 1, 0x1A: 1,
	0x1B: 1, 0x1C: 1, 0x1D: 1, 0x1E: 1, 0x1F: 1, 0x7F: 1,

	// Symbols and punctuation (rarest to most common in code).
	'~': 10, '`': 11, '@': 12, '^': 13, '$': 14, '?': 15, '\\': 16, '|': 17,
	'%': 18, '!': 19, '&': 20, '#': 21, '+': 22, '<': 23, '>': 24, '\'': 25,
	'[': 26, ']': 27, ';': 28, '*': 30, '-': 31, ':': 32, '{': 33,
	'}': 34, '"': 35, '/': 36, '=': 37, ',': 38, '(': 39, ')': 40, '.': 41,

	// Uppercase ASCII letters (mirroring asciiLetterFreqRank + 50).
	'Z': 50, 'Q': 51, 'J': 52, 'X': 53, 'K': 54, 'V': 55, 'B': 56, 'Y': 57,
	'W': 58, 'G': 59, 'P': 60, 'F': 61, 'M': 62, 'U': 63, 'C': 64, 'D': 65,
	'L': 66, 'H': 67, 'R': 68, 'S': 69, 'N': 70, 'I': 71, 'O': 72, 'A': 73,
	'T': 74, 'E': 75,

	// ASCII digits.
	'9': 80, '8': 81, '7': 82, '6': 83, '5': 84, '4': 85, '3': 86, '2': 87,
	'1': 88, '0': 89,

	// Lowercase ASCII letters (mirroring asciiLetterFreqRank + 100).
	'z': 100, 'q': 101, 'j': 102, 'x': 103, 'k': 104, 'v': 105, 'b': 106, 'y': 107,
	'w': 108, 'g': 109, 'p': 110, 'f': 111, 'm': 112, 'u': 113, 'c': 114, 'd': 115,
	'l': 116, 'h': 117, 'r': 118, 's': 119, 'n': 120, 'i': 121, 'o': 122, 'a': 123,
	't': 124, 'e': 125, '_': 126,

	// Whitespace (most common).
	'\r': 250, '\t': 252, '\n': 254, ' ': 255,
}

// selectExactAnchor returns the earliest index of the rarest byte in needle
// according to exactByteFreqRank. For empty or 1-byte needles it returns 0.
func selectExactAnchor(needle []byte) int {
	if len(needle) <= 1 {
		return 0
	}
	bestIdx := 0
	bestRank := exactByteFreqRank[needle[0]]
	if bestRank == 0 {
		return 0
	}
	for i := 1; i < len(needle); i++ {
		if rank := exactByteFreqRank[needle[i]]; rank < bestRank {
			bestRank = rank
			bestIdx = i
			if bestRank == 0 {
				break
			}
		}
	}
	return bestIdx
}

// selectFoldSecondaryAnchor returns the rarest byte index in lower distinct
// from anchor, preferring a byte value different from lower[anchor] when one
// exists. For needles of length <= 1 it returns anchor.
func selectFoldSecondaryAnchor(lower []byte, anchor int) int {
	if len(lower) <= 1 {
		return anchor
	}
	anchorByte := lower[anchor]
	bestDiffIdx := -1
	bestDiffRank := uint8(255)
	bestSameIdx := -1
	for i, b := range lower {
		if i == anchor {
			continue
		}
		if b == anchorByte {
			if bestSameIdx < 0 {
				bestSameIdx = i
			}
			continue
		}
		rank := exactByteFreqRank[b]
		if bestDiffIdx < 0 || rank < bestDiffRank {
			bestDiffRank = rank
			bestDiffIdx = i
		}
	}
	if bestDiffIdx >= 0 {
		return bestDiffIdx
	}
	return bestSameIdx
}

// makeFoldCasePrefilterLiteral builds a prefilterLiteral from a non-empty
// lowercase ASCII byte slice. If the slice contains no ASCII letters, foldCase
// is cleared so scanning can use indexExactAnchored with a rare-byte anchor.
func makeFoldCasePrefilterLiteral(lower []byte) prefilterLiteral {
	hasLetter := false
	anchor := -1
	rarestLetterIdx := -1
	rarestRank := uint8(255)
	for i, b := range lower {
		if b >= 'a' && b <= 'z' {
			hasLetter = true
			if rank := asciiLetterFreqRank[b-'a']; rank < rarestRank {
				rarestRank = rank
				rarestLetterIdx = i
			}
			continue
		}
		// Prefer a non-whitespace case-invariant byte as the SIMD anchor.
		if anchor < 0 || (lower[anchor] == ' ' || lower[anchor] == '\t') {
			anchor = i
		}
	}
	if !hasLetter {
		return prefilterLiteral{needle: lower, foldCase: false, anchor: selectExactAnchor(lower)}
	}
	if anchor < 0 {
		anchor = rarestLetterIdx
	}
	return prefilterLiteral{
		needle:          lower,
		foldCase:        true,
		anchor:          anchor,
		secondaryAnchor: selectFoldSecondaryAnchor(lower, anchor),
	}
}

// extractFoldCaseASCIILiteral splits a FoldCase literal rune slice at '\n' and
// any rune whose SimpleFold orbit leaves ASCII, returning the longest lowercase
// ASCII run.
func extractFoldCaseASCIILiteral(runes []rune) (prefilterLiteral, bool) {
	bestStart, bestLen := 0, 0
	curStart := 0
	for i, ru := range runes {
		if !isASCIIOnlyFoldRune(ru) {
			if i-curStart > bestLen {
				bestStart = curStart
				bestLen = i - curStart
			}
			curStart = i + 1
		}
	}
	if len(runes)-curStart > bestLen {
		bestStart = curStart
		bestLen = len(runes) - curStart
	}
	if bestLen == 0 {
		return prefilterLiteral{}, false
	}
	lower := make([]byte, bestLen)
	for i, ru := range runes[bestStart : bestStart+bestLen] {
		b := byte(ru)
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		lower[i] = b
	}
	return makeFoldCasePrefilterLiteral(lower), true
}

// prefilterBetter reports whether candidate is a better prefilter than current.
// It prefers any multi-byte prefilter (minimum needle length >= 2) over a
// 1-byte prefilter, then fewer literals, then longer minimum needle length,
// then fewer fold-case entries, then larger total needle length.
func prefilterBetter(candidate, current []prefilterLiteral) bool {
	if len(candidate) == 0 {
		return false
	}
	if len(current) == 0 {
		return true
	}
	candMin, candFold, candTotal := prefilterStats(candidate)
	curMin, curFold, curTotal := prefilterStats(current)
	candMulti := candMin >= 2
	curMulti := curMin >= 2
	if candMulti != curMulti {
		return candMulti
	}
	if len(candidate) != len(current) {
		return len(candidate) < len(current)
	}
	if candMin != curMin {
		return candMin > curMin
	}
	if candFold != curFold {
		return candFold < curFold
	}
	return candTotal > curTotal
}

func prefilterStats(lits []prefilterLiteral) (minLen, foldCount, totalLen int) {
	minLen = len(lits[0].needle)
	for _, lit := range lits {
		n := len(lit.needle)
		minLen = min(minLen, n)
		if lit.foldCase {
			foldCount++
		}
		totalLen += n
	}
	return minLen, foldCount, totalLen
}

// extractPrefilterSyntax returns a bounded set of required single-line literals
// (supporting ASCII case-folded literals and bounded alternations) from a
// parsed regexp AST. It returns nil if any required branch has no safe literal
// or if the alternation exceeds maxPrefilterLiterals.
func extractPrefilterSyntax(r *syntax.Regexp) []prefilterLiteral {
	switch r.Op {
	case syntax.OpLiteral:
		if len(r.Rune) == 0 {
			return nil
		}
		if r.Flags&syntax.FoldCase != 0 {
			lit, ok := extractFoldCaseASCIILiteral(r.Rune)
			if !ok {
				return nil
			}
			return []prefilterLiteral{lit}
		}
		s := string(r.Rune)
		if strings.IndexByte(s, '\n') >= 0 {
			return nil
		}
		needle := []byte(s)
		return []prefilterLiteral{{needle: needle, foldCase: false, anchor: selectExactAnchor(needle)}}
	case syntax.OpCapture, syntax.OpPlus:
		if len(r.Sub) == 1 {
			return extractPrefilterSyntax(r.Sub[0])
		}
		return nil
	case syntax.OpRepeat:
		if r.Min >= 1 && len(r.Sub) == 1 {
			return extractPrefilterSyntax(r.Sub[0])
		}
		return nil
	case syntax.OpConcat:
		var best []prefilterLiteral
		for _, sub := range r.Sub {
			if cand := extractPrefilterSyntax(sub); len(cand) > 0 && prefilterBetter(cand, best) {
				best = cand
			}
		}
		return best
	case syntax.OpAlternate:
		if len(r.Sub) == 0 || len(r.Sub) > maxPrefilterLiterals {
			return nil
		}
		out := make([]prefilterLiteral, 0, len(r.Sub))
		for _, sub := range r.Sub {
			branchLits := extractPrefilterSyntax(sub)
			if len(branchLits) == 0 {
				return nil
			}
			for _, lit := range branchLits {
				dup := false
				for _, existing := range out {
					if existing.foldCase == lit.foldCase && bytes.Equal(existing.needle, lit.needle) {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
				out = append(out, lit)
				if len(out) > maxPrefilterLiterals {
					return nil
				}
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	default:
		return nil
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
	prefix := []byte(symbol)
	return grepMatcher{
		prefix:       prefix,
		prefixAnchor: selectExactAnchor(prefix),
		wordBoundary: true,
	}
}

// newGrepMatcher builds a grepMatcher from re by computing re.LiteralPrefix()
// once and, for all non-complete patterns, parsing re.String() once with
// syntax.Parse to select the strongest single-line literal prefilter.
//
// If re.LiteralPrefix() contains '\n', the matcher is marked impossible
// immediately. Pure unanchored literals keep the complete=true fast path.
// Otherwise, re.LiteralPrefix() serves as the exact single-literal baseline and
// is upgraded whenever AST extraction finds a strictly longer exact required
// literal (including from OpPlus/OpRepeat), or when extractPrefilterSyntax
// produces a prefilter that beats the exact baseline under prefilterBetter
// (including multi-byte alternations overriding a 1-byte exact literal, or a
// strictly longer single ASCII case-folded literal). Multi-byte exact baselines
// continue to outrank multi-literal alternations.
// extractCompletePrefilterSyntax returns a complete set of single-line
// prefilter literals when r is strictly equivalent to matching any of those
// literals (exact-case or ASCII-only fold-case) anywhere on a line, allowing
// scanLines to skip RE2 verification on prefilter hits.
func extractCompletePrefilterSyntax(r *syntax.Regexp) ([]prefilterLiteral, bool) {
	switch r.Op {
	case syntax.OpLiteral:
		if len(r.Rune) == 0 {
			return nil, false
		}
		if r.Flags&syntax.FoldCase != 0 {
			lit, ok := extractFoldCaseASCIILiteral(r.Rune)
			if !ok || len(lit.needle) != len(r.Rune) {
				return nil, false
			}
			return []prefilterLiteral{lit}, true
		}
		s := string(r.Rune)
		if strings.IndexByte(s, '\n') >= 0 {
			return nil, false
		}
		needle := []byte(s)
		return []prefilterLiteral{{needle: needle, foldCase: false, anchor: selectExactAnchor(needle)}}, true
	case syntax.OpCapture:
		if len(r.Sub) == 1 {
			return extractCompletePrefilterSyntax(r.Sub[0])
		}
		return nil, false
	case syntax.OpConcat:
		if len(r.Sub) == 0 {
			return nil, false
		}
		if len(r.Sub) == 1 {
			return extractCompletePrefilterSyntax(r.Sub[0])
		}
		var combined []byte
		foldSet := false
		foldCase := false
		for _, sub := range r.Sub {
			subLits, ok := extractCompletePrefilterSyntax(sub)
			if !ok || len(subLits) != 1 {
				return nil, false
			}
			if !foldSet {
				foldCase = subLits[0].foldCase
				foldSet = true
			} else if subLits[0].foldCase != foldCase {
				return nil, false
			}
			combined = append(combined, subLits[0].needle...)
		}
		if len(combined) == 0 {
			return nil, false
		}
		if foldCase {
			return []prefilterLiteral{makeFoldCasePrefilterLiteral(combined)}, true
		}
		return []prefilterLiteral{{needle: combined, foldCase: false, anchor: selectExactAnchor(combined)}}, true
	case syntax.OpAlternate:
		if len(r.Sub) == 0 || len(r.Sub) > maxPrefilterLiterals {
			return nil, false
		}
		out := make([]prefilterLiteral, 0, len(r.Sub))
		for _, sub := range r.Sub {
			branchLits, ok := extractCompletePrefilterSyntax(sub)
			if !ok || len(branchLits) == 0 {
				return nil, false
			}
			for _, lit := range branchLits {
				dup := false
				for _, existing := range out {
					if existing.foldCase == lit.foldCase && bytes.Equal(existing.needle, lit.needle) {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
				out = append(out, lit)
				if len(out) > maxPrefilterLiterals {
					return nil, false
				}
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	default:
		return nil, false
	}
}

func newGrepMatcher(re *regexp.Regexp) grepMatcher {
	prefix, complete := re.LiteralPrefix()
	if strings.IndexByte(prefix, '\n') >= 0 {
		return grepMatcher{re: re, impossible: true}
	}

	parsed, parseErr := syntax.Parse(re.String(), syntax.Perl)
	if complete {
		if prefix != "" && parseErr == nil && isPureLiteralSyntax(parsed) {
			prefixBytes := []byte(prefix)
			return grepMatcher{
				re:           re,
				prefix:       prefixBytes,
				prefixAnchor: selectExactAnchor(prefixBytes),
				complete:     true,
			}
		}
		complete = false
	}

	if parseErr == nil {
		if completePrefilter, ok := extractCompletePrefilterSyntax(parsed); ok && len(completePrefilter) > 0 {
			if len(completePrefilter) == 1 && !completePrefilter[0].foldCase {
				prefixBytes := completePrefilter[0].needle
				return grepMatcher{
					re:           re,
					prefix:       prefixBytes,
					prefixAnchor: completePrefilter[0].anchor,
					complete:     true,
				}
			}
			return grepMatcher{
				re:        re,
				prefilter: completePrefilter,
				complete:  true,
			}
		}
	}

	bestExact := prefix
	if parseErr == nil {
		if prefix == "" {
			if lit, ok := extractWordBoundaryLiteralSyntax(parsed); ok {
				prefixBytes := []byte(lit)
				return grepMatcher{
					re:           re,
					prefix:       prefixBytes,
					prefixAnchor: selectExactAnchor(prefixBytes),
					complete:     false,
					wordBoundary: true,
				}
			}
		}

		if lit := extractRequiredLiteralSyntax(parsed); len(lit) > len(bestExact) {
			bestExact = lit
		}

		if prefilter := extractPrefilterSyntax(parsed); len(prefilter) > 0 {
			if bestExact == "" {
				return grepMatcher{
					re:        re,
					prefilter: prefilter,
				}
			}
			exactCandidate := []prefilterLiteral{{needle: []byte(bestExact)}}
			if prefilterBetter(prefilter, exactCandidate) {
				if len(prefilter) == 1 && !prefilter[0].foldCase {
					bestExact = string(prefilter[0].needle)
				} else {
					return grepMatcher{
						re:        re,
						prefilter: prefilter,
					}
				}
			}
		}
	}
	if bestExact != "" {
		prefixBytes := []byte(bestExact)
		return grepMatcher{
			re:           re,
			prefix:       prefixBytes,
			prefixAnchor: selectExactAnchor(prefixBytes),
			complete:     false,
		}
	}
	return grepMatcher{re: re}
}

// equalFoldASCII reports whether a equals lowerNeedle under ASCII-only case
// folding. lowerNeedle must already be lowercased ASCII and len(a) == len(lowerNeedle).
func equalFoldASCII(a, lowerNeedle []byte) bool {
	for i, c := range lowerNeedle {
		b := a[i]
		if c >= 'a' && c <= 'z' {
			if b|0x20 != c {
				return false
			}
		} else if b != c {
			return false
		}
	}
	return true
}

// indexFoldASCII returns the index of the first ASCII case-folded occurrence of
// lowerNeedle in data, or -1 if not found. It selects a secondary anchor
// distinct from anchor and delegates to indexFoldASCIIAnchored.
func indexFoldASCII(data, lowerNeedle []byte, anchor int) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if anchor < 0 || anchor >= n {
		anchor = 0
	}
	return indexFoldASCIIAnchored(data, lowerNeedle, anchor, selectFoldSecondaryAnchor(lowerNeedle, anchor))
}

// indexFoldASCIIAnchored returns the index of the first ASCII case-folded
// occurrence of lowerNeedle in data, or -1 if not found. When lowerNeedle[anchor]
// is case-invariant, it scans with bytes.IndexByte and verifies secondaryAnchor
// before equalFoldASCII. When lowerNeedle[anchor] is an ASCII letter ('a'..'z'),
// it scans 8 bytes per step in a single SWAR pass, intersecting with the
// aligned secondaryAnchor word when len(lowerNeedle) >= 2 before verifying
// candidate offsets in ascending order.
func indexFoldASCIIAnchored(data, lowerNeedle []byte, anchor, secondaryAnchor int) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if len(data) < n {
		return -1
	}
	if anchor < 0 || anchor >= n {
		anchor = 0
	}
	if n >= 2 && (secondaryAnchor < 0 || secondaryAnchor >= n || secondaryAnchor == anchor) {
		secondaryAnchor = selectFoldSecondaryAnchor(lowerNeedle, anchor)
	}
	limit := len(data) - n
	target := lowerNeedle[anchor]
	if target < 'a' || target > 'z' {
		if n == 1 {
			return bytes.IndexByte(data, target)
		}
		target2 := lowerNeedle[secondaryAnchor]
		var foldByte2 byte
		if target2 >= 'a' && target2 <= 'z' {
			foldByte2 = 0x20
		}
		for pos := 0; pos <= limit; {
			rel := bytes.IndexByte(data[pos+anchor:limit+anchor+1], target)
			if rel < 0 {
				return -1
			}
			idx := pos + rel
			if data[idx+secondaryAnchor]|foldByte2 == target2 && equalFoldASCII(data[idx:idx+n], lowerNeedle) {
				return idx
			}
			pos = idx + 1
		}
		return -1
	}

	if n == 1 {
		return indexFoldASCIISWAR1(data, target)
	}
	return indexFoldASCIISWAR(data, lowerNeedle, anchor, secondaryAnchor)
}

func indexFoldASCIISWAR1(data []byte, target byte) int {
	targetMask := uint64(target) * swarLo
	p := data
	for len(p) >= 32 {
		x0 := (binary.LittleEndian.Uint64(p[0:8]) | swarFoldMask) ^ targetMask
		x1 := (binary.LittleEndian.Uint64(p[8:16]) | swarFoldMask) ^ targetMask
		x2 := (binary.LittleEndian.Uint64(p[16:24]) | swarFoldMask) ^ targetMask
		x3 := (binary.LittleEndian.Uint64(p[24:32]) | swarFoldMask) ^ targetMask
		any := ((x0 - swarLo) & ^x0) | ((x1 - swarLo) & ^x1) | ((x2 - swarLo) & ^x2) | ((x3 - swarLo) & ^x3)
		if any&swarHi != 0 {
			pos := len(data) - len(p)
			if m := (x0 - swarLo) & ^x0 & swarHi; m != 0 {
				return pos + (bits.TrailingZeros64(m) >> 3)
			}
			if m := (x1 - swarLo) & ^x1 & swarHi; m != 0 {
				return pos + 8 + (bits.TrailingZeros64(m) >> 3)
			}
			if m := (x2 - swarLo) & ^x2 & swarHi; m != 0 {
				return pos + 16 + (bits.TrailingZeros64(m) >> 3)
			}
			m := (x3 - swarLo) & ^x3 & swarHi
			return pos + 24 + (bits.TrailingZeros64(m) >> 3)
		}
		p = p[32:]
	}
	for len(p) >= 8 {
		x := (binary.LittleEndian.Uint64(p) | swarFoldMask) ^ targetMask
		if mask := (x - swarLo) & ^x & swarHi; mask != 0 {
			return (len(data) - len(p)) + (bits.TrailingZeros64(mask) >> 3)
		}
		p = p[8:]
	}
	pos := len(data) - len(p)
	for ; pos < len(data); pos++ {
		if data[pos]|0x20 == target {
			return pos
		}
	}
	return -1
}

func indexFoldASCIISWAR(data, lowerNeedle []byte, anchor, secondaryAnchor int) int {
	n := len(lowerNeedle)
	winLen := len(data) - n + 1
	target := lowerNeedle[anchor]
	targetMask := uint64(target) * swarLo

	target2 := lowerNeedle[secondaryAnchor]
	var foldMask2 uint64
	var foldByte2 byte
	if target2 >= 'a' && target2 <= 'z' {
		foldMask2 = swarFoldMask
		foldByte2 = 0x20
	}
	targetMask2 := uint64(target2) * swarLo

	p := data[anchor : anchor+winLen]
	secondary := data[secondaryAnchor : secondaryAnchor+winLen]

	for len(p) >= 32 {
		x0 := (binary.LittleEndian.Uint64(p[0:8]) | swarFoldMask) ^ targetMask
		m0 := (x0 - swarLo) & ^x0
		x1 := (binary.LittleEndian.Uint64(p[8:16]) | swarFoldMask) ^ targetMask
		m1 := (x1 - swarLo) & ^x1
		x2 := (binary.LittleEndian.Uint64(p[16:24]) | swarFoldMask) ^ targetMask
		m2 := (x2 - swarLo) & ^x2
		x3 := (binary.LittleEndian.Uint64(p[24:32]) | swarFoldMask) ^ targetMask
		m3 := (x3 - swarLo) & ^x3
		if (m0|m1|m2|m3)&swarHi != 0 {
			pos := winLen - len(p)
			s := secondary[pos : pos+32]
			if m := m0 & swarHi; m != 0 {
				y := (binary.LittleEndian.Uint64(s[0:8]) | foldMask2) ^ targetMask2
				for m &= (y - swarLo) & ^y; m != 0; m &= m - 1 {
					idx := pos + (bits.TrailingZeros64(m) >> 3)
					if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
						return idx
					}
				}
			}
			if m := m1 & swarHi; m != 0 {
				y := (binary.LittleEndian.Uint64(s[8:16]) | foldMask2) ^ targetMask2
				for m &= (y - swarLo) & ^y; m != 0; m &= m - 1 {
					idx := pos + 8 + (bits.TrailingZeros64(m) >> 3)
					if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
						return idx
					}
				}
			}
			if m := m2 & swarHi; m != 0 {
				y := (binary.LittleEndian.Uint64(s[16:24]) | foldMask2) ^ targetMask2
				for m &= (y - swarLo) & ^y; m != 0; m &= m - 1 {
					idx := pos + 16 + (bits.TrailingZeros64(m) >> 3)
					if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
						return idx
					}
				}
			}
			if m := m3 & swarHi; m != 0 {
				y := (binary.LittleEndian.Uint64(s[24:32]) | foldMask2) ^ targetMask2
				for m &= (y - swarLo) & ^y; m != 0; m &= m - 1 {
					idx := pos + 24 + (bits.TrailingZeros64(m) >> 3)
					if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
						return idx
					}
				}
			}
		}
		p = p[32:]
	}
	for len(p) >= 8 {
		x := (binary.LittleEndian.Uint64(p) | swarFoldMask) ^ targetMask
		if mask := (x - swarLo) & ^x & swarHi; mask != 0 {
			pos := winLen - len(p)
			y := (binary.LittleEndian.Uint64(secondary[pos:pos+8]) | foldMask2) ^ targetMask2
			for m := mask & (y - swarLo) & ^y; m != 0; m &= m - 1 {
				idx := pos + (bits.TrailingZeros64(m) >> 3)
				if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
					return idx
				}
			}
		}
		p = p[8:]
	}
	pos := winLen - len(p)
	for i := 0; i < len(p); i++ {
		if p[i]|0x20 == target && secondary[pos+i]|foldByte2 == target2 && equalFoldASCII(data[pos+i:pos+i+n], lowerNeedle) {
			return pos + i
		}
	}
	return -1
}

// indexExactAnchored returns the index of the first exact-case occurrence of
// needle in data, or -1 if not found. For multi-byte needles it scans for the
// precomputed rare byte needle[anchor] via bytes.IndexByte and verifies
// candidate positions with bytes.Equal.
func indexExactAnchored(data, needle []byte, anchor int) int {
	n := len(needle)
	if n == 0 {
		return 0
	}
	if len(data) < n {
		return -1
	}
	if n == 1 {
		return bytes.IndexByte(data, needle[0])
	}
	if anchor < 0 || anchor >= n {
		anchor = 0
	}
	limit := len(data) - n
	target := needle[anchor]
	for pos := 0; pos <= limit; {
		rel := bytes.IndexByte(data[pos+anchor:limit+anchor+1], target)
		if rel < 0 {
			return -1
		}
		idx := pos + rel
		if bytes.Equal(data[idx:idx+n], needle) {
			return idx
		}
		pos = idx + 1
	}
	return -1
}

// scanLines invokes fn(lineNum, lineBytes) for each matching 1-based line in
// data. Returning false from fn stops scanning immediately.
//
// When the regexp has a non-empty literal prefix without '\n', scanLines uses
// indexExactAnchored to skip non-matching buffers in a single pass and jump
// directly between candidate lines. When prefix is empty but prefilter literals
// were extracted (ASCII case-folded or bounded alternation), it scans for the
// earliest prefilter literal and verifies candidate lines with m.re.Match.
// Otherwise it falls back to the per-line re.Match loop without calling
// whole-buffer re.Match(data).
func (m grepMatcher) scanLines(data []byte, fn func(lineNum int, lineBytes []byte) bool) {
	if m.impossible {
		return
	}
	if len(m.prefix) == 0 {
		if len(m.prefilter) == 0 {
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

		var nextHitsStack [8]int
		nextHits := nextHitsStack[:0]
		if len(m.prefilter) <= len(nextHitsStack) {
			nextHits = nextHitsStack[:len(m.prefilter)]
		} else {
			nextHits = make([]int, len(m.prefilter))
		}
		for i := range nextHits {
			nextHits[i] = -2 // unsearched
		}
		pos := 0
		countedPos := 0
		lineNum := 1
		for pos < len(data) {
			hit := -1
			matchLen := 0
			for i, lit := range m.prefilter {
				cached := nextHits[i]
				if cached == -1 {
					continue
				}
				if cached < pos {
					var rel int
					if lit.foldCase {
						rel = indexFoldASCIIAnchored(data[pos:], lit.needle, lit.anchor, lit.secondaryAnchor)
					} else {
						rel = indexExactAnchored(data[pos:], lit.needle, lit.anchor)
					}
					if rel < 0 {
						nextHits[i] = -1
						continue
					}
					cached = pos + rel
					nextHits[i] = cached
				}
				if hit < 0 || cached < hit {
					hit = cached
					matchLen = len(lit.needle)
					if hit == pos {
						break
					}
				}
			}
			if hit < 0 {
				return
			}
			lineStart := countedPos
			if prevNL := bytes.LastIndexByte(data[countedPos:hit], '\n'); prevNL >= 0 {
				lineStart = countedPos + prevNL + 1
			}
			afterHit := hit + matchLen
			lineEnd := len(data)
			nextPos := len(data)
			if nextNL := bytes.IndexByte(data[afterHit:], '\n'); nextNL >= 0 {
				lineEnd = afterHit + nextNL
				nextPos = lineEnd + 1
			}
			lineBytes := data[lineStart:lineEnd]
			if (!m.skipComments || !isCommentOnlyLine(lineBytes)) && (m.complete || m.re.Match(lineBytes)) {
				if lineStart > countedPos {
					lineNum += bytes.Count(data[countedPos:lineStart], newlineByteSlice)
				}
				if !fn(lineNum, lineBytes) {
					return
				}
				if nextPos >= len(data) {
					return
				}
				countedPos = nextPos
				pos = nextPos
				lineNum++
				continue
			}
			if nextPos >= len(data) {
				return
			}
			pos = nextPos
		}
		return
	}

	pLen := len(m.prefix)
	var firstWord, lastWord bool
	if m.wordBoundary {
		firstWord = isASCIIWordByte(m.prefix[0])
		lastWord = isASCIIWordByte(m.prefix[pLen-1])
	}
	pos := 0
	countedPos := 0
	lineNum := 1
	for pos < len(data) {
		rel := indexExactAnchored(data[pos:], m.prefix, m.prefixAnchor)
		if rel < 0 {
			return
		}
		hit := pos + rel
		afterPrefix := hit + pLen
		if m.wordBoundary {
			prevWord := hit > 0 && isASCIIWordByte(data[hit-1])
			nextWord := afterPrefix < len(data) && isASCIIWordByte(data[afterPrefix])
			if prevWord == firstWord || lastWord == nextWord {
				pos = hit + 1
				continue
			}
		}
		lineStart := countedPos
		if prevNL := bytes.LastIndexByte(data[countedPos:hit], '\n'); prevNL >= 0 {
			lineStart = countedPos + prevNL + 1
		}
		lineEnd := len(data)
		nextPos := len(data)
		if nextNL := bytes.IndexByte(data[afterPrefix:], '\n'); nextNL >= 0 {
			lineEnd = afterPrefix + nextNL
			nextPos = lineEnd + 1
		}
		lineBytes := data[lineStart:lineEnd]
		if !m.skipComments || !isCommentOnlyLine(lineBytes) {
			matched := m.complete || m.wordBoundary
			if !matched {
				matched = m.re.Match(lineBytes)
			}
			if matched {
				if lineStart > countedPos {
					lineNum += bytes.Count(data[countedPos:lineStart], newlineByteSlice)
				}
				if !fn(lineNum, lineBytes) {
					return
				}
				if nextPos >= len(data) {
					return
				}
				countedPos = nextPos
				pos = nextPos
				lineNum++
				continue
			}
		}
		if nextPos >= len(data) {
			return
		}
		pos = nextPos
	}
}
