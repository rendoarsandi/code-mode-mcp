package main

import (
	"bytes"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
)

const maxPrefilterLiterals = 16

var newlineByteSlice = []byte{'\n'}

type prefilterLiteral struct {
	needle   []byte
	foldCase bool
}

// grepMatcher precomputes literal-prefix / prefilter metadata for a compiled
// regexp and scans single-line slices without mutating state.
type grepMatcher struct {
	re           *regexp.Regexp
	prefix       []byte
	prefilter    []prefilterLiteral
	complete     bool
	impossible   bool
	wordBoundary bool
	skipComments bool
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isCommentOnlyLine(lineBytes []byte) bool {
	i := 0
	for i < len(lineBytes) {
		b := lineBytes[i]
		if b == ' ' || (b >= '\t' && b <= '\r') {
			i++
			continue
		}
		rem := lineBytes[i:]
		if b >= 0x80 {
			rem = bytes.TrimSpace(rem)
			if len(rem) == 0 {
				return true
			}
		}
		return rem[0] == '#' || rem[0] == '*' ||
			(len(rem) >= 2 && rem[0] == '/' && (rem[1] == '/' || rem[1] == '*'))
	}
	return true
}

func isPureLiteralSyntax(r *syntax.Regexp) bool {
	switch r.Op {
	case syntax.OpLiteral:
		return r.Flags&syntax.FoldCase == 0
	case syntax.OpCapture, syntax.OpConcat:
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

func isASCIIOnlyFoldRune(r rune) bool {
	if r > unicode.MaxASCII {
		return false
	}
	if r == 'k' || r == 'K' || r == 's' || r == 'S' {
		return false // Unicode Kelvin sign / long s fold with ASCII k/s
	}
	return true
}

func extractRequiredLiteralSyntax(r *syntax.Regexp) string {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 || len(r.Rune) == 0 {
			return ""
		}
		s := string(r.Rune)
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			return ""
		}
		return s
	case syntax.OpCapture, syntax.OpPlus:
		if len(r.Sub) == 1 {
			return extractRequiredLiteralSyntax(r.Sub[0])
		}
		return ""
	case syntax.OpRepeat:
		if r.Min >= 1 && len(r.Sub) == 1 {
			return extractRequiredLiteralSyntax(r.Sub[0])
		}
		return ""
	case syntax.OpConcat:
		best := ""
		var cur strings.Builder
		flush := func() {
			if cur.Len() > len(best) {
				best = cur.String()
			}
			cur.Reset()
		}
		for _, sub := range r.Sub {
			if sub.Op == syntax.OpLiteral && sub.Flags&syntax.FoldCase == 0 && len(sub.Rune) > 0 {
				s := string(sub.Rune)
				if strings.IndexByte(s, '\n') < 0 {
					cur.WriteString(s)
					continue
				}
			}
			flush()
			if cand := extractRequiredLiteralSyntax(sub); len(cand) > len(best) {
				best = cand
			}
		}
		flush()
		return best
	default:
		return ""
	}
}

func extractFoldCaseASCIILiteral(runes []rune) (prefilterLiteral, bool) {
	var best, cur []byte
	bestHasLetter, curHasLetter := false, false
	flush := func() {
		if len(cur) > len(best) {
			best = append(best[:0], cur...)
			bestHasLetter = curHasLetter
		}
		cur = cur[:0]
		curHasLetter = false
	}
	for _, ch := range runes {
		if ch == '\n' || !isASCIIOnlyFoldRune(ch) {
			flush()
			continue
		}
		b := byte(ch)
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
			curHasLetter = true
		} else if b >= 'a' && b <= 'z' {
			curHasLetter = true
		}
		cur = append(cur, b)
	}
	flush()
	if len(best) == 0 {
		return prefilterLiteral{}, false
	}
	return prefilterLiteral{needle: best, foldCase: bestHasLetter}, true
}

func extractPrefilterSyntax(r *syntax.Regexp) []prefilterLiteral {
	switch r.Op {
	case syntax.OpLiteral:
		if len(r.Rune) == 0 {
			return nil
		}
		if r.Flags&syntax.FoldCase != 0 {
			if lit, ok := extractFoldCaseASCIILiteral(r.Rune); ok {
				return []prefilterLiteral{lit}
			}
			return nil
		}
		s := string(r.Rune)
		if strings.IndexByte(s, '\n') >= 0 {
			return nil
		}
		return []prefilterLiteral{{needle: []byte(s)}}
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
		bestLen := 0
		for _, sub := range r.Sub {
			cands := extractPrefilterSyntax(sub)
			if len(cands) == 0 {
				continue
			}
			minLen := len(cands[0].needle)
			for _, c := range cands[1:] {
				if len(c.needle) < minLen {
					minLen = len(c.needle)
				}
			}
			if len(best) == 0 || (len(cands) == 1 && len(best) > 1 && minLen >= 2) || (len(cands) == len(best) && minLen > bestLen) || (len(best) == 1 && bestLen < 2 && minLen >= 2) {
				best = cands
				bestLen = minLen
			}
		}
		return best
	case syntax.OpAlternate:
		if len(r.Sub) < 2 || len(r.Sub) > maxPrefilterLiterals {
			return nil
		}
		out := make([]prefilterLiteral, 0, len(r.Sub))
		for _, sub := range r.Sub {
			cands := extractPrefilterSyntax(sub)
			if len(cands) == 0 || len(out)+len(cands) > maxPrefilterLiterals {
				return nil
			}
			out = append(out, cands...)
		}
		return out
	default:
		return nil
	}
}

func appendPureLiteralSyntax(r *syntax.Regexp, b *strings.Builder) bool {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 {
			return false
		}
		for _, ch := range r.Rune {
			if ch == '\n' {
				return false
			}
			b.WriteRune(ch)
		}
		return true
	case syntax.OpCapture, syntax.OpConcat:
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
		return []prefilterLiteral{{needle: []byte(s)}}, true
	case syntax.OpCapture:
		if len(r.Sub) == 1 {
			return extractCompletePrefilterSyntax(r.Sub[0])
		}
		return nil, false
	case syntax.OpConcat:
		if len(r.Sub) == 0 {
			return nil, false
		}
		var combined []byte
		foldCase := false
		for i, sub := range r.Sub {
			subLits, ok := extractCompletePrefilterSyntax(sub)
			if !ok || len(subLits) != 1 {
				return nil, false
			}
			if i == 0 {
				foldCase = subLits[0].foldCase
			} else if subLits[0].foldCase != foldCase {
				return nil, false
			}
			combined = append(combined, subLits[0].needle...)
		}
		if len(combined) == 0 {
			return nil, false
		}
		return []prefilterLiteral{{needle: combined, foldCase: foldCase}}, true
	case syntax.OpAlternate:
		if len(r.Sub) < 2 || len(r.Sub) > maxPrefilterLiterals {
			return nil, false
		}
		out := make([]prefilterLiteral, 0, len(r.Sub))
		for _, sub := range r.Sub {
			subLits, ok := extractCompletePrefilterSyntax(sub)
			if !ok || len(out)+len(subLits) > maxPrefilterLiterals {
				return nil, false
			}
			out = append(out, subLits...)
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	default:
		return nil, false
	}
}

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

func newGrepMatcher(re *regexp.Regexp) grepMatcher {
	m := grepMatcher{re: re}
	if re == nil {
		return m
	}
	prefix, complete := re.LiteralPrefix()
	if strings.IndexByte(prefix, '\n') >= 0 {
		m.impossible = true
		return m
	}
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if complete && prefix != "" {
		m.prefix = []byte(prefix)
		if err == nil {
			if isPureLiteralSyntax(parsed) {
				m.complete = true
				return m
			}
			if wb, ok := extractWordBoundaryLiteralSyntax(parsed); ok {
				m.prefix = []byte(wb)
				m.wordBoundary = true
				return m
			}
		}
		return m
	}
	if err == nil {
		if wb, ok := extractWordBoundaryLiteralSyntax(parsed); ok {
			m.prefix = []byte(wb)
			m.wordBoundary = true
			return m
		}
		if lits, ok := extractCompletePrefilterSyntax(parsed); ok {
			m.prefilter = lits
			m.complete = true
			return m
		}
		if req := extractRequiredLiteralSyntax(parsed); len(req) > len(prefix) {
			prefix = req
		}
		if prefix == "" {
			if lits := extractPrefilterSyntax(parsed); len(lits) > 0 {
				m.prefilter = lits
				return m
			}
		}
	}
	if prefix != "" {
		m.prefix = []byte(prefix)
	}
	return m
}

func equalFoldASCII(a, lowerNeedle []byte) bool {
	if len(a) != len(lowerNeedle) {
		return false
	}
	for i, nb := range lowerNeedle {
		b := a[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != nb {
			return false
		}
	}
	return true
}

func indexFoldASCII(data, lowerNeedle []byte) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if len(data) < n {
		return -1
	}
	c0 := lowerNeedle[0]
	c0Up := c0
	if c0 >= 'a' && c0 <= 'z' {
		c0Up = c0 - ('a' - 'A')
	}
	limit := len(data) - n
	for i := 0; i <= limit; i++ {
		if data[i] == c0 || data[i] == c0Up {
			if equalFoldASCII(data[i:i+n], lowerNeedle) {
				return i
			}
		}
	}
	return -1
}

func (m grepMatcher) scanLines(data []byte, fn func(lineNum int, lineBytes []byte) bool) {
	if m.impossible {
		return
	}
	if len(m.prefix) == 0 && len(m.prefilter) == 0 {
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

	if len(m.prefix) == 0 {
		var nextHitsStack [8]int
		var nextHits []int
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
						rel = indexFoldASCII(data[pos:], lit.needle)
					} else {
						rel = bytes.Index(data[pos:], lit.needle)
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
		rel := bytes.Index(data[pos:], m.prefix)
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
		if (!m.skipComments || !isCommentOnlyLine(lineBytes)) && (m.complete || m.wordBoundary || m.re.Match(lineBytes)) {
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
}
