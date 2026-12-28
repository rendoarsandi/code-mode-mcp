package main

import (
	"bytes"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPrefilterLiterals = 16
	foldChunkSize        = 16 * 1024
)

var newlineByteSlice = []byte{'\n'}

// prefilterLiteral represents an immutable required literal candidate for
// prefiltering buffers before invoking re.Match on candidate lines.
// When foldCase is true, needle is lowercase ASCII with at least one 'a'..'z'
// byte, anchor is the index of either a case-invariant byte in needle
// (preferred, for single-byte SIMD scanning) or the rarest ASCII letter in
// needle when every byte is an ASCII letter (for chunked dual bytes.IndexByte
// scanning), and secondaryAnchor is a second rare byte index distinct from
// anchor (when len(needle) >= 2) used to filter candidate hits before
// equalFoldASCII.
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
	'[': 26, ']': 27, ';': 28, '_': 29, '*': 30, '-': 31, ':': 32, '{': 33,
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
	't': 124, 'e': 125,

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
// it scans L1-sized chunks with dual bytes.IndexByte passes (lowercase then
// bounded uppercase) and filters candidate hits with secondaryAnchor before
// equalFoldASCII.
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
		return indexFoldASCII1(data, target)
	}
	return indexFoldASCIIMulti(data, lowerNeedle, anchor, secondaryAnchor)
}

func indexFoldASCII1(data []byte, target byte) int {
	upper := target - 0x20
	for chunkStart := 0; chunkStart < len(data); chunkStart += foldChunkSize {
		chunkEnd := chunkStart + foldChunkSize
		if chunkEnd > len(data) {
			chunkEnd = len(data)
		}
		chunk := data[chunkStart:chunkEnd]
		lo := bytes.IndexByte(chunk, target)
		if lo == 0 {
			return chunkStart
		}
		hiScope := chunk
		if lo > 0 {
			hiScope = chunk[:lo]
		}
		if hi := bytes.IndexByte(hiScope, upper); hi >= 0 {
			return chunkStart + hi
		}
		if lo >= 0 {
			return chunkStart + lo
		}
	}
	return -1
}

func indexFoldASCIIMulti(data, lowerNeedle []byte, anchor, secondaryAnchor int) int {
	n := len(lowerNeedle)
	winLen := len(data) - n + 1
	target := lowerNeedle[anchor]
	upper := target - 0x20

	target2 := lowerNeedle[secondaryAnchor]
	var foldByte2 byte
	if target2 >= 'a' && target2 <= 'z' {
		foldByte2 = 0x20
	}

	anchorWin := data[anchor : anchor+winLen]
	secondary := data[secondaryAnchor : secondaryAnchor+winLen]
	for chunkStart := 0; chunkStart < winLen; chunkStart += foldChunkSize {
		chunkEnd := chunkStart + foldChunkSize
		if chunkEnd > winLen {
			chunkEnd = winLen
		}
		chunk := anchorWin[chunkStart:chunkEnd]
		sec := secondary[chunkStart:chunkEnd]

		best := -1
		for rem, off := chunk, 0; len(rem) > 0; {
			rel := bytes.IndexByte(rem, target)
			if rel < 0 {
				break
			}
			pos := off + rel
			if sec[pos]|foldByte2 == target2 {
				idx := chunkStart + pos
				if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
					best = idx
					break
				}
			}
			rem = rem[rel+1:]
			off = pos + 1
		}

		upperChunk := chunk
		if best >= 0 {
			upperChunk = chunk[:best-chunkStart]
		}
		for rem, off := upperChunk, 0; len(rem) > 0; {
			rel := bytes.IndexByte(rem, upper)
			if rel < 0 {
				break
			}
			pos := off + rel
			if sec[pos]|foldByte2 == target2 {
				idx := chunkStart + pos
				if equalFoldASCII(data[idx:idx+n], lowerNeedle) {
					return idx
				}
			}
			rem = rem[rel+1:]
			off = pos + 1
		}

		if best >= 0 {
			return best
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

// indexPrefilter returns the earliest match offset and matched literal length
// across m.prefilter in buf, or (-1, 0) if no literal matches.
func (m grepMatcher) indexPrefilter(buf []byte) (int, int) {
	best := -1
	bestLen := 0
	for _, lit := range m.prefilter {
		searchBuf := buf
		if best >= 0 {
			end := best + len(lit.needle) - 1
			if end < len(searchBuf) {
				searchBuf = searchBuf[:end]
			}
		}
		var idx int
		if lit.foldCase {
			idx = indexFoldASCIIAnchored(searchBuf, lit.needle, lit.anchor, lit.secondaryAnchor)
		} else {
			idx = indexExactAnchored(searchBuf, lit.needle, lit.anchor)
		}
		if idx >= 0 && (best < 0 || idx < best) {
			best = idx
			bestLen = len(lit.needle)
			if best == 0 {
				return 0, bestLen
			}
		}
	}
	return best, bestLen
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

		pos := 0
		countedPos := 0
		lineNum := 1
		for pos < len(data) {
			rel, matchLen := m.indexPrefilter(data[pos:])
			if rel < 0 {
				return
			}
			hit := pos + rel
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
			if (!m.skipComments || !isCommentOnlyLine(lineBytes)) && m.re.Match(lineBytes) {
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
