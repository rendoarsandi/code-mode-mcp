package main

import (
	"bytes"
	"strings"
)

// braceScanState tracks multi-line lexical state (block comments, backtick strings/template literals,
// and JS regex literals) so braces inside comments/strings/regexes never corrupt block boundaries.
type braceScanState struct {
	isGo            bool
	isJS            bool
	inBlockComment  bool
	inBacktick      bool
	tplExprLen      int
	tplExprBuf      [4]int
	tplExprOverflow []int // nested `${ ... }` brace depths beyond inline capacity 4
}

func (st *braceScanState) hasTplExpr() bool {
	return st.tplExprLen > 0
}

func (st *braceScanState) pushTplExpr() {
	if st.tplExprLen < len(st.tplExprBuf) {
		st.tplExprBuf[st.tplExprLen] = 1
		st.tplExprLen++
		return
	}
	st.tplExprOverflow = append(st.tplExprOverflow, 1)
}

func (st *braceScanState) incTplExpr() {
	if n := len(st.tplExprOverflow); n > 0 {
		st.tplExprOverflow[n-1]++
		return
	}
	st.tplExprBuf[st.tplExprLen-1]++
}

func (st *braceScanState) decTplExpr() bool {
	if n := len(st.tplExprOverflow); n > 0 {
		st.tplExprOverflow[n-1]--
		if st.tplExprOverflow[n-1] == 0 {
			st.tplExprOverflow = st.tplExprOverflow[:n-1]
			return true
		}
		return false
	}
	top := st.tplExprLen - 1
	st.tplExprBuf[top]--
	if st.tplExprBuf[top] == 0 {
		st.tplExprLen = top
		return true
	}
	return false
}

func isJSOrTSExt(ext string) bool {
	switch ext {
	case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
		return true
	}
	return false
}

func (st *braceScanState) atCodeLevel() bool {
	return !st.inBlockComment && !st.inBacktick
}

func isRegexLeadChar(c byte) bool {
	switch c {
	case 0, '=', '(', ',', ':', ';', '[', '!', '&', '|', '?', '{', '}', '+', '-', '~', '^', '*', '%', '<', '>':
		return true
	}
	return false
}

func isRegexLeadWord(word string) bool {
	switch word {
	case "return", "case", "throw", "in", "of", "typeof", "void", "delete", "await", "yield", "else", "do":
		return true
	}
	return false
}

// canLeadRegexBefore inspects line[segStart:slashIdx] backwards to determine
// whether a lone '/' at slashIdx can begin a JS regex literal. inlineComments
// contains exact forward-parsed [start, end) spans of closed /* ... */ comments
// so nested '/*' sequences inside comments never misalign backward skipping.
func canLeadRegexBefore(line string, segStart, slashIdx int, inlineComments [][2]int) bool {
	j := slashIdx - 1
	cIdx := len(inlineComments) - 1
	for j >= segStart {
		c := line[j]
		if braceCharClass[c] == braceCharSpace {
			j--
			continue
		}
		// Skip inline block comments /* ... */ using exact forward-recorded spans.
		if c == '/' && j > segStart && line[j-1] == '*' {
			for cIdx >= 0 && inlineComments[cIdx][1] > j+1 {
				cIdx--
			}
			if cIdx >= 0 && inlineComments[cIdx][1] == j+1 && inlineComments[cIdx][0] >= segStart {
				j = inlineComments[cIdx][0] - 1
				cIdx--
				continue
			}
		}
		if braceCharClass[c] == braceCharIdent {
			end := j + 1
			for j > segStart && braceCharClass[line[j-1]] == braceCharIdent {
				j--
			}
			return isRegexLeadWord(line[j:end])
		}
		return isRegexLeadChar(c)
	}
	return true
}

const (
	braceCharSpace   uint8 = 1
	braceCharIdent   uint8 = 2
	braceCharSpecial uint8 = 3
)

var braceCharClass = [256]uint8{
	' ':  braceCharSpace,
	'\t': braceCharSpace,
	'\r': braceCharSpace,
	'_':  braceCharIdent,
	'$':  braceCharIdent,
	'0':  braceCharIdent, '1': braceCharIdent, '2': braceCharIdent, '3': braceCharIdent, '4': braceCharIdent,
	'5': braceCharIdent, '6': braceCharIdent, '7': braceCharIdent, '8': braceCharIdent, '9': braceCharIdent,
	'A': braceCharIdent, 'B': braceCharIdent, 'C': braceCharIdent, 'D': braceCharIdent, 'E': braceCharIdent,
	'F': braceCharIdent, 'G': braceCharIdent, 'H': braceCharIdent, 'I': braceCharIdent, 'J': braceCharIdent,
	'K': braceCharIdent, 'L': braceCharIdent, 'M': braceCharIdent, 'N': braceCharIdent, 'O': braceCharIdent,
	'P': braceCharIdent, 'Q': braceCharIdent, 'R': braceCharIdent, 'S': braceCharIdent, 'T': braceCharIdent,
	'U': braceCharIdent, 'V': braceCharIdent, 'W': braceCharIdent, 'X': braceCharIdent, 'Y': braceCharIdent,
	'Z': braceCharIdent,
	'a': braceCharIdent, 'b': braceCharIdent, 'c': braceCharIdent, 'd': braceCharIdent, 'e': braceCharIdent,
	'f': braceCharIdent, 'g': braceCharIdent, 'h': braceCharIdent, 'i': braceCharIdent, 'j': braceCharIdent,
	'k': braceCharIdent, 'l': braceCharIdent, 'm': braceCharIdent, 'n': braceCharIdent, 'o': braceCharIdent,
	'p': braceCharIdent, 'q': braceCharIdent, 'r': braceCharIdent, 's': braceCharIdent, 't': braceCharIdent,
	'u': braceCharIdent, 'v': braceCharIdent, 'w': braceCharIdent, 'x': braceCharIdent, 'y': braceCharIdent,
	'z':  braceCharIdent,
	'/':  braceCharSpecial,
	'\'': braceCharSpecial,
	'"':  braceCharSpecial,
	'`':  braceCharSpecial,
	'(':  braceCharSpecial,
	')':  braceCharSpecial,
	'{':  braceCharSpecial,
	'}':  braceCharSpecial,
}

func scanJSRegexLiteral(line string, i int) (int, bool) {
	n := len(line)
	inClass := false
	for i < n {
		rc := line[i]
		if rc == '\\' {
			i += 2
			continue
		}
		if inClass {
			if rc == ']' {
				inClass = false
			}
			i++
			continue
		}
		if rc == '[' {
			inClass = true
			i++
			continue
		}
		if rc == '/' {
			return i + 1, true
		}
		i++
	}
	return i, false
}

func scanQuotedLiteral(line string, i int, quote byte) (int, bool) {
	n := len(line)
	for i < n {
		sc := line[i]
		if sc == '\\' {
			i += 2
			continue
		}
		if sc == quote {
			return i + 1, true
		}
		i++
	}
	return i, false
}

func (st *braceScanState) scanBacktick(line string, i int) (int, byte) {
	if st.isGo {
		// Go raw strings have no escapes and no interpolations.
		if idx := strings.IndexByte(line[i:], '`'); idx >= 0 {
			st.inBacktick = false
			return i + idx + 1, '`'
		}
		return len(line), 0
	}
	n := len(line)
	for i < n {
		c := line[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == '`' {
			st.inBacktick = false
			return i + 1, '`'
		}
		if st.isJS && c == '$' && i+1 < n && line[i+1] == '{' {
			// Enter JS template interpolation expression; braces inside are real code.
			st.inBacktick = false
			st.pushTplExpr()
			return i + 2, '{'
		}
		i++
	}
	return n, 0
}

func (st *braceScanState) resumeLineStart(line string) (i, segStart int, done bool) {
	if st.inBlockComment {
		idx := strings.Index(line, "*/")
		if idx < 0 {
			return 0, 0, true
		}
		st.inBlockComment = false
		return idx + 2, idx + 2, false
	}
	if st.inBacktick {
		nextI, _ := st.scanBacktick(line, 0)
		if nextI >= len(line) {
			return 0, 0, true
		}
		return nextI, nextI - 1, false
	}
	return 0, 0, false
}

func (st *braceScanState) scanSlashToken(line string, i, segStart int, inlineComments [][2]int) (nextI, nextSegStart, commentEnd int, stop bool) {
	if i+1 < len(line) {
		next := line[i+1]
		if next == '/' {
			return i, segStart, -1, true
		}
		if next == '*' {
			idx := strings.Index(line[i+2:], "*/")
			if idx < 0 {
				st.inBlockComment = true
				return i, segStart, -1, true
			}
			end := i + 2 + idx + 2
			if st.isJS {
				return end, segStart, end, false
			}
			return end, segStart, -1, false
		}
	}
	// JS regex literal heuristic
	if st.isJS && canLeadRegexBefore(line, segStart, i, inlineComments) {
		var closed bool
		nextI, closed = scanJSRegexLiteral(line, i+1)
		if closed {
			segStart = nextI - 1
		}
		return nextI, segStart, -1, false
	}
	return i + 1, segStart, -1, false
}

func (st *braceScanState) scanCloseBrace(line string, i, segStart int) (nextI, nextSegStart, delta int) {
	if !st.hasTplExpr() {
		return i + 1, segStart, -1
	}
	if st.decTplExpr() {
		st.inBacktick = true
		nextI, _ = st.scanBacktick(line, i+1)
		if !st.inBacktick {
			segStart = nextI - 1
		}
		return nextI, segStart, 0
	}
	return i + 1, segStart, 0
}

// scanLine advances st across line and returns brace counts (opened, net delta) and paren delta.
func (st *braceScanState) scanLine(line string) (opened int, delta int, parenDelta int) {
	n := len(line)
	var inlineCommentsBuf [4][2]int
	inlineComments := inlineCommentsBuf[:0]

	var i, segStart int
	if st.inBlockComment || st.inBacktick {
		var done bool
		i, segStart, done = st.resumeLineStart(line)
		if done {
			return 0, 0, 0
		}
	}

	for i < n {
		c := line[i]
		if braceCharClass[c] != braceCharSpecial {
			i++
			for i < n && braceCharClass[line[i]] != braceCharSpecial {
				i++
			}
			continue
		}

		switch c {
		case '/':
			if i+1 < n && line[i+1] == '/' {
				return opened, delta, parenDelta
			}
			nextI, nextSeg, commentEnd, stop := st.scanSlashToken(line, i, segStart, inlineComments)
			if stop {
				return opened, delta, parenDelta
			}
			if commentEnd > 0 {
				inlineComments = append(inlineComments, [2]int{i, commentEnd})
			}
			i, segStart = nextI, nextSeg
		case '\'', '"':
			var closed bool
			i, closed = scanQuotedLiteral(line, i+1, c)
			if closed {
				segStart = i - 1
			}
		case '`':
			st.inBacktick = true
			i, _ = st.scanBacktick(line, i+1)
			if !st.inBacktick {
				segStart = i - 1
			}
		case '(':
			parenDelta++
			i++
		case ')':
			parenDelta--
			i++
		case '{':
			if st.hasTplExpr() {
				st.incTplExpr()
			} else {
				opened++
				delta++
			}
			i++
		case '}':
			if !st.hasTplExpr() {
				delta--
				i++
			} else {
				var d int
				i, segStart, d = st.scanCloseBrace(line, i, segStart)
				delta += d
			}
		}
	}
	return opened, delta, parenDelta
}

type lineScan struct {
	atCode     bool
	opened     int
	delta      int
	parenDelta int
}

type lineScanEntry struct {
	scan lineScan
	line string
}

// lineScanRing streams lexical scans on demand into a fixed stack-allocated
// 16-entry ring buffer, supporting up to 15 lines of lookahead without
// allocating a per-file []lineScan or []string slice.
type lineScanRing struct {
	data    []byte
	pos     int
	eof     bool
	lines   []string // non-nil only when initialized from pre-split []string
	st      braceScanState
	ring    [16]lineScanEntry
	scanned int
}

func (r *lineScanRing) init(lines []string, isGo, isJS bool) {
	r.data = nil
	r.pos = 0
	r.eof = len(lines) == 0
	r.lines = lines
	r.st = braceScanState{
		isGo: isGo,
		isJS: isJS,
	}
	r.scanned = 0
}

func (r *lineScanRing) initBytes(data []byte, isGo, isJS bool) {
	r.data = data
	r.pos = 0
	r.eof = false
	r.lines = nil
	r.st = braceScanState{
		isGo: isGo,
		isJS: isJS,
	}
	r.scanned = 0
}

// nextRawLine advances the underlying line source by one line and returns a
// read-only string view and ok=true, or ("", false) after all lines have been
// consumed. In byte mode, line boundaries match strings.Split(string(data), "\n").
func (r *lineScanRing) nextRawLine() (string, bool) {
	if r.lines != nil {
		if r.scanned >= len(r.lines) {
			r.eof = true
			return "", false
		}
		return r.lines[r.scanned], true
	}
	if r.eof {
		return "", false
	}
	nl := bytes.IndexByte(r.data[r.pos:], '\n')
	if nl < 0 {
		line := bytesToReadOnlyString(r.data[r.pos:])
		r.pos = len(r.data)
		r.eof = true
		return line, true
	}
	line := bytesToReadOnlyString(r.data[r.pos : r.pos+nl])
	r.pos += nl + 1
	return line, true
}

// entryAt returns the scan and read-only line view for lookahead line idx,
// buffering newly scanned lines in r.ring so subsequent scans reuse them
// without rescanning. Returns (zero, false) when idx is past EOF.
func (r *lineScanRing) entryAt(idx int) (lineScanEntry, bool) {
	for r.scanned <= idx {
		line, ok := r.nextRawLine()
		if !ok {
			return lineScanEntry{}, false
		}
		atCode := r.st.atCodeLevel()
		opened, delta, pDelta := r.st.scanLine(line)
		r.ring[r.scanned&15] = lineScanEntry{
			scan: lineScan{
				atCode:     atCode,
				opened:     opened,
				delta:      delta,
				parenDelta: pDelta,
			},
			line: line,
		}
		r.scanned++
	}
	return r.ring[idx&15], true
}

// at returns the scan for lookahead line idx, buffering newly scanned lines in
// r.ring so subsequent scans reuse them without rescanning.
func (r *lineScanRing) at(idx int) lineScan {
	ent, _ := r.entryAt(idx)
	return ent.scan
}

// looksLikeMultilineMethod peeks ahead from a line matching `name(` using the
// streaming line scan ring to verify that the matching `)` is followed by `{`
// (optionally with a `: ReturnType` annotation) rather than `;`/`,`/`.`.
func looksLikeMultilineMethod(ring *lineScanRing, startIdx int, startLine string, startScan lineScan) bool {
	parenDepth := 0
	maxLook := startIdx + 15
	for i := startIdx; i < maxLook; i++ {
		var sc lineScan
		var line string
		if i == startIdx {
			sc = startScan
			line = startLine
		} else {
			ent, ok := ring.entryAt(i)
			if !ok {
				return false
			}
			sc = ent.scan
			line = ent.line
		}
		parenDepth += sc.parenDelta
		if parenDepth <= 0 {
			if sc.opened > 0 {
				return true
			}
			// Check the text after the final `)` on this line, or `{` on the immediate next line.
			trimmed := strings.TrimSpace(line)
			if strings.HasSuffix(trimmed, ";") || strings.HasSuffix(trimmed, ",") {
				return false
			}
			if i+1 < maxLook {
				if nextEnt, ok := ring.entryAt(i + 1); ok && strings.HasPrefix(strings.TrimSpace(nextEnt.line), "{") {
					return true
				}
			}
			return false
		}
	}
	return false
}
