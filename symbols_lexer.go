package main

import (
	"bytes"
	"strings"
)

// braceScanState tracks multi-line lexical state (block comments, backtick strings/template literals,
// and JS regex literals) so braces inside comments/strings/regexes never corrupt block boundaries.
type braceScanState struct {
	isGo               bool
	isJS               bool
	inBlockComment     bool
	inBacktick         bool
	tplExprLen         int
	tplExprBuf         [4]int
	tplExprOverflow    []int // nested `${ ... }` brace depths beyond inline capacity 4
	inlineCommentsLen  int
	inlineCommentsBuf  [4][2]int
	inlineCommentsOver [][2]int
}

func (st *braceScanState) resetInlineComments() {
	if st.inlineCommentsLen != 0 {
		st.inlineCommentsLen = 0
		if len(st.inlineCommentsOver) > 0 {
			st.inlineCommentsOver = st.inlineCommentsOver[:0]
		}
	}
}

func (st *braceScanState) addInlineComment(start, end int) {
	if len(st.inlineCommentsOver) > 0 {
		st.inlineCommentsOver = append(st.inlineCommentsOver, [2]int{start, end})
		st.inlineCommentsLen++
		return
	}
	if st.inlineCommentsLen < len(st.inlineCommentsBuf) {
		st.inlineCommentsBuf[st.inlineCommentsLen] = [2]int{start, end}
		st.inlineCommentsLen++
		return
	}
	st.inlineCommentsOver = append(st.inlineCommentsOver[:0], st.inlineCommentsBuf[:]...)
	st.inlineCommentsOver = append(st.inlineCommentsOver, [2]int{start, end})
	st.inlineCommentsLen++
}

func (st *braceScanState) inlineComments() [][2]int {
	if st.inlineCommentsLen == 0 {
		return nil
	}
	if len(st.inlineCommentsOver) > 0 {
		return st.inlineCommentsOver
	}
	return st.inlineCommentsBuf[:st.inlineCommentsLen]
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
	braceCharSpace    uint8 = 1 << 0
	braceCharIdent    uint8 = 1 << 1
	braceCharSpecial  uint8 = 1 << 2
	braceCharNewline  uint8 = 1 << 3
	braceCharHasColon uint8 = 1 << 4
	braceCharHasEq    uint8 = 1 << 5
	braceCharHasGT    uint8 = 1 << 6

	braceCharLineStop = braceCharSpecial
	braceCharByteStop = braceCharSpecial | braceCharNewline
	braceCharPassMask = braceCharHasColon | braceCharHasEq | braceCharHasGT
)

var blockCommentEndBytes = []byte("*/")

var braceCharClass = [256]uint8{
	' ':  braceCharSpace,
	'\t': braceCharSpace,
	'\r': braceCharSpace,
	'\f': braceCharSpace,
	'\n': braceCharNewline,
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
	':':  braceCharHasColon,
	'=':  braceCharHasEq,
	'>':  braceCharHasGT,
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
	sc := st.scanLineInfo(line)
	return int(sc.opened), int(sc.delta), int(sc.parenDelta)
}

// scanLineInfo advances st across a pre-split line (without '\n') using an
// 8-byte unrolled character-class fast path and captures compact matcher-gating
// signals in lineScan.
func (st *braceScanState) scanLineInfo(line string) lineScan {
	n := len(line)
	st.resetInlineComments()

	var i, segStart, firstNonWS int
	var flags, seenBits uint8
	if st.inBlockComment || st.inBacktick {
		var done bool
		i, segStart, done = st.resumeLineStart(line)
		if done {
			return lineScan{}
		}
	} else {
		flags = lineFlagAtCode
		for i < n && asciiCharFlags[line[i]]&asciiFlagSpace != 0 {
			i++
		}
		firstNonWS = i
		if i >= n {
			return lineScan{firstNonWS: int32(firstNonWS), flags: flags}
		}
		cf := asciiCharFlags[line[i]]
		if cf&asciiFlagIdentStart != 0 {
			flags |= lineFlagStartsIdent
			if cf&asciiFlagKeywordStart != 0 {
				flags |= lineFlagStartsKeyword
			}
		}
	}

	var opened, delta, parenDelta int32
	for i < n {
		if m := braceCharClass[line[i]]; m&braceCharLineStop == 0 {
			seenBits |= m
			i++
			for i+8 <= n {
				chunk := line[i : i+8]
				m0 := braceCharClass[chunk[0]] | braceCharClass[chunk[1]] |
					braceCharClass[chunk[2]] | braceCharClass[chunk[3]]
				if m0&braceCharLineStop != 0 {
					break
				}
				seenBits |= m0
				m1 := braceCharClass[chunk[4]] | braceCharClass[chunk[5]] |
					braceCharClass[chunk[6]] | braceCharClass[chunk[7]]
				if m1&braceCharLineStop != 0 {
					i += 4
					break
				}
				seenBits |= m1
				i += 8
			}
			for i < n {
				m := braceCharClass[line[i]]
				if m&braceCharLineStop != 0 {
					break
				}
				seenBits |= m
				i++
			}
			if i >= n {
				break
			}
		}

		c := line[i]
		switch c {
		case '/':
			if i+1 < n && line[i+1] == '/' {
				return lineScan{
					firstNonWS: int32(firstNonWS),
					opened:     opened,
					delta:      delta,
					parenDelta: parenDelta,
					flags:      flags | (seenBits & braceCharPassMask),
				}
			}
			nextI, nextSeg, commentEnd, stop := st.scanSlashToken(line, i, segStart, st.inlineComments())
			if stop {
				return lineScan{
					firstNonWS: int32(firstNonWS),
					opened:     opened,
					delta:      delta,
					parenDelta: parenDelta,
					flags:      flags | (seenBits & braceCharPassMask),
				}
			}
			if commentEnd > 0 {
				st.addInlineComment(i, commentEnd)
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
			flags |= lineFlagHasLParen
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
				delta += int32(d)
			}
		}
	}
	return lineScan{
		firstNonWS: int32(firstNonWS),
		opened:     opened,
		delta:      delta,
		parenDelta: parenDelta,
		flags:      flags | (seenBits & braceCharPassMask),
	}
}

func scanJSRegexLiteralBytes(data []byte, i int) (nextI int, closed bool, hitNL bool) {
	n := len(data)
	inClass := false
	for i < n {
		rc := data[i]
		if rc == '\n' {
			return i, false, true
		}
		if rc == '\\' {
			if i+1 < n && data[i+1] == '\n' {
				return i + 1, false, true
			}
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
			return i + 1, true, false
		}
		i++
	}
	return n, false, false
}

func scanQuotedLiteralBytes(data []byte, i int, quote byte) (nextI int, closed bool, hitNL bool) {
	n := len(data)
	for i < n {
		sc := data[i]
		if sc == '\n' {
			return i, false, true
		}
		if sc == '\\' {
			if i+1 < n && data[i+1] == '\n' {
				return i + 1, false, true
			}
			i += 2
			continue
		}
		if sc == quote {
			return i + 1, true, false
		}
		i++
	}
	return n, false, false
}

func (st *braceScanState) scanBacktickBytes(data []byte, i int) (nextI int, term byte, hitNL bool) {
	n := len(data)
	if st.isGo {
		// Go raw strings have no escapes and no interpolations.
		for i < n {
			c := data[i]
			if c == '\n' {
				return i, 0, true
			}
			if c == '`' {
				st.inBacktick = false
				return i + 1, '`', false
			}
			i++
		}
		return n, 0, false
	}
	for i < n {
		c := data[i]
		if c == '\n' {
			return i, 0, true
		}
		if c == '\\' {
			if i+1 < n && data[i+1] == '\n' {
				return i + 1, 0, true
			}
			i += 2
			continue
		}
		if c == '`' {
			st.inBacktick = false
			return i + 1, '`', false
		}
		if st.isJS && c == '$' && i+1 < n && data[i+1] == '{' {
			// Enter JS template interpolation expression; braces inside are real code.
			st.inBacktick = false
			st.pushTplExpr()
			return i + 2, '{', false
		}
		i++
	}
	return n, 0, false
}

func (st *braceScanState) scanSlashTokenBytes(data []byte, lineStart, i, segStart int) (nextI, nextSegStart, commentEnd int, stop bool) {
	n := len(data)
	if i+1 < n {
		next := data[i+1]
		if next == '/' {
			if nl := bytes.IndexByte(data[i+2:], '\n'); nl >= 0 {
				return i + 2 + nl, segStart, -1, true
			}
			return n, segStart, -1, true
		}
		if next == '*' {
			rem := data[i+2:]
			nl := bytes.IndexByte(rem, '\n')
			tail := rem
			if nl >= 0 {
				tail = rem[:nl]
			}
			idx := bytes.Index(tail, blockCommentEndBytes)
			if idx < 0 {
				st.inBlockComment = true
				if nl >= 0 {
					return i + 2 + nl, segStart, -1, true
				}
				return n, segStart, -1, true
			}
			end := i + 2 + idx + 2
			if st.isJS {
				return end, segStart, end, false
			}
			return end, segStart, -1, false
		}
	}
	// JS regex literal heuristic
	if st.isJS && canLeadRegexBefore(bytesToReadOnlyString(data[lineStart:i]), segStart-lineStart, i-lineStart, st.inlineComments()) {
		var closed, hitNL bool
		nextI, closed, hitNL = scanJSRegexLiteralBytes(data, i+1)
		if closed {
			segStart = nextI - 1
			return nextI, segStart, -1, false
		}
		if hitNL || nextI >= n {
			return nextI, segStart, -1, true
		}
		return nextI, segStart, -1, false
	}
	return i + 1, segStart, -1, false
}

func (st *braceScanState) scanCloseBraceBytes(data []byte, i, segStart int) (nextI, nextSegStart, delta int, hitNL bool) {
	if !st.hasTplExpr() {
		return i + 1, segStart, -1, false
	}
	if st.decTplExpr() {
		st.inBacktick = true
		nextI, _, hitNL = st.scanBacktickBytes(data, i+1)
		if !st.inBacktick {
			segStart = nextI - 1
		}
		return nextI, segStart, 0, hitNL
	}
	return i + 1, segStart, 0, false
}

// scanLineBytes fuses newline detection and lexical scanning over raw file bytes
// starting at start, returning the line end offset (pointing to '\n' or len(data))
// and the scanned lineScan metadata.
func (st *braceScanState) scanLineBytes(data []byte, start int) (int, lineScan) {
	n := len(data)
	if st.inlineCommentsLen != 0 {
		st.resetInlineComments()
	}

	var i, segStart, firstNonWS int
	var flags uint8
	if st.inBlockComment {
		nl := bytes.IndexByte(data[start:], '\n')
		lineEnd := n
		if nl >= 0 {
			lineEnd = start + nl
		}
		idx := bytes.Index(data[start:lineEnd], blockCommentEndBytes)
		if idx < 0 {
			return lineEnd, lineScan{}
		}
		st.inBlockComment = false
		i = start + idx + 2
		segStart = i
	} else if st.inBacktick {
		nextI, _, hitNL := st.scanBacktickBytes(data, start)
		if hitNL || nextI >= n {
			return nextI, lineScan{}
		}
		i = nextI
		segStart = nextI - 1
	} else {
		flags = lineFlagAtCode
		i = start
		for i < n && braceCharClass[data[i]] == braceCharSpace {
			i++
		}
		firstNonWS = i - start
		if i >= n || data[i] == '\n' {
			return i, lineScan{firstNonWS: int32(firstNonWS), flags: flags}
		}
		cf := asciiCharFlags[data[i]]
		if cf&asciiFlagIdentStart != 0 {
			flags |= lineFlagStartsIdent
			if cf&asciiFlagKeywordStart != 0 {
				flags |= lineFlagStartsKeyword
			}
		}
		segStart = start
	}
	return st.scanLineBytesContinue(data, start, i, segStart, firstNonWS, 0, 0, 0, flags, 0)
}

func (st *braceScanState) scanLineBytesContinue(
	data []byte,
	start, i, segStart, firstNonWS int,
	opened, delta, parenDelta int32,
	flags, seenBits uint8,
) (int, lineScan) {
	n := len(data)
	for i < n {
		if m := braceCharClass[data[i]]; m&braceCharByteStop == 0 {
			seenBits |= m
			i++
			for i+8 <= n {
				chunk := data[i : i+8]
				m0 := braceCharClass[chunk[0]] | braceCharClass[chunk[1]] |
					braceCharClass[chunk[2]] | braceCharClass[chunk[3]]
				if m0&braceCharByteStop != 0 {
					break
				}
				seenBits |= m0
				m1 := braceCharClass[chunk[4]] | braceCharClass[chunk[5]] |
					braceCharClass[chunk[6]] | braceCharClass[chunk[7]]
				if m1&braceCharByteStop != 0 {
					i += 4
					break
				}
				seenBits |= m1
				i += 8
			}
			for i < n {
				m := braceCharClass[data[i]]
				if m&braceCharByteStop != 0 {
					break
				}
				seenBits |= m
				i++
			}
			if i >= n {
				break
			}
		}

		c := data[i]
		if c == '\n' {
			break
		}
		switch c {
		case '(':
			flags |= lineFlagHasLParen
			parenDelta++
			i++
		case ')':
			parenDelta--
			i++
		case '{':
			if st.tplExprLen > 0 {
				st.incTplExpr()
			} else {
				opened++
				delta++
			}
			i++
		case '}':
			if st.tplExprLen == 0 {
				delta--
				i++
			} else {
				var d int
				var hitNL bool
				i, segStart, d, hitNL = st.scanCloseBraceBytes(data, i, segStart)
				delta += int32(d)
				if hitNL {
					goto done
				}
			}
		case '/':
			if i+1 < n && data[i+1] == '/' {
				if nl := bytes.IndexByte(data[i+2:], '\n'); nl >= 0 {
					i = i + 2 + nl
				} else {
					i = n
				}
				goto done
			}
			nextI, nextSeg, commentEnd, stop := st.scanSlashTokenBytes(data, start, i, segStart)
			if stop {
				i = nextI
				goto done
			}
			if commentEnd > 0 {
				st.addInlineComment(i-start, commentEnd-start)
			}
			i, segStart = nextI, nextSeg
		case '\'', '"':
			var closed, hitNL bool
			i, closed, hitNL = scanQuotedLiteralBytes(data, i+1, c)
			if closed {
				segStart = i - 1
			} else if hitNL {
				goto done
			}
		case '`':
			st.inBacktick = true
			var hitNL bool
			i, _, hitNL = st.scanBacktickBytes(data, i+1)
			if !st.inBacktick {
				segStart = i - 1
			} else if hitNL {
				goto done
			}
		}
	}
done:
	return i, lineScan{
		firstNonWS: int32(firstNonWS),
		opened:     opened,
		delta:      delta,
		parenDelta: parenDelta,
		flags:      flags | (seenBits & braceCharPassMask),
	}
}

const (
	lineFlagAtCode        uint8 = 1 << 0
	lineFlagStartsIdent   uint8 = 1 << 1
	lineFlagHasLParen     uint8 = 1 << 2
	lineFlagStartsKeyword uint8 = 1 << 3
	lineFlagHasColon      uint8 = braceCharHasColon // 1 << 4
	lineFlagHasEq         uint8 = braceCharHasEq    // 1 << 5
	lineFlagHasGT         uint8 = braceCharHasGT    // 1 << 6
	lineFlagCanMethod     uint8 = 1 << 7
)

type lineScan struct {
	firstNonWS int32
	opened     int32
	delta      int32
	parenDelta int32
	flags      uint8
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

// scanNext advances the underlying line source by one line and returns a
// read-only string view, its lineScan metadata, and ok=true, or zero values
// after all lines have been consumed. In byte mode, line boundaries match
// strings.Split(string(data), "\n") in a single fused scan pass.
func (r *lineScanRing) scanNext() (string, lineScan, bool) {
	if r.lines != nil {
		if r.scanned >= len(r.lines) {
			r.eof = true
			return "", lineScan{}, false
		}
		line := r.lines[r.scanned]
		sc := r.st.scanLineInfo(line)
		return line, sc, true
	}
	if r.eof {
		return "", lineScan{}, false
	}
	start := r.pos
	lineEnd, sc := r.st.scanLineBytes(r.data, start)
	line := bytesToReadOnlyString(r.data[start:lineEnd])
	if lineEnd < len(r.data) {
		r.pos = lineEnd + 1
	} else {
		r.pos = len(r.data)
		r.eof = true
	}
	return line, sc, true
}

// entryAt returns the scan and read-only line view for lookahead line idx,
// buffering newly scanned lines in r.ring so subsequent scans reuse them
// without rescanning. Returns (zero, false) when idx is past EOF.
func (r *lineScanRing) entryAt(idx int) (lineScanEntry, bool) {
	for r.scanned <= idx {
		line, sc, ok := r.scanNext()
		if !ok {
			return lineScanEntry{}, false
		}
		r.ring[r.scanned&15] = lineScanEntry{
			scan: sc,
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
		parenDepth += int(sc.parenDelta)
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
