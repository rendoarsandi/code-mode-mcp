package main

import (
	"path/filepath"
	"strings"
)

type symbolInfo struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature,omitempty"`
	Line      int    `json:"line"`
	EndLine   int    `json:"endLine"`
}

var ignoredControlKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"else": true, "return": true, "try": true, "finally": true, "with": true,
	"new": true, "typeof": true, "delete": true, "throw": true, "case": true,
	"func": true, "function": true,
}

func isIgnoredControlKeyword(s string) bool {
	switch s {
	case "if", "for", "while", "switch", "catch",
		"else", "return", "try", "finally", "with",
		"new", "typeof", "delete", "throw", "case",
		"func", "function":
		return true
	}
	return false
}

// braceScanState tracks multi-line lexical state (block comments, backtick strings/template literals,
// and JS regex literals) so braces inside comments/strings/regexes never corrupt block boundaries.
type braceScanState struct {
	isGo           bool
	isJS           bool
	inBlockComment bool
	inBacktick     bool
	tplExprDepths  []int // nested `${ ... }` brace depths inside JS template literals
}

func isJSOrTSExt(ext string) bool {
	switch ext {
	case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
		return true
	}
	return false
}

func newBraceScanState(rel string) braceScanState {
	ext := strings.ToLower(filepath.Ext(rel))
	return braceScanState{
		isGo: ext == ".go",
		isJS: isJSOrTSExt(ext),
	}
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
	braceCharOther   uint8 = 0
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
			st.tplExprDepths = append(st.tplExprDepths, 1)
			return i + 2, '{'
		}
		i++
	}
	return n, 0
}

// scanLine advances st across line and returns brace counts (opened, net delta) and paren delta.
func (st *braceScanState) scanLine(line string) (opened int, delta int, parenDelta int) {
	n := len(line)
	i := 0
	segStart := 0
	var inlineCommentsBuf [4][2]int
	inlineComments := inlineCommentsBuf[:0]

	if st.inBlockComment {
		idx := strings.Index(line, "*/")
		if idx < 0 {
			return 0, 0, 0
		}
		st.inBlockComment = false
		i = idx + 2
		segStart = i
	} else if st.inBacktick {
		i, _ = st.scanBacktick(line, 0)
		if i >= n {
			return 0, 0, 0
		}
		segStart = i - 1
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
			if i+1 < n {
				next := line[i+1]
				if next == '/' {
					return opened, delta, parenDelta
				}
				if next == '*' {
					idx := strings.Index(line[i+2:], "*/")
					if idx < 0 {
						st.inBlockComment = true
						return opened, delta, parenDelta
					}
					end := i + 2 + idx + 2
					if st.isJS {
						inlineComments = append(inlineComments, [2]int{i, end})
					}
					i = end
					continue
				}
			}
			// JS regex literal heuristic
			if st.isJS && canLeadRegexBefore(line, segStart, i, inlineComments) {
				var closed bool
				i, closed = scanJSRegexLiteral(line, i+1)
				if closed {
					segStart = i - 1
				}
				continue
			}
			i++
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
			if len(st.tplExprDepths) > 0 {
				st.tplExprDepths[len(st.tplExprDepths)-1]++
			} else {
				opened++
				delta++
			}
			i++
		case '}':
			if len(st.tplExprDepths) > 0 {
				top := len(st.tplExprDepths) - 1
				st.tplExprDepths[top]--
				if st.tplExprDepths[top] == 0 {
					st.tplExprDepths = st.tplExprDepths[:top]
					st.inBacktick = true
					i, _ = st.scanBacktick(line, i+1)
					if !st.inBacktick {
						segStart = i - 1
					}
					continue
				}
			} else {
				delta--
			}
			i++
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

// lineScanRing streams lexical scans on demand into a fixed stack-allocated
// 16-entry ring buffer, supporting up to 15 lines of lookahead without
// allocating a per-file []lineScan slice.
type lineScanRing struct {
	lines   []string
	st      braceScanState
	ring    [16]lineScan
	scanned int
}

func (r *lineScanRing) init(lines []string, isGo, isJS bool) {
	r.lines = lines
	r.st = braceScanState{
		isGo: isGo,
		isJS: isJS,
	}
	r.scanned = 0
}

// next returns the scan for sequential line idx, bypassing ring buffer writes
// when no prior lookahead has buffered idx.
func (r *lineScanRing) next(idx int) lineScan {
	if idx == r.scanned {
		atCode := r.st.atCodeLevel()
		opened, delta, pDelta := r.st.scanLine(r.lines[idx])
		r.scanned = idx + 1
		return lineScan{
			atCode:     atCode,
			opened:     opened,
			delta:      delta,
			parenDelta: pDelta,
		}
	}
	return r.at(idx)
}

// at returns the scan for lookahead line idx, buffering newly scanned lines in
// r.ring so subsequent sequential next(k) calls reuse them without rescanning.
func (r *lineScanRing) at(idx int) lineScan {
	for r.scanned <= idx {
		atCode := r.st.atCodeLevel()
		opened, delta, pDelta := r.st.scanLine(r.lines[r.scanned])
		r.ring[r.scanned&15] = lineScan{
			atCode:     atCode,
			opened:     opened,
			delta:      delta,
			parenDelta: pDelta,
		}
		r.scanned++
	}
	return r.ring[idx&15]
}

// looksLikeMultilineMethod peeks ahead from a line matching `name(` using the
// streaming line scan ring to verify that the matching `)` is followed by `{`
// (optionally with a `: ReturnType` annotation) rather than `;`/`,`/`.`.
func looksLikeMultilineMethod(lines []string, ring *lineScanRing, startIdx int, startScan lineScan) bool {
	parenDepth := 0
	maxLook := min(startIdx+15, len(lines))
	for i := startIdx; i < maxLook; i++ {
		var sc lineScan
		if i == startIdx {
			sc = startScan
		} else {
			sc = ring.at(i)
		}
		parenDepth += sc.parenDelta
		if parenDepth <= 0 {
			if sc.opened > 0 {
				return true
			}
			// Check the text after the final `)` on this line, or `{` on the immediate next line.
			trimmed := strings.TrimSpace(lines[i])
			if strings.HasSuffix(trimmed, ";") || strings.HasSuffix(trimmed, ",") {
				return false
			}
			if i+1 < maxLook && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "{") {
				return true
			}
			return false
		}
	}
	return false
}

const (
	asciiFlagSpace      uint8 = 1 << 0
	asciiFlagIdentStart uint8 = 1 << 1
	asciiFlagIdentPart  uint8 = 1 << 2
	asciiFlagWordStart  uint8 = 1 << 3
	asciiFlagWordPart   uint8 = 1 << 4

	asciiFlagsWord  = asciiFlagIdentStart | asciiFlagIdentPart | asciiFlagWordStart | asciiFlagWordPart
	asciiFlagsDigit = asciiFlagIdentPart | asciiFlagWordPart
	asciiFlagsDollar = asciiFlagIdentStart | asciiFlagIdentPart
)

var asciiCharFlags = [256]uint8{
	' ':  asciiFlagSpace,
	'\t': asciiFlagSpace,
	'\r': asciiFlagSpace,
	'\f': asciiFlagSpace,
	'\n': asciiFlagSpace,
	'$':  asciiFlagsDollar,
	'_':  asciiFlagsWord,
	'0':  asciiFlagsDigit, '1': asciiFlagsDigit, '2': asciiFlagsDigit, '3': asciiFlagsDigit, '4': asciiFlagsDigit,
	'5':  asciiFlagsDigit, '6': asciiFlagsDigit, '7': asciiFlagsDigit, '8': asciiFlagsDigit, '9': asciiFlagsDigit,
	'A':  asciiFlagsWord, 'B': asciiFlagsWord, 'C': asciiFlagsWord, 'D': asciiFlagsWord, 'E': asciiFlagsWord,
	'F':  asciiFlagsWord, 'G': asciiFlagsWord, 'H': asciiFlagsWord, 'I': asciiFlagsWord, 'J': asciiFlagsWord,
	'K':  asciiFlagsWord, 'L': asciiFlagsWord, 'M': asciiFlagsWord, 'N': asciiFlagsWord, 'O': asciiFlagsWord,
	'P':  asciiFlagsWord, 'Q': asciiFlagsWord, 'R': asciiFlagsWord, 'S': asciiFlagsWord, 'T': asciiFlagsWord,
	'U':  asciiFlagsWord, 'V': asciiFlagsWord, 'W': asciiFlagsWord, 'X': asciiFlagsWord, 'Y': asciiFlagsWord,
	'Z':  asciiFlagsWord,
	'a':  asciiFlagsWord, 'b': asciiFlagsWord, 'c': asciiFlagsWord, 'd': asciiFlagsWord, 'e': asciiFlagsWord,
	'f':  asciiFlagsWord, 'g': asciiFlagsWord, 'h': asciiFlagsWord, 'i': asciiFlagsWord, 'j': asciiFlagsWord,
	'k':  asciiFlagsWord, 'l': asciiFlagsWord, 'm': asciiFlagsWord, 'n': asciiFlagsWord, 'o': asciiFlagsWord,
	'p':  asciiFlagsWord, 'q': asciiFlagsWord, 'r': asciiFlagsWord, 's': asciiFlagsWord, 't': asciiFlagsWord,
	'u':  asciiFlagsWord, 'v': asciiFlagsWord, 'w': asciiFlagsWord, 'x': asciiFlagsWord, 'y': asciiFlagsWord,
	'z':  asciiFlagsWord,
}

func isASCIIWhitespace(c byte) bool {
	return asciiCharFlags[c]&asciiFlagSpace != 0
}

func isIdentStart(c byte) bool {
	return asciiCharFlags[c]&asciiFlagIdentStart != 0
}

func isIdentPart(c byte) bool {
	return asciiCharFlags[c]&asciiFlagIdentPart != 0
}

func isWordStart(c byte) bool {
	return asciiCharFlags[c]&asciiFlagWordStart != 0
}

func isWordByte(c byte) bool {
	return asciiCharFlags[c]&asciiFlagWordPart != 0
}

func skipSpaces(s string) string {
	i := 0
	for i < len(s) && isASCIIWhitespace(s[i]) {
		i++
	}
	return s[i:]
}

func skipRequiredSpaces(s string) (string, bool) {
	if len(s) == 0 || !isASCIIWhitespace(s[0]) {
		return s, false
	}
	i := 1
	for i < len(s) && isASCIIWhitespace(s[i]) {
		i++
	}
	return s[i:], true
}

func consumeKeywordSpace(s, kw string) (string, bool) {
	if len(s) <= len(kw) || !strings.HasPrefix(s, kw) || !isASCIIWhitespace(s[len(kw)]) {
		return s, false
	}
	i := len(kw) + 1
	for i < len(s) && isASCIIWhitespace(s[i]) {
		i++
	}
	return s[i:], true
}

func parseJSIdent(s string) (name, rest string, ok bool) {
	if len(s) == 0 || !isIdentStart(s[0]) {
		return "", s, false
	}
	i := 1
	for i < len(s) && isIdentPart(s[i]) {
		i++
	}
	return s[:i], s[i:], true
}

func parseWordIdent(s string) (name, rest string, ok bool) {
	if len(s) == 0 || !isWordStart(s[0]) {
		return "", s, false
	}
	i := 1
	for i < len(s) && isWordByte(s[i]) {
		i++
	}
	return s[:i], s[i:], true
}

func firstNonWSByte(s string) byte {
	for i := range len(s) {
		if !isASCIIWhitespace(s[i]) {
			return s[i]
		}
	}
	return 0
}

func isMethodModifier(tok string) bool {
	switch tok {
	case "public", "private", "protected", "static", "readonly", "override", "abstract", "async", "get", "set":
		return true
	}
	return false
}

// parseFunctionDeclAfterFunction parses the tail after "function":
// \s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDeclAfterFunction(rest string) (string, bool) {
	s := skipSpaces(rest)
	if len(s) > 0 && s[0] == '*' {
		s = skipSpaces(s[1:])
	}
	name, _, ok := parseJSIdent(s)
	return name, ok
}

// parseFunctionDeclFromFunction matches function\s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDeclFromFunction(s string) (string, bool) {
	if !strings.HasPrefix(s, "function") {
		return "", false
	}
	return parseFunctionDeclAfterFunction(s[len("function"):])
}

// parseFunctionDeclAfterDefault matches (?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDeclAfterDefault(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	return parseFunctionDeclFromFunction(s)
}

// matchArrowOrFnRHS matches (?:<[^>]*>\s*)?(?:\(|function\b|[A-Za-z_$][\w$]*\s*=>)
func matchArrowOrFnRHS(s string) bool {
	if len(s) > 0 && s[0] == '<' {
		gt := strings.IndexByte(s[1:], '>')
		if gt < 0 {
			return false
		}
		s = skipSpaces(s[gt+2:])
	}
	if len(s) == 0 {
		return false
	}
	if s[0] == '(' {
		return true
	}
	if strings.HasPrefix(s, "function") && (len(s) == len("function") || !isWordByte(s[len("function")])) {
		return true
	}
	if isIdentStart(s[0]) {
		_, rest, _ := parseJSIdent(s)
		rest = skipSpaces(rest)
		return strings.HasPrefix(rest, "=>")
	}
	return false
}

// parseVarDeclAssign parses ([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s* and returns
// the variable name and the trimmed RHS slice after '='.
func parseVarDeclAssign(s string) (name, rhs string, ok bool) {
	name, rest, ok := parseJSIdent(s)
	if !ok {
		return "", "", false
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 {
		return "", "", false
	}
	if rest[0] == ':' {
		rest = rest[1:]
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			return "", "", false
		}
		rest = rest[eq+1:]
	} else if rest[0] == '=' {
		rest = rest[1:]
	} else {
		return "", "", false
	}
	return name, skipSpaces(rest), true
}

func matchVarFnRHS(rhs string) bool {
	if strings.HasPrefix(rhs, "async") {
		if matchArrowOrFnRHS(skipSpaces(rhs[len("async"):])) {
			return true
		}
	}
	return matchArrowOrFnRHS(rhs)
}

// parseVarFnDeclAfterKeyword matches symbolExtractors[1] after (?:const|let|var)\s+.
func parseVarFnDeclAfterKeyword(s string) (string, bool) {
	name, rhs, ok := parseVarDeclAssign(s)
	if !ok {
		return "", false
	}
	if matchVarFnRHS(rhs) {
		return name, true
	}
	return "", false
}

// parseGoFuncDeclAfterFunc matches symbolExtractors[2] after func\s+:
// (?:\([^)]*\)\s*)?([A-Za-z_]\w*)(?:\[[^\]]*\])?\s*\(
func parseGoFuncDeclAfterFunc(p string) (string, bool) {
	if len(p) > 0 && p[0] == '(' {
		rp := strings.IndexByte(p[1:], ')')
		if rp < 0 {
			return "", false
		}
		p = skipSpaces(p[rp+2:])
	}
	name, rest, ok := parseWordIdent(p)
	if !ok {
		return "", false
	}
	if len(rest) > 0 && rest[0] == '[' {
		rb := strings.IndexByte(rest[1:], ']')
		if rb < 0 {
			return "", false
		}
		rest = rest[rb+2:]
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != '(' {
		return "", false
	}
	return name, true
}

// parseDefDeclAfterDef matches symbolExtractors[3] after def\s+:
// ([A-Za-z_]\w*)\s*\(
func parseDefDeclAfterDef(p string) (string, bool) {
	name, rest, ok := parseWordIdent(p)
	if !ok {
		return "", false
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != '(' {
		return "", false
	}
	return name, true
}

// parseDefDecl matches symbolExtractors[3]:
// ^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(
func parseDefDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "def")
	if !ok {
		return "", false
	}
	return parseDefDeclAfterDef(p)
}

// parseClassDeclAfterDefault matches (?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)
func parseClassDeclAfterDefault(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "abstract"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "class")
	if !ok {
		return "", false
	}
	name, _, ok := parseJSIdent(p)
	return name, ok
}

// parseClassDecl matches symbolExtractors[4]:
// ^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)
func parseClassDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "export"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "default"); ok {
		s = p
	}
	return parseClassDeclAfterDefault(s)
}

// parseGoTypeDeclAfterType matches symbolExtractors[5] after type\s+:
// ([A-Za-z_]\w*)(?:\[[^\]]*\])?\s+(?:struct|interface)\b
func parseGoTypeDeclAfterType(p string) (string, bool) {
	name, rest, ok := parseWordIdent(p)
	if !ok {
		return "", false
	}
	if len(rest) > 0 && rest[0] == '[' {
		rb := strings.IndexByte(rest[1:], ']')
		if rb < 0 {
			return "", false
		}
		rest = rest[rb+2:]
	}
	rest, ok = skipRequiredSpaces(rest)
	if !ok {
		return "", false
	}
	if strings.HasPrefix(rest, "struct") && (len(rest) == len("struct") || !isWordByte(rest[len("struct")])) {
		return name, true
	}
	if strings.HasPrefix(rest, "interface") && (len(rest) == len("interface") || !isWordByte(rest[len("interface")])) {
		return name, true
	}
	return "", false
}

// parseRustFnDeclAfterFn matches symbolExtractors[7] after fn\s+:
// ([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(
func parseRustFnDeclAfterFn(p string) (string, bool) {
	name, rest, ok := parseWordIdent(p)
	if !ok {
		return "", false
	}
	if len(rest) > 0 && rest[0] == '<' {
		gt := strings.IndexByte(rest[1:], '>')
		if gt < 0 {
			return "", false
		}
		rest = rest[gt+2:]
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != '(' {
		return "", false
	}
	return name, true
}

// parseRustFnDeclAfterAsync matches (?:unsafe\s+)?fn\s+([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(
func parseRustFnDeclAfterAsync(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "unsafe"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "fn")
	if !ok {
		return "", false
	}
	return parseRustFnDeclAfterFn(p)
}

// parseRustFnDeclAfterPub matches symbolExtractors[7] after "pub".
func parseRustFnDeclAfterPub(rest string) (string, bool) {
	var s string
	var ok bool
	if len(rest) > 0 && rest[0] == '(' {
		rp := strings.IndexByte(rest[1:], ')')
		if rp < 0 {
			return "", false
		}
		s, ok = skipRequiredSpaces(rest[rp+2:])
	} else {
		s, ok = skipRequiredSpaces(rest)
	}
	if !ok {
		return "", false
	}
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	return parseRustFnDeclAfterAsync(s)
}

// parseMethodPrefix consumes leading method modifiers starting from an already-parsed
// leading (tok, rest) pair and returns the method name and the slice starting
// immediately after the opening `(` of its parameter list.
// Matches: (?:(?:public|...|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\(
func parseMethodPrefix(tok, rest string) (name, afterLParen string, ok bool) {
	for isMethodModifier(tok) {
		afterWS, hasSpace := skipRequiredSpaces(rest)
		if !hasSpace || len(afterWS) == 0 || !isIdentStart(afterWS[0]) {
			break
		}
		tok, rest, _ = parseJSIdent(afterWS)
	}
	if len(rest) > 0 && rest[0] == '<' {
		gt := strings.IndexByte(rest[1:], '>')
		if gt < 0 {
			return "", "", false
		}
		rest = rest[gt+2:]
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != '(' {
		return "", "", false
	}
	return tok, rest[1:], true
}

// matchMethodDeclAfterLParen checks the slice after `(` for a closing `)` and
// a single-line method body `{` (optionally preceded by `: ReturnType`), matching
// the suffix of symbolExtractors[9]: [^)]*\)\s*(?::\s*[^={;]+)?\{.
func matchMethodDeclAfterLParen(afterLP string) (hasRParen, isMethod bool) {
	rp := strings.IndexByte(afterLP, ')')
	if rp < 0 {
		return false, false
	}
	rest := skipSpaces(afterLP[rp+1:])
	if len(rest) == 0 {
		return true, false
	}
	if rest[0] == '{' {
		return true, true
	}
	if rest[0] != ':' {
		return true, false
	}
	// Match (?::\s*[^={;]+)\{ — since \s is disjoint from {=, {, ;}, at least one
	// byte before '{' must be non-={;}, and no '=' or ';' may appear before '{'.
	rest = rest[1:]
	if len(rest) == 0 || rest[0] == '=' || rest[0] == '{' || rest[0] == ';' {
		return true, false
	}
	for i := 1; i < len(rest); i++ {
		switch rest[i] {
		case '{':
			return true, true
		case '=', ';':
			return true, false
		}
	}
	return true, false
}

// parseObjectMethodDecl matches symbolExtractors[10]:
// ^\s*([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?(?:function\b|\([^)]*\)\s*(?::\s*[^=]+)?=>)
func parseObjectMethodDecl(rest string) bool {
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != ':' {
		return false
	}
	rest = skipSpaces(rest[1:])
	if strings.HasPrefix(rest, "async") {
		rest = skipSpaces(rest[len("async"):])
	}
	if strings.HasPrefix(rest, "function") && (len(rest) == len("function") || !isWordByte(rest[len("function")])) {
		return true
	}
	if len(rest) == 0 || rest[0] != '(' {
		return false
	}
	rp := strings.IndexByte(rest[1:], ')')
	if rp < 0 {
		return false
	}
	rest = skipSpaces(rest[rp+2:])
	if strings.HasPrefix(rest, "=>") {
		return true
	}
	if len(rest) == 0 || rest[0] != ':' {
		return false
	}
	// Match (?::\s*[^=]+)=> — at least one non-'=' byte between ':' and '=>'.
	rest = rest[1:]
	eq := strings.IndexByte(rest, '=')
	return eq > 0 && eq+1 < len(rest) && rest[eq+1] == '>'
}

// leadingIdentToken extracts the first ASCII identifier token and the remaining
// suffix of line using the 256-byte asciiCharFlags table.
func leadingIdentToken(line string) (tok, rest string, ok bool) {
	n := len(line)
	i := 0
	for i < n && asciiCharFlags[line[i]]&asciiFlagSpace != 0 {
		i++
	}
	if i >= n || asciiCharFlags[line[i]]&asciiFlagIdentStart == 0 {
		return "", "", false
	}
	start := i
	i++
	for i < n && asciiCharFlags[line[i]]&asciiFlagIdentPart != 0 {
		i++
	}
	return line[start:i], line[i:], true
}

// acceptSymbolName returns (name, kind, handled=true, ok) where handled=true means an extractor
// matched (even if rejected by ignoredControlKeywords), so callers must stop without trying later rules.
func acceptSymbolName(name, kind string) (string, string, bool, bool) {
	if !isIgnoredControlKeyword(name) {
		return name, kind, true, true
	}
	return "", "", true, false
}

func matchExportSymbolLine(rest string) (name, kind string, handled, ok bool) {
	after, hasSpace := skipRequiredSpaces(rest)
	if !hasSpace {
		return "", "", false, false
	}
	tok2, rest2, ok2 := parseJSIdent(after)
	if !ok2 {
		return "", "", false, false
	}
	switch tok2 {
	case "default":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if n, matched := parseFunctionDeclAfterDefault(p); matched {
				return acceptSymbolName(n, "function")
			}
			if n, matched := parseClassDeclAfterDefault(p); matched {
				return acceptSymbolName(n, "class")
			}
		}
	case "async":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if n, matched := parseFunctionDeclFromFunction(p); matched {
				return acceptSymbolName(n, "function")
			}
		}
	case "function":
		if n, matched := parseFunctionDeclAfterFunction(rest2); matched {
			return acceptSymbolName(n, "function")
		}
	case "const", "let", "var":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if n, rhs, matched := parseVarDeclAssign(p); matched {
				if matchVarFnRHS(rhs) {
					return acceptSymbolName(n, "function")
				}
				return acceptSymbolName(n, "const")
			}
		}
	case "abstract":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if q, ok := consumeKeywordSpace(p, "class"); ok {
				if n, _, matched := parseJSIdent(q); matched {
					return acceptSymbolName(n, "class")
				}
			}
		}
	case "class":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if n, _, matched := parseJSIdent(p); matched {
				return acceptSymbolName(n, "class")
			}
		}
	case "interface":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if n, _, matched := parseJSIdent(p); matched {
				return acceptSymbolName(n, "interface")
			}
		}
	default:
		if strings.HasPrefix(tok2, "function") {
			if n, matched := parseFunctionDeclFromFunction(after); matched {
				return acceptSymbolName(n, "function")
			}
		}
	}
	return "", "", false, false
}

func matchAsyncSymbolLine(rest string, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	after, hasSpace := skipRequiredSpaces(rest)
	if !hasSpace {
		return "", "", false, false
	}
	if !isGo && !isRS {
		if n, matched := parseFunctionDeclFromFunction(after); matched {
			return acceptSymbolName(n, "function")
		}
	}
	if !isJS && !isGo && !isRS {
		if p, ok := consumeKeywordSpace(after, "def"); ok {
			if n, matched := parseDefDeclAfterDef(p); matched {
				return acceptSymbolName(n, "def")
			}
		}
	}
	if isRS || (!isJS && !isGo) {
		if n, matched := parseRustFnDeclAfterAsync(after); matched {
			return acceptSymbolName(n, "fn")
		}
	}
	return "", "", false, false
}

func matchKeywordSymbolLine(tok, rest string, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	switch tok {
	case "export":
		if !isGo && !isRS {
			return matchExportSymbolLine(rest)
		}
	case "default":
		if !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseFunctionDeclAfterDefault(p); matched {
					return acceptSymbolName(n, "function")
				}
				if n, matched := parseClassDeclAfterDefault(p); matched {
					return acceptSymbolName(n, "class")
				}
			}
		}
	case "async":
		return matchAsyncSymbolLine(rest, isJS, isGo, isRS)
	case "function":
		if !isGo && !isRS {
			if n, matched := parseFunctionDeclAfterFunction(rest); matched {
				return acceptSymbolName(n, "function")
			}
		}
		return "", "", true, false
	case "const", "let", "var":
		if !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseVarFnDeclAfterKeyword(p); matched {
					return acceptSymbolName(n, "function")
				}
			}
		}
	case "func":
		if !isJS && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseGoFuncDeclAfterFunc(p); matched {
					return acceptSymbolName(n, "func")
				}
			}
		}
		return "", "", true, false
	case "def":
		if !isJS && !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseDefDeclAfterDef(p); matched {
					return acceptSymbolName(n, "def")
				}
			}
		}
	case "class":
		if !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, _, matched := parseJSIdent(p); matched {
					return acceptSymbolName(n, "class")
				}
			}
		}
	case "abstract":
		if !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if q, ok := consumeKeywordSpace(p, "class"); ok {
					if n, _, matched := parseJSIdent(q); matched {
						return acceptSymbolName(n, "class")
					}
				}
			}
		}
	case "type":
		if !isJS && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseGoTypeDeclAfterType(p); matched {
					return acceptSymbolName(n, "type")
				}
			}
		}
	case "interface":
		if !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, _, matched := parseJSIdent(p); matched {
					return acceptSymbolName(n, "interface")
				}
			}
		}
	case "pub":
		if isRS || (!isJS && !isGo) {
			if n, matched := parseRustFnDeclAfterPub(rest); matched {
				return acceptSymbolName(n, "fn")
			}
		}
	case "unsafe":
		if isRS || (!isJS && !isGo) {
			if p, ok := skipRequiredSpaces(rest); ok {
				if q, ok := consumeKeywordSpace(p, "fn"); ok {
					if n, matched := parseRustFnDeclAfterFn(q); matched {
						return acceptSymbolName(n, "fn")
					}
				}
			}
		}
	case "fn":
		if isRS || (!isJS && !isGo) {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseRustFnDeclAfterFn(p); matched {
					return acceptSymbolName(n, "fn")
				}
			}
		}
	}
	return "", "", false, false
}

func matchMethodFallbackLine(tok, rest string) (name, kind string, isMultiline, ok bool) {
	nextByte := firstNonWSByte(rest)
	var prefixName string
	var prefixOK bool
	var hasRParen bool
	if isMethodModifier(tok) || nextByte == '(' || nextByte == '<' {
		var afterLP string
		prefixName, afterLP, prefixOK = parseMethodPrefix(tok, rest)
		if prefixOK {
			var isMethod bool
			hasRParen, isMethod = matchMethodDeclAfterLParen(afterLP)
			if isMethod {
				n, kd, _, ok := acceptSymbolName(prefixName, "method")
				return n, kd, false, ok
			}
		}
	}
	if nextByte == ':' {
		if parseObjectMethodDecl(rest) {
			n, kd, _, ok := acceptSymbolName(tok, "method")
			return n, kd, false, ok
		}
	}
	if prefixOK && !hasRParen && !isIgnoredControlKeyword(prefixName) {
		return prefixName, "method", true, true
	}
	return "", "", false, false
}

// matchSymbolLine parses line with zero-allocation byte parsers, preserving the
// exact match priority, extension guards, and ignoredControlKeywords semantics
// of symbolExtractors and multilineMethodStart.
func matchSymbolLine(line string, isJS, isGo, isRS bool) (name, kind string, isMultiline, ok bool) {
	tok, rest, ok := leadingIdentToken(line)
	if !ok {
		return "", "", false, false
	}
	if isIgnoredControlKeyword(tok) && tok != "func" && tok != "function" {
		return "", "", false, false
	}
	if n, kd, handled, matched := matchKeywordSymbolLine(tok, rest, isJS, isGo, isRS); handled {
		return n, kd, false, matched
	}
	return matchMethodFallbackLine(tok, rest)
}

func extractSmaliSymbols(lines []string) []symbolInfo {
	var out []symbolInfo
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, ".method ") && !strings.HasPrefix(trimmed, ".method\t") {
			continue
		}
		decl := trimmed
		if hash := strings.IndexByte(decl, '#'); hash >= 0 {
			decl = strings.TrimSpace(decl[:hash])
		}
		fields := strings.Fields(decl)
		if len(fields) < 2 {
			continue
		}
		tok := fields[len(fields)-1]
		name := tok
		sig := ""
		if paren := strings.IndexByte(tok, '('); paren > 0 {
			name = tok[:paren]
			sig = tok[paren:]
		}
		endIdx := len(lines) - 1
		for j := i + 1; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if t == ".end method" || strings.HasPrefix(t, ".end method ") || strings.HasPrefix(t, ".end method\t") || strings.HasPrefix(t, ".end method#") {
				endIdx = j
				break
			}
			if strings.HasPrefix(t, ".method ") || strings.HasPrefix(t, ".method\t") {
				endIdx = j - 1
				break
			}
		}
		out = append(out, symbolInfo{
			Name:      name,
			Kind:      "method",
			Signature: sig,
			Line:      i + 1,
			EndLine:   endIdx + 1,
		})
		i = endIdx
	}
	return out
}

func symbolSliceCapHint(lineCount, linesPerSym int) int {
	hint := lineCount/linesPerSym + 4
	if hint < 8 {
		return 8
	}
	if hint > 256 {
		return 256
	}
	return hint
}

func extractPythonSymbols(lines []string) []symbolInfo {
	type pyOpenSym struct {
		symIdx     int
		defIdx     int
		baseIndent int
	}
	var out []symbolInfo
	var stackBuf [16]pyOpenSym
	stack := stackBuf[:0]
	lastNonBlank := -1

	for i, line := range lines {
		indent := 0
		pos := 0
		n := len(line)
		for pos < n {
			c := line[pos]
			if c == ' ' {
				indent++
				pos++
			} else if c == '\t' {
				indent += 4
				pos++
			} else {
				break
			}
		}
		if pos == n {
			continue
		}
		rest := line[pos:]
		if c := rest[0]; c == '#' {
			lastNonBlank = i
			continue
		} else if c == '\r' || c == '\n' || c == '\f' || c == '\v' || c >= 0x80 {
			trimmed := strings.TrimSpace(rest)
			if trimmed == "" {
				continue
			}
			if trimmed[0] == '#' {
				lastNonBlank = i
				continue
			}
			rest = skipSpaces(rest)
		}

		for len(stack) > 0 && indent <= stack[len(stack)-1].baseIndent {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			endIdx := max(lastNonBlank, top.defIdx)
			out[top.symIdx].EndLine = endIdx + 1
		}
		lastNonBlank = i

		if len(rest) == 0 {
			continue
		}
		var name, kind string
		var matched bool
		switch rest[0] {
		case 'd', 'a':
			if sym, ok := parseDefDecl(rest); ok && !isIgnoredControlKeyword(sym) {
				name, kind, matched = sym, "def", true
			}
		case 'c':
			if sym, ok := parseClassDecl(rest); ok && !isIgnoredControlKeyword(sym) {
				name, kind, matched = sym, "class", true
			}
		}
		if matched {
			if out == nil {
				out = make([]symbolInfo, 0, symbolSliceCapHint(len(lines), 8))
			}
			symIdx := len(out)
			out = append(out, symbolInfo{
				Name:    name,
				Kind:    kind,
				Line:    i + 1,
				EndLine: i + 1,
			})
			stack = append(stack, pyOpenSym{
				symIdx:     symIdx,
				defIdx:     i,
				baseIndent: indent,
			})
		}
	}

	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		endIdx := max(lastNonBlank, top.defIdx)
		out[top.symIdx].EndLine = endIdx + 1
	}
	return out
}

type openBraceSym struct {
	symIdx    int
	baseBrace int
}

type pendingBraceSym struct {
	symIdx    int
	defIdx    int
	baseBrace int
	baseParen int
}

func pushOpenBraceSym(stack []openBraceSym, item openBraceSym) []openBraceSym {
	stack = append(stack, item)
	// Maintain monotonic non-decreasing baseBrace (almost always O(1) at top).
	for j := len(stack) - 1; j > 0 && stack[j].baseBrace < stack[j-1].baseBrace; j-- {
		stack[j], stack[j-1] = stack[j-1], stack[j]
	}
	return stack
}

func closeOpenBraceSyms(stack []openBraceSym, out []symbolInfo, cumBrace, lineNum int) []openBraceSym {
	for len(stack) > 0 && cumBrace <= stack[len(stack)-1].baseBrace {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		out[top.symIdx].EndLine = lineNum
	}
	return stack
}

func advancePendingBraceSyms(
	pending []pendingBraceSym,
	braceStack []openBraceSym,
	out []symbolInfo,
	line string,
	lineIdx int,
	sc lineScan,
	cumBrace, cumParen int,
) ([]pendingBraceSym, []openBraceSym) {
	trimmed := ""
	trimmedComputed := false
	w := 0
	for _, p := range pending {
		if sc.opened > 0 {
			if cumBrace <= p.baseBrace {
				out[p.symIdx].EndLine = lineIdx + 1
			} else {
				braceStack = pushOpenBraceSym(braceStack, openBraceSym{symIdx: p.symIdx, baseBrace: p.baseBrace})
			}
			continue
		}
		if lineIdx >= p.defIdx+15 || (lineIdx > p.defIdx && (cumParen-p.baseParen) <= 0 && lineIdx >= p.defIdx+2) {
			if !trimmedComputed {
				trimmed = strings.TrimSpace(line)
				trimmedComputed = true
			}
			if !strings.HasSuffix(trimmed, "{") && !strings.HasSuffix(trimmed, "=>") && !strings.HasSuffix(trimmed, ":") {
				out[p.symIdx].EndLine = p.defIdx + 1
				continue
			}
		}
		pending[w] = p
		w++
	}
	return pending[:w], braceStack
}

func extractBraceSymbols(rel, ext string, lines []string) []symbolInfo {
	if len(lines) == 0 {
		return nil
	}
	isJS := isJSOrTSExt(ext)
	isGo := ext == ".go"
	isRS := ext == ".rs"

	var ring lineScanRing
	ring.init(lines, isGo, isJS)

	var out []symbolInfo
	var braceStackBuf [32]openBraceSym
	braceStack := braceStackBuf[:0]
	var pendingBuf [8]pendingBraceSym
	pending := pendingBuf[:0]

	cumBrace := 0
	cumParen := 0

	for i, line := range lines {
		sc := ring.next(i)
		prevBrace := cumBrace
		prevParen := cumParen
		cumBrace += sc.delta
		cumParen += sc.parenDelta

		// 1. Resolve open brace-delimited blocks whose brace depth returned to <= baseBrace.
		if sc.delta < 0 && len(braceStack) > 0 {
			braceStack = closeOpenBraceSyms(braceStack, out, cumBrace, i+1)
		}

		// 2. Advance pending symbols waiting for their opening `{` or fallback termination.
		if len(pending) > 0 {
			pending, braceStack = advancePendingBraceSyms(pending, braceStack, out, line, i, sc, cumBrace, cumParen)
		}

		if !sc.atCode {
			continue
		}

		// 3. Match new symbol declarations on this line.
		name, kind, isMultiline, ok := matchSymbolLine(line, isJS, isGo, isRS)
		if !ok {
			continue
		}
		if isMultiline && !looksLikeMultilineMethod(lines, &ring, i, sc) {
			continue
		}

		if out == nil {
			out = make([]symbolInfo, 0, symbolSliceCapHint(len(lines), 16))
		}
		symIdx := len(out)
		out = append(out, symbolInfo{
			Name:    name,
			Kind:    kind,
			Line:    i + 1,
			EndLine: i + 1,
		})

		if sc.opened > 0 {
			if cumBrace <= prevBrace {
				out[symIdx].EndLine = i + 1
			} else {
				braceStack = pushOpenBraceSym(braceStack, openBraceSym{symIdx: symIdx, baseBrace: prevBrace})
			}
		} else {
			// Single-expression arrow function or one-liner ending on defIdx (e.g. `const f = x => x + 1;`).
			if (cumParen-prevParen) <= 0 && strings.HasSuffix(strings.TrimSpace(line), ";") {
				out[symIdx].EndLine = i + 1
			} else {
				pending = append(pending, pendingBraceSym{
					symIdx:    symIdx,
					defIdx:    i,
					baseBrace: prevBrace,
					baseParen: prevParen,
				})
			}
		}
	}

	// Any symbol still open at EOF ends on the last line of the file.
	eofLine := len(lines)
	for _, open := range braceStack {
		out[open.symIdx].EndLine = eofLine
	}
	for _, p := range pending {
		out[p.symIdx].EndLine = eofLine
	}

	return out
}

// supportsSymbolExtraction reports whether rel has a file extension for a
// supported code language. Non-code files (.log, .json, .csv, .txt, .yaml,
// .xml, .md, .bin, etc.) return false so symbol extraction skips brace scans.
func supportsSymbolExtraction(rel string) bool {
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".go",
		".js", ".mjs", ".cjs", ".jsx",
		".ts", ".mts", ".cts", ".tsx",
		".py", ".pyi",
		".rs",
		".smali",
		".java", ".kt", ".kts",
		".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx",
		".cs", ".swift", ".php", ".dart", ".scala", ".groovy", ".zig", ".sol":
		return true
	default:
		return false
	}
}

// tryExtractGoSymbols attempts Go symbol extraction when ext is ".go",
// falling back to joining lines only when text is empty.
func tryExtractGoSymbols(rel, ext, text string, lines []string) ([]symbolInfo, bool) {
	if ext != ".go" {
		return nil, false
	}
	if text == "" && len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}
	return extractGoSymbols(rel, text)
}

func extractSymbolsFromLinesNonAST(rel, ext string, lines []string) []symbolInfo {
	if ext == ".smali" {
		return extractSmaliSymbols(lines)
	}
	if ext == ".py" || ext == ".pyi" {
		return extractPythonSymbols(lines)
	}
	if !supportsSymbolExtraction(rel) {
		return nil
	}
	return extractBraceSymbols(rel, ext, lines)
}

// extractSymbols returns all top-level and nested symbol declarations with 1-based line ranges,
// skipping matches inside multi-line block comments and template/raw strings.
func extractSymbols(rel, text string) []symbolInfo {
	if !supportsSymbolExtraction(rel) {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(rel))
	if syms, ok := tryExtractGoSymbols(rel, ext, text, nil); ok {
		return syms
	}
	lines := strings.Split(text, "\n")
	return extractSymbolsFromLinesNonAST(rel, ext, lines)
}

func extractSymbolsWithText(rel, text string, lines []string) []symbolInfo {
	ext := strings.ToLower(filepath.Ext(rel))
	if syms, ok := tryExtractGoSymbols(rel, ext, text, lines); ok {
		return syms
	}
	return extractSymbolsFromLinesNonAST(rel, ext, lines)
}

func extractSymbolsFromLines(rel string, lines []string) []symbolInfo {
	ext := strings.ToLower(filepath.Ext(rel))
	if syms, ok := tryExtractGoSymbols(rel, ext, "", lines); ok {
		return syms
	}
	return extractSymbolsFromLinesNonAST(rel, ext, lines)
}
