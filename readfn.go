package main

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type readFnResult struct {
	Found       bool     `json:"found"`
	File        string   `json:"file"`
	Symbol      string   `json:"symbol"`
	Receiver    string   `json:"receiver,omitempty"`
	Signature   string   `json:"signature,omitempty"`
	StartLine   int      `json:"startLine,omitempty"`
	EndLine     int      `json:"endLine,omitempty"`
	Truncated   bool     `json:"truncated,omitempty"`
	Text        string   `json:"text,omitempty"`
	Matches     []int    `json:"matches,omitempty"`
	Suggestions []string `json:"suggestions,omitempty"`
}

type symbolInfo struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature,omitempty"`
	Line      int    `json:"line"`
	EndLine   int    `json:"endLine"`
}

type symbolSpec struct {
	re   *regexp.Regexp
	kind string
}

const (
	symSpecJSFunc = iota
	symSpecJSArrowOrFnVar
	symSpecGoFunc
	symSpecPyDef
	symSpecClass
	symSpecGoType
	symSpecInterface
	symSpecRustFn
	symSpecExportConst
	symSpecClassMethod
	symSpecObjMethod
)

var symbolExtractors = []symbolSpec{
	symSpecJSFunc:         {regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)`), "function"},
	symSpecJSArrowOrFnVar: {regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s*(?:async\s*)?(?:<[^>]*>\s*)?(?:\(|function\b|[A-Za-z_$][\w$]*\s*=>)`), "function"},
	symSpecGoFunc:         {regexp.MustCompile(`^\s*func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)(?:\[[^\]]*\])?\s*\(`), "func"},
	symSpecPyDef:          {regexp.MustCompile(`^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(`), "def"},
	symSpecClass:          {regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)`), "class"},
	symSpecGoType:         {regexp.MustCompile(`^\s*type\s+([A-Za-z_]\w*)(?:\[[^\]]*\])?\s+(?:struct|interface)\b`), "type"},
	symSpecInterface:      {regexp.MustCompile(`^\s*(?:export\s+)?interface\s+([A-Za-z_$][\w$]*)`), "interface"},
	symSpecRustFn:         {regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:unsafe\s+)?fn\s+([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(`), "fn"},
	symSpecExportConst:    {regexp.MustCompile(`^\s*export\s+(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=`), "const"},
	symSpecClassMethod:    {regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^={;]+)?\{`), "method"},
	symSpecObjMethod:      {regexp.MustCompile(`^\s*([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?(?:function\b|\([^)]*\)\s*(?::\s*[^=]+)?=>)`), "method"},
}

// multilineMethodStart catches method declarations whose parameter list spans multiple lines, e.g.:
//
//	public async buildMesh(
//	  cx: number,
//	  cz: number,
//	): Promise<void> {
var multilineMethodStart = regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*$`)

var ignoredControlKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"else": true, "return": true, "try": true, "finally": true, "with": true,
	"new": true, "typeof": true, "delete": true, "throw": true, "case": true,
	"func": true, "function": true,
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, ins, sub)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

func suggestFromSymbols(syms []symbolInfo, target string, maxSuggestions int) []string {
	seen := make(map[string]bool)
	var all []string
	for _, sym := range syms {
		if !ignoredControlKeywords[sym.Name] && !seen[sym.Name] {
			seen[sym.Name] = true
			all = append(all, sym.Name)
		}
	}
	if len(all) == 0 {
		return nil
	}
	tl := strings.ToLower(target)
	type scored struct {
		name  string
		score int
	}
	ranked := make([]scored, 0, len(all))
	for _, name := range all {
		nl := strings.ToLower(name)
		// Lower score is better.
		s := levenshtein(tl, nl) * 10
		if strings.HasPrefix(nl, tl) || strings.HasPrefix(tl, nl) {
			s -= 60
		} else if strings.Contains(nl, tl) || strings.Contains(tl, nl) {
			s -= 40
		}
		// Shared prefix length bonus (e.g. createPlayerEntity vs createPlayerForPeer)
		shared := 0
		for shared < len(tl) && shared < len(nl) && tl[shared] == nl[shared] {
			shared++
		}
		s -= shared * 4
		ranked = append(ranked, scored{name: name, score: s})
	}
	slices.SortFunc(ranked, func(a, b scored) int {
		if c := cmp.Compare(a.score, b.score); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	if len(ranked) > maxSuggestions {
		ranked = ranked[:maxSuggestions]
	}
	out := make([]string, len(ranked))
	for i, r := range ranked {
		out[i] = r.name
	}
	return out
}

// numberedPrefixExtraBytes returns the total extra width beyond 4 digits for
// "%4d" line numbers in [startLine, startLine+lineCount-1].
func numberedPrefixExtraBytes(startLine, lineCount int) int {
	if lineCount <= 0 {
		return 0
	}
	endLine := startLine + lineCount - 1
	extra := 0
	for threshold := 10000; threshold <= endLine; threshold *= 10 {
		first := max(startLine, threshold)
		extra += endLine - first + 1
		if threshold > endLine/10 {
			break
		}
	}
	return extra
}

// numberedLinesByteLen returns the exact byte length of formatNumberedLines(lines, 1)
// where lines = strings.Split(string(data), "\n"), dataLen = len(data), and lineCount = len(lines).
func numberedLinesByteLen(dataLen, lineCount int) int {
	if lineCount <= 0 {
		return 0
	}
	return dataLen + lineCount*6 + numberedPrefixExtraBytes(1, lineCount)
}

func formatNumberedLines(lines []string, startLine int) string {
	if len(lines) == 0 {
		return ""
	}
	total := len(lines)*7 + numberedPrefixExtraBytes(startLine, len(lines))
	for _, l := range lines {
		total += len(l)
	}
	var b strings.Builder
	b.Grow(total)
	for i, l := range lines {
		fmt.Fprintf(&b, "%4d: %s\n", startLine+i, l)
	}
	return strings.TrimSuffix(b.String(), "\n")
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

type lineTokenTracker struct {
	lastSigByte byte
	wordStart   int
	wordEnd     int
}

func (t *lineTokenTracker) setPunct(c byte) {
	t.lastSigByte = c
	t.wordStart = 0
	t.wordEnd = 0
}

func (t *lineTokenTracker) setWord(start, end int) {
	t.wordStart = start
	t.wordEnd = end
	t.lastSigByte = 'W'
}

func (t *lineTokenTracker) canLeadRegex(line string) bool {
	return isRegexLeadChar(t.lastSigByte) || (t.wordEnd > t.wordStart && isRegexLeadWord(line[t.wordStart:t.wordEnd]))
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
	'5':  braceCharIdent, '6': braceCharIdent, '7': braceCharIdent, '8': braceCharIdent, '9': braceCharIdent,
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
	var tok lineTokenTracker

	if st.inBlockComment {
		idx := strings.Index(line, "*/")
		if idx < 0 {
			return 0, 0, 0
		}
		st.inBlockComment = false
		i = idx + 2
	} else if st.inBacktick {
		var sig byte
		i, sig = st.scanBacktick(line, 0)
		if i >= n {
			return 0, 0, 0
		}
		tok.setPunct(sig)
	}

	isJS := st.isJS
	for i < n {
		c := line[i]
		cls := braceCharClass[c]
		if cls != braceCharSpecial {
			if isJS {
				switch cls {
				case braceCharIdent:
					wordStart := i
					i++
					for i < n && braceCharClass[line[i]] == braceCharIdent {
						i++
					}
					tok.setWord(wordStart, i)
					continue
				case braceCharSpace:
					// preserve lastSigByte and last word span across spaces
					i++
					continue
				default:
					tok.setPunct(c)
					i++
					continue
				}
			}
			i++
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
					i += 2 + idx + 2
					continue
				}
			}
			// JS regex literal heuristic
			if isJS && tok.canLeadRegex(line) {
				var closed bool
				i, closed = scanJSRegexLiteral(line, i+1)
				if closed {
					tok.setPunct('/')
				}
				continue
			}
			if isJS {
				tok.setPunct('/')
			}
			i++
		case '\'', '"':
			var closed bool
			i, closed = scanQuotedLiteral(line, i+1, c)
			if isJS && closed {
				tok.setPunct(c)
			}
		case '`':
			st.inBacktick = true
			var sig byte
			i, sig = st.scanBacktick(line, i+1)
			if isJS && !st.inBacktick {
				tok.setPunct(sig)
			}
		case '(':
			parenDelta++
			if isJS {
				tok.setPunct('(')
			}
			i++
		case ')':
			parenDelta--
			if isJS {
				tok.setPunct(')')
			}
			i++
		case '{':
			if len(st.tplExprDepths) > 0 {
				st.tplExprDepths[len(st.tplExprDepths)-1]++
			} else {
				opened++
				delta++
			}
			if isJS {
				tok.setPunct('{')
			}
			i++
		case '}':
			if len(st.tplExprDepths) > 0 {
				top := len(st.tplExprDepths) - 1
				st.tplExprDepths[top]--
				if st.tplExprDepths[top] == 0 {
					st.tplExprDepths = st.tplExprDepths[:top]
					st.inBacktick = true
					var sig byte
					i, sig = st.scanBacktick(line, i+1)
					if isJS {
						if !st.inBacktick {
							tok.setPunct(sig)
						} else {
							tok.setPunct('}')
						}
					}
					continue
				}
			} else {
				delta--
			}
			if isJS {
				tok.setPunct('}')
			}
			i++
		}
	}
	return opened, delta, parenDelta
}

func leadingIndent(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 4
		} else {
			break
		}
	}
	return n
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

func (r *lineScanRing) init(rel string, lines []string) {
	r.lines = lines
	r.st = newBraceScanState(rel)
	r.scanned = 0
}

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
func looksLikeMultilineMethod(lines []string, ring *lineScanRing, startIdx int) bool {
	parenDepth := 0
	maxLook := min(startIdx+15, len(lines))
	for i := startIdx; i < maxLook; i++ {
		sc := ring.at(i)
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

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\n'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func isWordStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isWordByte(c byte) bool {
	return isWordStart(c) || (c >= '0' && c <= '9')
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
	for i := 0; i < len(s); i++ {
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

// parseFunctionDecl matches symbolExtractors[0]:
// ^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "export"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "default"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	if !strings.HasPrefix(s, "function") {
		return "", false
	}
	s = skipSpaces(s[len("function"):])
	if len(s) > 0 && s[0] == '*' {
		s = skipSpaces(s[1:])
	}
	name, _, ok := parseJSIdent(s)
	return name, ok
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

// parseVarFnDecl matches symbolExtractors[1]:
// ^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s*(?:async\s*)?(?:<[^>]*>\s*)?(?:\(|function\b|[A-Za-z_$][\w$]*\s*=>)
func parseVarFnDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "export"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "const"); ok {
		s = p
	} else if p, ok := consumeKeywordSpace(s, "let"); ok {
		s = p
	} else if p, ok := consumeKeywordSpace(s, "var"); ok {
		s = p
	} else {
		return "", false
	}
	name, rest, ok := parseJSIdent(s)
	if !ok {
		return "", false
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 {
		return "", false
	}
	if rest[0] == ':' {
		rest = rest[1:]
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			return "", false
		}
		rest = rest[eq+1:]
	} else if rest[0] == '=' {
		rest = rest[1:]
	} else {
		return "", false
	}
	rest = skipSpaces(rest)
	if strings.HasPrefix(rest, "async") {
		if matchArrowOrFnRHS(skipSpaces(rest[len("async"):])) {
			return name, true
		}
	}
	if matchArrowOrFnRHS(rest) {
		return name, true
	}
	return "", false
}

// parseGoFuncDecl matches symbolExtractors[2]:
// ^\s*func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)(?:\[[^\]]*\])?\s*\(
func parseGoFuncDecl(s string) (string, bool) {
	p, ok := consumeKeywordSpace(s, "func")
	if !ok {
		return "", false
	}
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

// parseClassDecl matches symbolExtractors[4]:
// ^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)
func parseClassDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "export"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "default"); ok {
		s = p
	}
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

// parseGoTypeDecl matches symbolExtractors[5]:
// ^\s*type\s+([A-Za-z_]\w*)(?:\[[^\]]*\])?\s+(?:struct|interface)\b
func parseGoTypeDecl(s string) (string, bool) {
	p, ok := consumeKeywordSpace(s, "type")
	if !ok {
		return "", false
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

// parseInterfaceDecl matches symbolExtractors[6]:
// ^\s*(?:export\s+)?interface\s+([A-Za-z_$][\w$]*)
func parseInterfaceDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "export"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "interface")
	if !ok {
		return "", false
	}
	name, _, ok := parseJSIdent(p)
	return name, ok
}

// parseRustFnDecl matches symbolExtractors[7]:
// ^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:unsafe\s+)?fn\s+([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(
func parseRustFnDecl(s string) (string, bool) {
	if strings.HasPrefix(s, "pub") {
		p := s[len("pub"):]
		if len(p) > 0 && p[0] == '(' {
			rp := strings.IndexByte(p[1:], ')')
			if rp >= 0 {
				if after, ok := skipRequiredSpaces(p[rp+2:]); ok {
					s = after
				}
			}
		} else if after, ok := skipRequiredSpaces(p); ok {
			s = after
		}
	}
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "unsafe"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "fn")
	if !ok {
		return "", false
	}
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

// parseExportConstDecl matches symbolExtractors[8]:
// ^\s*export\s+(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=
func parseExportConstDecl(s string) (string, bool) {
	p, ok := consumeKeywordSpace(s, "export")
	if !ok {
		return "", false
	}
	if q, ok := consumeKeywordSpace(p, "const"); ok {
		p = q
	} else if q, ok := consumeKeywordSpace(p, "let"); ok {
		p = q
	} else if q, ok := consumeKeywordSpace(p, "var"); ok {
		p = q
	} else {
		return "", false
	}
	name, rest, ok := parseJSIdent(p)
	if !ok {
		return "", false
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 {
		return "", false
	}
	if rest[0] == ':' {
		eq := strings.IndexByte(rest[1:], '=')
		return name, eq > 0
	}
	return name, rest[0] == '='
}

// parseMethodPrefix consumes leading method modifiers and returns the method name
// and the slice starting immediately after the opening `(` of its parameter list.
// Matches: (?:(?:public|...|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\(
func parseMethodPrefix(s string) (name, afterLParen string, ok bool) {
	tok, rest, ok := parseJSIdent(s)
	if !ok {
		return "", "", false
	}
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

// parseMethodDecl matches symbolExtractors[9]:
// ^\s*(?:(?:public|...|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^={;]+)?\{
func parseMethodDecl(s string) (string, bool) {
	name, afterLP, ok := parseMethodPrefix(s)
	if !ok {
		return "", false
	}
	rp := strings.IndexByte(afterLP, ')')
	if rp < 0 {
		return "", false
	}
	rest := skipSpaces(afterLP[rp+1:])
	if len(rest) == 0 {
		return "", false
	}
	if rest[0] == '{' {
		return name, true
	}
	if rest[0] != ':' {
		return "", false
	}
	// Match (?::\s*[^={;]+)\{ — since \s is disjoint from {=, {, ;}, at least one
	// byte before '{' must be non-={;}, and no '=' or ';' may appear before '{'.
	rest = rest[1:]
	if len(rest) == 0 || rest[0] == '=' || rest[0] == '{' || rest[0] == ';' {
		return "", false
	}
	for i := 1; i < len(rest); i++ {
		switch rest[i] {
		case '{':
			return name, true
		case '=', ';':
			return "", false
		}
	}
	return "", false
}

// parseObjectMethodDecl matches symbolExtractors[10]:
// ^\s*([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?(?:function\b|\([^)]*\)\s*(?::\s*[^=]+)?=>)
func parseObjectMethodDecl(name, rest string) bool {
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

// parseMultilineMethodStart matches multilineMethodStart:
// ^\s*(?:(?:public|...|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*$
func parseMultilineMethodStart(s string) (string, bool) {
	name, afterLP, ok := parseMethodPrefix(s)
	if !ok {
		return "", false
	}
	if strings.IndexByte(afterLP, ')') >= 0 {
		return "", false
	}
	return name, true
}

func leadingIdentToken(line string) (s, tok, rest string, ok bool) {
	i := 0
	for i < len(line) && isASCIIWhitespace(line[i]) {
		i++
	}
	if i >= len(line) || !isIdentStart(line[i]) {
		return "", "", "", false
	}
	s = line[i:]
	k := 1
	for k < len(s) && isIdentPart(s[k]) {
		k++
	}
	return s, s[:k], s[k:], true
}

// acceptSymbolName returns (name, kind, handled=true, ok) where handled=true means an extractor
// matched (even if rejected by ignoredControlKeywords), so callers must stop without trying later rules.
func acceptSymbolName(name, kind string) (string, string, bool, bool) {
	if !ignoredControlKeywords[name] {
		return name, kind, true, true
	}
	return "", "", true, false
}

func matchPythonSymbolLine(s, tok string) (name, kind string, isMultiline, ok bool) {
	switch tok {
	case "def", "async":
		if n, matched := parseDefDecl(s); matched && !ignoredControlKeywords[n] {
			return n, "def", false, true
		}
	case "class":
		if n, matched := parseClassDecl(s); matched && !ignoredControlKeywords[n] {
			return n, "class", false, true
		}
	}
	return "", "", false, false
}

func matchExportSymbolLine(s string) (name, kind string, handled, ok bool) {
	if n, matched := parseFunctionDecl(s); matched {
		return acceptSymbolName(n, "function")
	}
	if n, matched := parseVarFnDecl(s); matched {
		return acceptSymbolName(n, "function")
	}
	if n, matched := parseClassDecl(s); matched {
		return acceptSymbolName(n, "class")
	}
	if n, matched := parseInterfaceDecl(s); matched {
		return acceptSymbolName(n, "interface")
	}
	if n, matched := parseExportConstDecl(s); matched {
		return acceptSymbolName(n, "const")
	}
	return "", "", false, false
}

func matchAsyncSymbolLine(s string, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	if !isGo && !isRS {
		if n, matched := parseFunctionDecl(s); matched {
			return acceptSymbolName(n, "function")
		}
	}
	if !isJS && !isGo && !isRS {
		if n, matched := parseDefDecl(s); matched {
			return acceptSymbolName(n, "def")
		}
	}
	if isRS || (!isJS && !isGo) {
		if n, matched := parseRustFnDecl(s); matched {
			return acceptSymbolName(n, "fn")
		}
	}
	return "", "", false, false
}

func matchKeywordSymbolLine(s, tok, ext string) (name, kind string, handled, ok bool) {
	isJS := isJSOrTSExt(ext)
	isGo := ext == ".go"
	isRS := ext == ".rs"

	switch tok {
	case "export":
		if !isGo && !isRS {
			return matchExportSymbolLine(s)
		}
	case "default":
		if !isGo && !isRS {
			if n, matched := parseFunctionDecl(s); matched {
				return acceptSymbolName(n, "function")
			}
			if n, matched := parseClassDecl(s); matched {
				return acceptSymbolName(n, "class")
			}
		}
	case "async":
		return matchAsyncSymbolLine(s, isJS, isGo, isRS)
	case "function":
		if !isGo && !isRS {
			if n, matched := parseFunctionDecl(s); matched {
				return acceptSymbolName(n, "function")
			}
		}
		return "", "", true, false
	case "const", "let", "var":
		if !isGo && !isRS {
			if n, matched := parseVarFnDecl(s); matched {
				return acceptSymbolName(n, "function")
			}
		}
	case "func":
		if !isJS && !isRS {
			if n, matched := parseGoFuncDecl(s); matched {
				return acceptSymbolName(n, "func")
			}
		}
		return "", "", true, false
	case "def":
		if !isJS && !isGo && !isRS {
			if n, matched := parseDefDecl(s); matched {
				return acceptSymbolName(n, "def")
			}
		}
	case "class":
		if !isGo && !isRS {
			if n, matched := parseClassDecl(s); matched {
				return acceptSymbolName(n, "class")
			}
		}
	case "abstract":
		if !isGo && !isRS {
			if n, matched := parseClassDecl(s); matched {
				return acceptSymbolName(n, "class")
			}
		}
	case "type":
		if !isJS && !isRS {
			if n, matched := parseGoTypeDecl(s); matched {
				return acceptSymbolName(n, "type")
			}
		}
	case "interface":
		if !isGo && !isRS {
			if n, matched := parseInterfaceDecl(s); matched {
				return acceptSymbolName(n, "interface")
			}
		}
	case "pub", "unsafe", "fn":
		if isRS || (!isJS && !isGo) {
			if n, matched := parseRustFnDecl(s); matched {
				return acceptSymbolName(n, "fn")
			}
		}
	}
	return "", "", false, false
}

func matchMethodFallbackLine(s, tok, rest string) (name, kind string, isMultiline, ok bool) {
	nextByte := firstNonWSByte(rest)
	mod := isMethodModifier(tok)
	if mod || nextByte == '(' || nextByte == '<' {
		if n, matched := parseMethodDecl(s); matched {
			n, kd, _, ok := acceptSymbolName(n, "method")
			return n, kd, false, ok
		}
	}
	if nextByte == ':' {
		if parseObjectMethodDecl(tok, rest) {
			n, kd, _, ok := acceptSymbolName(tok, "method")
			return n, kd, false, ok
		}
	}
	if mod || nextByte == '(' || nextByte == '<' {
		if n, matched := parseMultilineMethodStart(s); matched {
			if !ignoredControlKeywords[n] {
				return n, "method", true, true
			}
		}
	}
	return "", "", false, false
}

// matchSymbolLine parses line with zero-allocation byte parsers, preserving the
// exact match priority, extension guards, and ignoredControlKeywords semantics
// of symbolExtractors and multilineMethodStart.
func matchSymbolLine(line, ext string, isPy bool) (name, kind string, isMultiline, ok bool) {
	s, tok, rest, ok := leadingIdentToken(line)
	if !ok {
		return "", "", false, false
	}
	if ignoredControlKeywords[tok] && tok != "func" && tok != "function" {
		return "", "", false, false
	}
	if isPy {
		return matchPythonSymbolLine(s, tok)
	}
	if n, kd, handled, matched := matchKeywordSymbolLine(s, tok, ext); handled {
		return n, kd, false, matched
	}
	return matchMethodFallbackLine(s, tok, rest)
}

func buildFnResultMeta(rel, symbol string, totalLines, defIdx, endIdx, maxLines int, matches []int) readFnResult {
	if maxLines <= 0 {
		maxLines = 200
	}
	if maxLines > 1000 {
		maxLines = 1000
	}
	// Include 2 lines of surrounding context above and below so adjacent declarations/TDZ are visible.
	startIdx := max(defIdx-2, 0)
	ctxEndIdx := endIdx + 2
	if ctxEndIdx >= totalLines {
		ctxEndIdx = totalLines - 1
	}

	truncated := false
	if ctxEndIdx-startIdx+1 > maxLines {
		ctxEndIdx = startIdx + maxLines - 1
		truncated = true
	}

	res := readFnResult{
		Found:     true,
		File:      rel,
		Symbol:    symbol,
		StartLine: startIdx + 1,
		EndLine:   ctxEndIdx + 1,
		Truncated: truncated,
	}
	if len(matches) > 1 {
		res.Matches = matches
	}
	return res
}

func formatFnResultText(lines []string, startLine, endLine int) string {
	if startLine < 1 || endLine < startLine || startLine > len(lines) {
		return ""
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	return formatNumberedLines(lines[startLine-1:endLine], startLine)
}

func buildFnResult(rel, symbol string, lines []string, defIdx, endIdx, maxLines int, matches []int) readFnResult {
	res := buildFnResultMeta(rel, symbol, len(lines), defIdx, endIdx, maxLines, matches)
	res.Text = formatFnResultText(lines, res.StartLine, res.EndLine)
	return res
}

// extractSymbols returns all top-level and nested symbol declarations with 1-based line ranges,
// skipping matches inside multi-line block comments and template/raw strings.
func formatGoReceiverType(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + formatGoReceiverType(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return formatGoReceiverType(e.X) + "[" + formatGoReceiverType(e.Index) + "]"
	case *ast.IndexListExpr:
		parts := make([]string, len(e.Indices))
		for i, idx := range e.Indices {
			parts[i] = formatGoReceiverType(idx)
		}
		return formatGoReceiverType(e.X) + "[" + strings.Join(parts, ", ") + "]"
	case *ast.SelectorExpr:
		return formatGoReceiverType(e.X) + "." + e.Sel.Name
	default:
		return ""
	}
}

func extractGoSymbolsAST(rel, src string) ([]symbolInfo, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil || file == nil {
		return nil, false
	}
	var out []symbolInfo
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			kind := "func"
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				recv = formatGoReceiverType(d.Recv.List[0].Type)
			}
			startLine := fset.Position(d.Pos()).Line
			endLine := max(fset.Position(d.End()).Line, startLine)
			out = append(out, symbolInfo{
				Name:     d.Name.Name,
				Kind:     kind,
				Receiver: recv,
				Line:     startLine,
				EndLine:  endLine,
			})
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, sp := range d.Specs {
					ts, ok := sp.(*ast.TypeSpec)
					if !ok || ts.Name == nil || ts.Name.Name == "_" {
						continue
					}
					startLine := fset.Position(ts.Pos()).Line
					endLine := max(fset.Position(ts.End()).Line, startLine)
					out = append(out, symbolInfo{
						Name:    ts.Name.Name,
						Kind:    "type",
						Line:    startLine,
						EndLine: endLine,
					})
				}
			case token.CONST, token.VAR:
				kind := "const"
				if d.Tok == token.VAR {
					kind = "var"
				}
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					startLine := fset.Position(vs.Pos()).Line
					endLine := max(fset.Position(vs.End()).Line, startLine)
					for _, id := range vs.Names {
						if id == nil || id.Name == "_" {
							continue
						}
						out = append(out, symbolInfo{
							Name:    id.Name,
							Kind:    kind,
							Line:    startLine,
							EndLine: endLine,
						})
					}
				}
			}
		}
	}
	slices.SortStableFunc(out, func(a, b symbolInfo) int {
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.EndLine, b.EndLine)
	})
	return out, true
}

type goDeclScanner struct {
	rel        string
	src        []byte
	fset       *token.FileSet
	file       *token.File
	baseOffset int
	baseLine   int
	s          scanner.Scanner
	errHandler scanner.ErrorHandler
	hadErr     bool
	pos        token.Pos
	tok        token.Token
	lit        string
	nameBuf    []string
}

func (g *goDeclScanner) next() {
	g.pos, g.tok, g.lit = g.s.Scan()
}

func (g *goDeclScanner) line(pos token.Pos) int {
	return g.baseLine + g.file.Line(pos)
}

func (g *goDeclScanner) tokenEndLine(pos token.Pos, lit string) int {
	if len(lit) > 1 && lit[0] == '`' {
		return g.baseLine + g.file.Line(pos+token.Pos(len(lit)-1))
	}
	return g.baseLine + g.file.Line(pos)
}

func (g *goDeclScanner) initAt(offset, line int) {
	g.baseOffset = offset
	g.baseLine = line - 1
	sub := g.src[offset:]
	g.file = g.fset.AddFile(g.rel, g.fset.Base(), len(sub))
	g.s.Init(g.file, sub, g.errHandler, 0)
}

// skipBraces skips a balanced `{ ... }` block starting at the current
// token.LBRACE without allocating per-token strings inside the body, then
// re-syncs go/scanner at the closing `}` to preserve automatic semicolon
// insertion. On success, g.tok is the token immediately following the matching
// `}` and endLine is the 1-based line number of that `}`.
func (g *goDeclScanner) skipBraces() (int, bool) {
	if g.tok != token.LBRACE {
		return 0, false
	}
	lbraceOff := g.baseOffset + g.file.Offset(g.pos)
	lbraceLine := g.line(g.pos)
	src := g.src
	n := len(src)

	braceDepth := 1
	parenDepth := 0
	brackDepth := 0
	newlines := 0

	for i := lbraceOff + 1; i < n; {
		b := src[i]
		switch b {
		case '\n':
			newlines++
			i++
		case '/':
			if i+1 < n {
				next := src[i+1]
				if next == '/' {
					if i+7 <= n && string(src[i:i+6]) == "//line" && (src[i+6] == ' ' || src[i+6] == '\t') {
						return 0, false
					}
					i += 2
					for i < n && src[i] != '\n' {
						i++
					}
					continue
				}
				if next == '*' {
					if i+7 <= n && string(src[i:i+6]) == "/*line" && (src[i+6] == ' ' || src[i+6] == '\t') {
						return 0, false
					}
					i += 2
					closed := false
					for i+1 < n {
						if src[i] == '\n' {
							newlines++
						} else if src[i] == '*' && src[i+1] == '/' {
							i += 2
							closed = true
							break
						}
						i++
					}
					if !closed {
						return 0, false
					}
					continue
				}
			}
			i++
		case '"', '\'':
			quote := b
			i++
			closed := false
			for i < n {
				c := src[i]
				if c == '\\' {
					if i+1 >= n || src[i+1] == '\n' {
						return 0, false
					}
					i += 2
					continue
				}
				if c == '\n' {
					return 0, false
				}
				if c == quote {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return 0, false
			}
		case '`':
			i++
			closed := false
			for i < n {
				c := src[i]
				if c == '\n' {
					newlines++
				} else if c == '`' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return 0, false
			}
		case '{':
			braceDepth++
			i++
		case '}':
			braceDepth--
			if braceDepth == 0 {
				if parenDepth != 0 || brackDepth != 0 {
					return 0, false
				}
				endLine := lbraceLine + newlines
				g.initAt(i, endLine)
				g.next() // consume '}' so go/scanner sets insertSemi=true
				if g.hadErr || g.tok != token.RBRACE {
					return 0, false
				}
				g.next()
				return endLine, true
			}
			i++
		case '(':
			parenDepth++
			i++
		case ')':
			parenDepth--
			if parenDepth < 0 {
				return 0, false
			}
			i++
		case '[':
			brackDepth++
			i++
		case ']':
			brackDepth--
			if brackDepth < 0 {
				return 0, false
			}
			i++
		default:
			i++
		}
	}
	return 0, false
}

func (g *goDeclScanner) skipImportDecl() bool {
	g.next()
	if g.hadErr {
		return false
	}
	if g.tok == token.LPAREN {
		g.next()
		for g.tok != token.RPAREN {
			if g.hadErr || g.tok == token.EOF {
				return false
			}
			if g.tok == token.IDENT || g.tok == token.PERIOD {
				g.next()
			}
			if g.hadErr || g.tok != token.STRING {
				return false
			}
			g.next()
			if g.tok == token.SEMICOLON {
				g.next()
			} else if g.tok != token.RPAREN {
				return false
			}
		}
		g.next() // consume ')'
		if g.tok == token.SEMICOLON {
			g.next()
		}
		return !g.hadErr
	}
	if g.tok == token.IDENT || g.tok == token.PERIOD {
		g.next()
	}
	if g.hadErr || g.tok != token.STRING {
		return false
	}
	g.next()
	if g.tok == token.SEMICOLON {
		g.next()
	} else if g.tok != token.EOF {
		return false
	}
	return !g.hadErr
}

// parseReceiverType formats a receiver type expression identically to
// formatGoReceiverType (StarExpr, Ident, SelectorExpr, IndexExpr, IndexListExpr).
func (g *goDeclScanner) parseReceiverType() (string, bool) {
	if g.hadErr {
		return "", false
	}
	if g.tok == token.MUL {
		g.next()
		inner, ok := g.parseReceiverType()
		if !ok {
			return "", false
		}
		return "*" + inner, true
	}
	if g.tok != token.IDENT {
		return "", false
	}
	name := g.lit
	g.next()
	return g.parseReceiverTypeSuffix(name)
}

func (g *goDeclScanner) parseReceiverTypeSuffix(base string) (string, bool) {
	for {
		if g.hadErr {
			return "", false
		}
		switch g.tok {
		case token.PERIOD:
			g.next()
			if g.hadErr || g.tok != token.IDENT {
				return "", false
			}
			base = base + "." + g.lit
			g.next()
		case token.LBRACK:
			g.next()
			var parts []string
			for g.tok != token.RBRACK {
				part, ok := g.parseReceiverType()
				if !ok {
					return "", false
				}
				parts = append(parts, part)
				if g.tok == token.COMMA {
					g.next()
				} else if g.tok != token.RBRACK {
					return "", false
				}
			}
			if len(parts) == 0 {
				return "", false
			}
			g.next() // consume ']'
			base = base + "[" + strings.Join(parts, ", ") + "]"
		default:
			return base, true
		}
	}
}

func (g *goDeclScanner) parseReceiver() (string, bool) {
	if g.tok != token.LPAREN {
		return "", false
	}
	g.next()
	if g.hadErr {
		return "", false
	}
	var recv string
	var ok bool
	switch g.tok {
	case token.MUL:
		recv, ok = g.parseReceiverType()
	case token.IDENT:
		first := g.lit
		g.next()
		if g.hadErr {
			return "", false
		}
		switch g.tok {
		case token.RPAREN:
			recv, ok = first, true
		case token.PERIOD, token.LBRACK:
			recv, ok = g.parseReceiverTypeSuffix(first)
		case token.MUL, token.IDENT:
			recv, ok = g.parseReceiverType()
		default:
			return "", false
		}
	default:
		return "", false
	}
	if !ok || g.hadErr || g.tok != token.RPAREN {
		return "", false
	}
	g.next() // consume ')'
	return recv, true
}

func (g *goDeclScanner) parseFuncDecl(out *[]symbolInfo) bool {
	startLine := g.line(g.pos)
	g.next()
	if g.hadErr {
		return false
	}

	kind := "func"
	recv := ""
	if g.tok == token.LPAREN {
		var ok bool
		recv, ok = g.parseReceiver()
		if !ok {
			return false
		}
		kind = "method"
	}

	if g.hadErr || g.tok != token.IDENT {
		return false
	}
	name := g.lit
	lastLine := g.line(g.pos)
	prevTok := g.tok
	g.next()

	parenDepth := 0
	brackDepth := 0
	seenParams := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		if parenDepth == 0 && brackDepth == 0 {
			switch g.tok {
			case token.LBRACE:
				if prevTok == token.STRUCT || prevTok == token.INTERFACE {
					rbraceLine, ok := g.skipBraces()
					if !ok {
						return false
					}
					lastLine = rbraceLine
					prevTok = token.RBRACE
					continue
				}
				if !seenParams {
					return false
				}
				endLine, ok := g.skipBraces()
				if !ok {
					return false
				}
				if g.tok == token.SEMICOLON {
					g.next()
				}
				endLine = max(endLine, startLine)
				*out = append(*out, symbolInfo{
					Name:     name,
					Kind:     kind,
					Receiver: recv,
					Line:     startLine,
					EndLine:  endLine,
				})
				return true
			case token.SEMICOLON, token.EOF:
				if !seenParams {
					return false
				}
				if g.tok == token.SEMICOLON {
					g.next()
				}
				endLine := max(lastLine, startLine)
				*out = append(*out, symbolInfo{
					Name:     name,
					Kind:     kind,
					Receiver: recv,
					Line:     startLine,
					EndLine:  endLine,
				})
				return true
			case token.PACKAGE, token.IMPORT, token.TYPE, token.CONST, token.VAR:
				return false
			}
		}
		if g.tok == token.EOF {
			return false
		}

		switch g.tok {
		case token.LBRACE:
			rbraceLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			lastLine = rbraceLine
			prevTok = token.RBRACE
			continue
		case token.LPAREN:
			if parenDepth == 0 && brackDepth == 0 {
				seenParams = true
			}
			parenDepth++
		case token.RPAREN:
			parenDepth--
			if parenDepth < 0 {
				return false
			}
		case token.LBRACK:
			brackDepth++
		case token.RBRACK:
			brackDepth--
			if brackDepth < 0 {
				return false
			}
		}

		lastLine = g.tokenEndLine(g.pos, g.lit)
		prevTok = g.tok
		g.next()
	}
}

func (g *goDeclScanner) parseTypeSpec(grouped bool, out *[]symbolInfo) bool {
	if g.hadErr || g.tok != token.IDENT {
		return false
	}
	name := g.lit
	startLine := g.line(g.pos)
	lastLine := startLine
	g.next()

	parenDepth := 0
	brackDepth := 0
	seenTypeTok := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		if parenDepth == 0 && brackDepth == 0 {
			switch g.tok {
			case token.SEMICOLON:
				g.next()
				goto done
			case token.EOF:
				if grouped {
					return false
				}
				goto done
			case token.RPAREN:
				if grouped {
					goto done
				}
				return false
			case token.PACKAGE, token.IMPORT, token.TYPE, token.CONST, token.VAR:
				return false
			}
		}
		if g.tok == token.EOF {
			return false
		}

		seenTypeTok = true
		switch g.tok {
		case token.LBRACE:
			rbraceLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			lastLine = rbraceLine
			continue
		case token.LPAREN:
			parenDepth++
		case token.RPAREN:
			parenDepth--
			if parenDepth < 0 {
				return false
			}
		case token.LBRACK:
			brackDepth++
		case token.RBRACK:
			brackDepth--
			if brackDepth < 0 {
				return false
			}
		}

		lastLine = g.tokenEndLine(g.pos, g.lit)
		g.next()
	}

done:
	if !seenTypeTok {
		return false
	}
	if name != "_" {
		endLine := max(lastLine, startLine)
		*out = append(*out, symbolInfo{
			Name:    name,
			Kind:    "type",
			Line:    startLine,
			EndLine: endLine,
		})
	}
	return true
}

func (g *goDeclScanner) parseTypeDecl(out *[]symbolInfo) bool {
	g.next()
	if g.hadErr {
		return false
	}
	if g.tok == token.LPAREN {
		g.next()
		for g.tok != token.RPAREN {
			if g.hadErr || g.tok == token.EOF {
				return false
			}
			if !g.parseTypeSpec(true, out) {
				return false
			}
		}
		g.next() // consume ')'
		if g.tok == token.SEMICOLON {
			g.next()
		}
		return !g.hadErr
	}
	return g.parseTypeSpec(false, out)
}

func (g *goDeclScanner) parseValueSpec(kind string, grouped bool, out *[]symbolInfo) bool {
	if g.hadErr || g.tok != token.IDENT {
		return false
	}
	startLine := g.line(g.pos)
	lastLine := startLine
	lastTok := g.tok
	names := g.nameBuf[:0]
	names = append(names, g.lit)
	g.next()

	for g.tok == token.COMMA {
		g.next()
		if g.hadErr || g.tok != token.IDENT {
			return false
		}
		names = append(names, g.lit)
		lastLine = g.line(g.pos)
		lastTok = g.tok
		g.next()
	}
	g.nameBuf = names

	parenDepth := 0
	brackDepth := 0
	seenRest := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		if parenDepth == 0 && brackDepth == 0 {
			switch g.tok {
			case token.SEMICOLON:
				g.next()
				goto done
			case token.EOF:
				if grouped {
					return false
				}
				goto done
			case token.RPAREN:
				if grouped {
					goto done
				}
				return false
			case token.PACKAGE, token.IMPORT, token.TYPE, token.CONST, token.VAR:
				return false
			}
		}
		if g.tok == token.EOF {
			return false
		}

		if lastTok == token.FUNC && g.tok != token.LPAREN {
			return false
		}
		seenRest = true
		switch g.tok {
		case token.LBRACE:
			rbraceLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			lastLine = rbraceLine
			lastTok = token.RBRACE
			continue
		case token.LPAREN:
			parenDepth++
		case token.RPAREN:
			parenDepth--
			if parenDepth < 0 {
				return false
			}
		case token.LBRACK:
			brackDepth++
		case token.RBRACK:
			brackDepth--
			if brackDepth < 0 {
				return false
			}
		}

		lastLine = g.tokenEndLine(g.pos, g.lit)
		lastTok = g.tok
		g.next()
	}

done:
	if lastTok == token.ASSIGN {
		return false
	}
	if !seenRest && (kind == "var" || !grouped) {
		return false
	}
	endLine := max(lastLine, startLine)
	for _, name := range names {
		if name == "_" {
			continue
		}
		*out = append(*out, symbolInfo{
			Name:    name,
			Kind:    kind,
			Line:    startLine,
			EndLine: endLine,
		})
	}
	return true
}

func (g *goDeclScanner) parseValueDecl(kind string, out *[]symbolInfo) bool {
	g.next()
	if g.hadErr {
		return false
	}
	if g.tok == token.LPAREN {
		g.next()
		for g.tok != token.RPAREN {
			if g.hadErr || g.tok == token.EOF {
				return false
			}
			if !g.parseValueSpec(kind, true, out) {
				return false
			}
		}
		g.next() // consume ')'
		if g.tok == token.SEMICOLON {
			g.next()
		}
		return !g.hadErr
	}
	return g.parseValueSpec(kind, false, out)
}

// extractGoSymbolsScan extracts top-level Go declarations using go/scanner and
// go/token without building full ASTs for function bodies. It returns (nil, false)
// on any lexical error, unbalanced delimiter, or unsupported/malformed syntax so
// callers can fall back to extractGoSymbolsAST.
func extractGoSymbolsScan(rel, src string) ([]symbolInfo, bool) {
	var g goDeclScanner
	g.rel = rel
	g.src = []byte(src)
	g.fset = token.NewFileSet()
	g.errHandler = func(_ token.Position, _ string) {
		g.hadErr = true
	}
	g.initAt(0, 1)

	g.next()
	if g.hadErr || g.tok != token.PACKAGE {
		return nil, false
	}
	g.next()
	if g.hadErr || g.tok != token.IDENT {
		return nil, false
	}
	g.next()
	if g.tok == token.SEMICOLON {
		g.next()
	} else if g.tok != token.EOF {
		return nil, false
	}

	var out []symbolInfo
	seenNonImport := false
	for g.tok != token.EOF {
		if g.hadErr {
			return nil, false
		}
		switch g.tok {
		case token.IMPORT:
			if seenNonImport || !g.skipImportDecl() {
				return nil, false
			}
		case token.FUNC:
			seenNonImport = true
			if !g.parseFuncDecl(&out) {
				return nil, false
			}
		case token.TYPE:
			seenNonImport = true
			if !g.parseTypeDecl(&out) {
				return nil, false
			}
		case token.CONST:
			seenNonImport = true
			if !g.parseValueDecl("const", &out) {
				return nil, false
			}
		case token.VAR:
			seenNonImport = true
			if !g.parseValueDecl("var", &out) {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	if g.hadErr {
		return nil, false
	}

	slices.SortStableFunc(out, func(a, b symbolInfo) int {
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.EndLine, b.EndLine)
	})
	return out, true
}

func extractGoSymbols(rel, src string) ([]symbolInfo, bool) {
	if syms, ok := extractGoSymbolsScan(rel, src); ok {
		return syms, true
	}
	return extractGoSymbolsAST(rel, src)
}

var (
	goKwPackage = []byte("package")
	goKwImport  = []byte("import")
	goKwFunc    = []byte("func")
	goKwType    = []byte("type")
	goKwConst   = []byte("const")
	goKwVar     = []byte("var")
)

func isGoIdentStart(data []byte, i int) (int, bool) {
	b := data[i]
	if b < utf8.RuneSelf {
		return 1, (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
	}
	r, size := utf8.DecodeRune(data[i:])
	if r == utf8.RuneError && size == 1 {
		return 1, false
	}
	return size, unicode.IsLetter(r)
}

func isGoIdentContinue(data []byte, i int) (int, bool) {
	b := data[i]
	if b < utf8.RuneSelf {
		return 1, (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	r, size := utf8.DecodeRune(data[i:])
	if r == utf8.RuneError && size == 1 {
		return 1, false
	}
	return size, unicode.IsLetter(r) || unicode.IsDigit(r)
}

func skipGoComment(data []byte, i int) (int, bool) {
	n := len(data)
	if data[i+1] == '/' {
		i += 2
		for i < n && data[i] != '\n' {
			i++
		}
		return i, true
	}
	i += 2
	for i+1 < n {
		if data[i] == '*' && data[i+1] == '/' {
			return i + 2, true
		}
		i++
	}
	return i, false
}

func skipGoQuotedLiteral(data []byte, i int) (int, bool) {
	n := len(data)
	quote := data[i]
	i++
	for i < n {
		c := data[i]
		if c == '\\' {
			if i+1 >= n {
				return i, false
			}
			i += 2
			continue
		}
		if c == '\n' {
			return i, false
		}
		if c == quote {
			return i + 1, true
		}
		i++
	}
	return i, false
}

func skipGoRawString(data []byte, i int) (int, bool) {
	n := len(data)
	i++
	for i < n {
		if data[i] == '`' {
			return i + 1, true
		}
		i++
	}
	return i, false
}

func scanGoIdent(data []byte, i int) (int, bool) {
	step, ok := isGoIdentStart(data, i)
	if !ok {
		return i, false
	}
	n := len(data)
	i += step
	for i < n {
		cstep, cok := isGoIdentContinue(data, i)
		if !cok {
			break
		}
		i += cstep
	}
	return i, true
}

// mayDeclareGoSymbol reports whether Go source data may contain a top-level
// declaration (func, method, type, const, or var) of baseName. It scans data
// directly with zero allocations, skipping comments, string/rune literals, and
// brace-delimited bodies (braceDepth > 0). On any lexical or structural
// anomaly (unclosed comment/literal, unbalanced braces or top-level parens),
// it conservatively returns true so the caller falls through to extractSymbols.
func mayDeclareGoSymbol(data []byte, baseName []byte) bool {
	if len(baseName) == 0 {
		return true
	}

	const (
		goDeclNone = iota
		goDeclFunc
		goDeclPending
		goDeclSingle
		goDeclGroup
	)

	n := len(data)
	braceDepth := 0
	parenDepth := 0
	state := goDeclNone

	for i := 0; i < n; {
		b := data[i]

		// Skip comments.
		if b == '/' && i+1 < n && (data[i+1] == '/' || data[i+1] == '*') {
			nextIdx, ok := skipGoComment(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}

		// Skip interpreted string literals and rune literals.
		if b == '"' || b == '\'' {
			nextIdx, ok := skipGoQuotedLiteral(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}

		// Skip raw backtick string literals.
		if b == '`' {
			nextIdx, ok := skipGoRawString(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}

		// Track brace depth across all levels.
		if b == '{' {
			if braceDepth == 0 && state == goDeclFunc {
				state = goDeclNone
			}
			braceDepth++
			i++
			continue
		}
		if b == '}' {
			if braceDepth == 0 {
				return true
			}
			braceDepth--
			i++
			continue
		}

		// Ignore everything inside brace-delimited bodies.
		if braceDepth > 0 {
			i++
			continue
		}

		// Track parentheses at top level (braceDepth == 0).
		if b == '(' {
			if parenDepth == 0 && state == goDeclPending {
				state = goDeclGroup
			}
			parenDepth++
			i++
			continue
		}
		if b == ')' {
			if parenDepth == 0 {
				return true
			}
			parenDepth--
			if parenDepth == 0 && state == goDeclGroup {
				state = goDeclNone
			}
			i++
			continue
		}

		// Scan whole identifiers at braceDepth == 0.
		if nextIdx, ok := scanGoIdent(data, i); ok {
			ident := data[i:nextIdx]
			i = nextIdx

			if parenDepth == 0 {
				switch {
				case bytes.Equal(ident, goKwPackage), bytes.Equal(ident, goKwImport):
					state = goDeclNone
				case bytes.Equal(ident, goKwFunc):
					state = goDeclFunc
				case bytes.Equal(ident, goKwType), bytes.Equal(ident, goKwConst), bytes.Equal(ident, goKwVar):
					state = goDeclPending
				default:
					switch state {
					case goDeclFunc:
						if bytes.Equal(ident, baseName) {
							return true
						}
						state = goDeclNone
					case goDeclPending:
						state = goDeclSingle
						if bytes.Equal(ident, baseName) {
							return true
						}
					case goDeclSingle:
						if bytes.Equal(ident, baseName) {
							return true
						}
					}
				}
			} else if parenDepth == 1 && state == goDeclGroup {
				if bytes.Equal(ident, baseName) {
					return true
				}
			}
			continue
		}

		i++
	}

	if braceDepth != 0 || parenDepth != 0 {
		return true
	}
	return false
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

func matchesSymbolQuery(sym symbolInfo, query string) bool {
	if sym.Name == query {
		return true
	}
	if sym.Signature != "" && sym.Name+sym.Signature == query {
		return true
	}
	if sym.Receiver == "" {
		return false
	}
	if "("+sym.Receiver+")."+sym.Name == query || sym.Receiver+"."+sym.Name == query {
		return true
	}
	bare := strings.TrimPrefix(sym.Receiver, "*")
	if idx := strings.IndexByte(bare, '['); idx >= 0 {
		bare = bare[:idx]
	}
	return bare+"."+sym.Name == query || "(*"+bare+")."+sym.Name == query
}

func extractSymbols(rel, text string) []symbolInfo {
	if !supportsSymbolExtraction(rel) {
		return nil
	}
	if strings.EqualFold(filepath.Ext(rel), ".go") {
		if syms, ok := extractGoSymbols(rel, text); ok {
			return syms
		}
	}
	lines := strings.Split(text, "\n")
	return extractSymbolsFromLines(rel, lines)
}

func extractSymbolsWithText(rel, text string, lines []string) []symbolInfo {
	if strings.EqualFold(filepath.Ext(rel), ".go") {
		if syms, ok := extractGoSymbols(rel, text); ok {
			return syms
		}
	}
	return extractSymbolsFromLines(rel, lines)
}

func extractPythonSymbols(lines []string) []symbolInfo {
	type pyOpenSym struct {
		symIdx     int
		defIdx     int
		baseIndent int
	}
	var out []symbolInfo
	var stack []pyOpenSym
	lastNonBlank := -1

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			lastNonBlank = i
			continue
		}
		indent := leadingIndent(line)
		for len(stack) > 0 && indent <= stack[len(stack)-1].baseIndent {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			endIdx := max(lastNonBlank, top.defIdx)
			out[top.symIdx].EndLine = endIdx + 1
		}
		lastNonBlank = i

		if name, kind, _, ok := matchSymbolLine(line, ".py", true); ok {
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
	var ring lineScanRing
	ring.init(rel, lines)

	var out []symbolInfo
	var braceStack []openBraceSym
	var pending []pendingBraceSym

	cumBrace := 0
	cumParen := 0

	for i, line := range lines {
		sc := ring.at(i)
		prevBrace := cumBrace
		prevParen := cumParen
		cumBrace += sc.delta
		cumParen += sc.parenDelta

		// 1. Resolve open brace-delimited blocks whose brace depth returned to <= baseBrace.
		braceStack = closeOpenBraceSyms(braceStack, out, cumBrace, i+1)

		// 2. Advance pending symbols waiting for their opening `{` or fallback termination.
		if len(pending) > 0 {
			pending, braceStack = advancePendingBraceSyms(pending, braceStack, out, line, i, sc, cumBrace, cumParen)
		}

		if !sc.atCode {
			continue
		}

		// 3. Match new symbol declarations on this line.
		name, kind, isMultiline, ok := matchSymbolLine(line, ext, false)
		if !ok {
			continue
		}
		if isMultiline && !looksLikeMultilineMethod(lines, &ring, i) {
			continue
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

func extractSymbolsFromLines(rel string, lines []string) []symbolInfo {
	ext := strings.ToLower(filepath.Ext(rel))
	if ext == ".go" {
		if syms, ok := extractGoSymbols(rel, strings.Join(lines, "\n")); ok {
			return syms
		}
	}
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

// extractFunctionAt finds the innermost enclosing function/method/class containing 1-based lineNum.
// If lineNum is top-level (not inside any symbol), Found is false and Text contains ±15 lines around lineNum.
func extractFunctionAt(rel, text string, lineNum, maxLines int) readFnResult {
	lines := strings.Split(text, "\n")
	if lineNum < 1 || lineNum > len(lines) {
		return readFnResult{Found: false, File: rel}
	}
	syms := extractSymbolsWithText(rel, text, lines)
	return extractFunctionAtWithSymbols(rel, lines, syms, lineNum, maxLines)
}

// symbolCursor resolves the innermost enclosing symbol across monotonically
// increasing 1-based line numbers in O(S + H * D) time instead of O(H * S),
// where S = len(syms), H = number of lookups, and D = active nesting depth.
// It expects syms to be ordered by non-decreasing Line (guaranteed by all
// extractors in extractSymbolsWithText).
type symbolCursor struct {
	syms     []symbolInfo
	nextIdx  int
	active   []int
	lastLine int
}

func newSymbolCursor(syms []symbolInfo) symbolCursor {
	return symbolCursor{syms: syms}
}

func (c *symbolCursor) atMeta(rel string, lines []string, lineNum, maxLines int) readFnResult {
	if lineNum < 1 || lineNum > len(lines) {
		return readFnResult{Found: false, File: rel}
	}
	if lineNum < c.lastLine {
		c.nextIdx = 0
		c.active = c.active[:0]
	}
	c.lastLine = lineNum

	keep := 0
	for _, idx := range c.active {
		if c.syms[idx].EndLine >= lineNum {
			c.active[keep] = idx
			keep++
		}
	}
	c.active = c.active[:keep]

	for c.nextIdx < len(c.syms) && c.syms[c.nextIdx].Line <= lineNum {
		if c.syms[c.nextIdx].EndLine >= lineNum {
			c.active = append(c.active, c.nextIdx)
		}
		c.nextIdx++
	}

	bestIdx := -1
	bestSpan := len(lines) + 1
	for _, idx := range c.active {
		sym := c.syms[idx]
		span := sym.EndLine - sym.Line
		if bestIdx < 0 || span < bestSpan || (span == bestSpan && c.syms[bestIdx].Kind == "class" && sym.Kind != "class") {
			bestIdx = idx
			bestSpan = span
		}
	}
	return buildFunctionAtMetaResult(rel, lines, c.syms, bestIdx, lineNum, maxLines)
}

func buildFunctionAtMetaResult(rel string, lines []string, syms []symbolInfo, bestIdx, lineNum, maxLines int) readFnResult {
	if bestIdx >= 0 {
		best := syms[bestIdx]
		res := buildFnResultMeta(rel, best.Name, len(lines), best.Line-1, best.EndLine-1, maxLines, nil)
		res.Receiver = best.Receiver
		res.Signature = best.Signature
		return res
	}

	// Fallback for top-level code: compute ±15 line window around lineNum with Found: false.
	startIdx := max(lineNum-1-15, 0)
	endIdx := lineNum - 1 + 15
	if endIdx >= len(lines) {
		endIdx = len(lines) - 1
	}
	return readFnResult{
		Found:     false,
		File:      rel,
		StartLine: startIdx + 1,
		EndLine:   endIdx + 1,
	}
}

func extractFunctionAtMetaWithSymbols(rel string, lines []string, syms []symbolInfo, lineNum, maxLines int) readFnResult {
	if lineNum < 1 || lineNum > len(lines) {
		return readFnResult{Found: false, File: rel}
	}
	bestIdx := -1
	bestSpan := len(lines) + 1
	for i, sym := range syms {
		if sym.Line <= lineNum && lineNum <= sym.EndLine {
			span := sym.EndLine - sym.Line
			if bestIdx < 0 || span < bestSpan || (span == bestSpan && syms[bestIdx].Kind == "class" && sym.Kind != "class") {
				bestIdx = i
				bestSpan = span
			}
		}
	}
	return buildFunctionAtMetaResult(rel, lines, syms, bestIdx, lineNum, maxLines)
}

func extractFunctionAtWithSymbols(rel string, lines []string, syms []symbolInfo, lineNum, maxLines int) readFnResult {
	res := extractFunctionAtMetaWithSymbols(rel, lines, syms, lineNum, maxLines)
	res.Text = formatFnResultText(lines, res.StartLine, res.EndLine)
	return res
}

// extractFunctionWithSymbols locates a symbol definition using pre-parsed lines and symbols.
func extractFunctionWithSymbols(rel string, lines []string, syms []symbolInfo, symbol string, maxLines int) readFnResult {
	var matchedSyms []symbolInfo
	var matchLines []int
	for _, sym := range syms {
		if matchesSymbolQuery(sym, symbol) {
			matchedSyms = append(matchedSyms, sym)
			matchLines = append(matchLines, sym.Line)
		}
	}

	if len(matchedSyms) == 0 {
		return readFnResult{
			Found:       false,
			File:        rel,
			Symbol:      symbol,
			Suggestions: suggestFromSymbols(syms, symbol, 5),
		}
	}

	// Prefer non-method declarations (function/func/def/class/type/interface/fn) if multiple match,
	// otherwise pick the first match and expose all line numbers in Matches.
	chosen := matchedSyms[0]
	for _, sym := range matchedSyms {
		if sym.Kind != "method" {
			chosen = sym
			break
		}
	}

	res := buildFnResult(rel, chosen.Name, lines, chosen.Line-1, chosen.EndLine-1, maxLines, matchLines)
	res.Receiver = chosen.Receiver
	res.Signature = chosen.Signature
	return res
}

// extractFunction locates a function/method/class definition by symbol name and returns
// its full body with 1-based line numbers so callers never miss surrounding lines.
// If multiple symbols share the name, Matches lists all 1-based definition line numbers.
func extractFunction(rel, text, symbol string, maxLines int) readFnResult {
	lines := strings.Split(text, "\n")
	syms := extractSymbolsWithText(rel, text, lines)
	return extractFunctionWithSymbols(rel, lines, syms, symbol, maxLines)
}

// extractFunctionsBatch resolves an ordered list of symbol names in a single parse pass.
func extractFunctionsBatch(rel, text string, symbols []string, maxLines int) []readFnResult {
	lines := strings.Split(text, "\n")
	syms := extractSymbolsWithText(rel, text, lines)
	out := make([]readFnResult, len(symbols))
	for i, sym := range symbols {
		trimmed := strings.TrimSpace(sym)
		if trimmed == "" {
			out[i] = readFnResult{Found: false, File: rel, Symbol: ""}
			continue
		}
		out[i] = extractFunctionWithSymbols(rel, lines, syms, trimmed, maxLines)
	}
	return out
}

type readSmartOptions struct {
	MaxLines  int
	MaxBytes  int
	HeadLines int
	TailLines int
	Symbols   bool
	Optional  bool
}

type readSmartEntry struct {
	Rel          string
	Data         []byte
	Missing      bool
	Bounded      bool
	ByteSize     int64
	HeadLines    []string
	TailLines    []string
	Lines        []string
	Symbols      []symbolInfo
	SymbolsReady bool
}

func normalizeReadSmartOptions(opts readSmartOptions) readSmartOptions {
	if opts.MaxLines <= 0 {
		opts.MaxLines = 250
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 8200
	}
	if opts.HeadLines <= 0 {
		opts.HeadLines = 30
	}
	if opts.TailLines <= 0 {
		opts.TailLines = 15
	}
	return opts
}

// extractFirstNLinesFromBytes returns the first n elements of strings.Split(string(data), "\n")
// without converting the entire byte slice to a string or splitting all lines.
func extractFirstNLinesFromBytes(data []byte, n int) []string {
	if n <= 0 {
		return nil
	}
	out := make([]string, 0, min(n, 64))
	start := 0
	for len(out) < n {
		idx := bytes.IndexByte(data[start:], '\n')
		if idx < 0 {
			out = append(out, string(data[start:]))
			break
		}
		out = append(out, string(data[start:start+idx]))
		start += idx + 1
	}
	return out
}

// extractLastNLinesFromBytes returns the last n elements of strings.Split(string(data), "\n")
// without converting the entire byte slice to a string or splitting all lines.
func extractLastNLinesFromBytes(data []byte, n int) []string {
	if n <= 0 {
		return nil
	}
	pos := len(data)
	found := 0
	start := 0
	for pos > 0 {
		idx := bytes.LastIndexByte(data[:pos], '\n')
		if idx < 0 {
			start = 0
			break
		}
		found++
		if found == n {
			start = idx + 1
			break
		}
		pos = idx
	}
	return strings.Split(string(data[start:]), "\n")
}

// extractBoundedHeadLines extracts up to maxLines lines from a prefix window of a larger file.
// When truncatedEnd is true and at least one newline is present, the trailing incomplete line
// fragment is omitted.
func extractBoundedHeadLines(headBuf []byte, maxLines int, truncatedEnd bool) []string {
	if maxLines <= 0 || len(headBuf) == 0 {
		return nil
	}
	out := make([]string, 0, min(maxLines, 64))
	start := 0
	for len(out) < maxLines {
		idx := bytes.IndexByte(headBuf[start:], '\n')
		if idx < 0 {
			if !truncatedEnd || len(out) == 0 {
				out = append(out, string(headBuf[start:]))
			}
			break
		}
		out = append(out, string(headBuf[start:start+idx]))
		start += idx + 1
		if start == len(headBuf) {
			break
		}
	}
	return out
}

// extractBoundedTailLines extracts up to maxLines complete lines from a suffix window of a file.
// When partialStart is true, bytes up to and including the first newline are discarded because
// the suffix window started mid-line.
func extractBoundedTailLines(tailBuf []byte, partialStart bool, maxLines int) []string {
	if maxLines <= 0 || len(tailBuf) == 0 {
		return nil
	}
	if partialStart {
		idx := bytes.IndexByte(tailBuf, '\n')
		if idx < 0 {
			return nil
		}
		tailBuf = tailBuf[idx+1:]
	}
	if len(tailBuf) > 0 && tailBuf[len(tailBuf)-1] == '\n' {
		tailBuf = tailBuf[:len(tailBuf)-1]
	}
	if len(tailBuf) == 0 {
		return nil
	}
	return extractLastNLinesFromBytes(tailBuf, maxLines)
}

func appendBoundedNumberedLinesAt(b *strings.Builder, lines []string, startLine, maxBytes int) {
	for i, line := range lines {
		lineStr := fmt.Sprintf("%4d: %s\n", startLine+i, line)
		if maxBytes > 0 && b.Len()+len(lineStr) > maxBytes {
			break
		}
		b.WriteString(lineStr)
	}
}

func appendBoundedUnnumberedLines(b *strings.Builder, lines []string, maxBytes int) {
	for _, line := range lines {
		need := len(line) + 1
		if maxBytes > 0 && b.Len()+need > maxBytes {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func appendOutlineHeadAndTail(
	b *strings.Builder,
	share, headEnd int,
	hasTail bool,
	getHeadLines func() []string,
	appendTail func(b *strings.Builder, share int),
) {
	headLimit := share
	if hasTail && share > b.Len() {
		headLimit = b.Len() + ((share-b.Len())*65)/100
	}
	if headEnd > 0 && share-b.Len() >= 60 {
		fmt.Fprintf(b, "--- head (1..%d) ---\n", headEnd)
		appendBoundedNumberedLinesAt(b, getHeadLines(), 1, headLimit)
	}
	if hasTail && share-b.Len() >= 80 && appendTail != nil {
		appendTail(b, share)
	}
}

func formatReadSmartBoundedOutline(rel string, byteSize int64, headLines, tailLines []string, share int, opts readSmartOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, byteSize)

	headEnd := min(opts.HeadLines, len(headLines))
	hasTail := opts.TailLines > 0 && len(tailLines) > 0
	appendOutlineHeadAndTail(
		&b,
		share,
		headEnd,
		hasTail,
		func() []string { return headLines[:headEnd] },
		func(b *strings.Builder, share int) {
			tailCount := min(opts.TailLines, len(tailLines))
			tailSlice := tailLines[len(tailLines)-tailCount:]
			fmt.Fprintf(b, "--- tail (last %d lines) ---\n", tailCount)
			appendBoundedUnnumberedLines(b, tailSlice, share)
		},
	)
	return b.String()
}

func formatReadSmartOutlineFromBytes(rel string, data []byte, lineCount, share int, opts readSmartOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, lineCount, len(data))

	headEnd := min(opts.HeadLines, lineCount)
	hasTail := opts.TailLines > 0 && lineCount > headEnd
	appendOutlineHeadAndTail(
		&b,
		share,
		headEnd,
		hasTail,
		func() []string { return extractFirstNLinesFromBytes(data, headEnd) },
		func(b *strings.Builder, share int) {
			tailStart := max(lineCount-opts.TailLines, headEnd, 0)
			if tailStart < lineCount {
				tailLines := extractLastNLinesFromBytes(data, lineCount-tailStart)
				fmt.Fprintf(b, "--- tail (%d..%d) ---\n", tailStart+1, lineCount)
				appendBoundedNumberedLinesAt(b, tailLines, tailStart+1, share)
			}
		},
	)
	return b.String()
}

func formatReadSmartOutlineWithSymbols(rel, text string, lines []string, precomputedSyms []symbolInfo, symsReady bool, byteSize, share int, opts readSmartOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, len(lines), byteSize)

	var syms []symbolInfo
	if opts.Symbols {
		if symsReady {
			syms = precomputedSyms
		} else {
			syms = extractSymbolsWithText(rel, text, lines)
		}
	}

	if len(syms) > 0 {
		symLimit := (share * 60) / 100
		if symLimit < b.Len()+120 {
			symLimit = share
		}
		fmt.Fprintf(&b, "symbols (%d):\n", len(syms))
		written := 0
		for _, sym := range syms {
			display := sym.Name + sym.Signature
			if sym.Receiver != "" {
				display = sym.Receiver + "." + sym.Name
			}
			line := fmt.Sprintf("  %s %s (%d-%d)\n", sym.Kind, display, sym.Line, sym.EndLine)
			if b.Len()+len(line) > symLimit && written > 0 {
				fmt.Fprintf(&b, "  ... (+%d more symbols)\n", len(syms)-written)
				break
			}
			b.WriteString(line)
			written++
		}
		if opts.HeadLines > 0 && share-b.Len() >= 120 {
			headEnd := min(opts.HeadLines, len(lines))
			fmt.Fprintf(&b, "--- head (1..%d) ---\n", headEnd)
			appendBoundedNumberedLinesAt(&b, lines[:headEnd], 1, share)
		}
		return b.String()
	}

	headEnd := min(opts.HeadLines, len(lines))
	hasTail := opts.TailLines > 0 && len(lines) > headEnd
	appendOutlineHeadAndTail(
		&b,
		share,
		headEnd,
		hasTail,
		func() []string { return lines[:headEnd] },
		func(b *strings.Builder, share int) {
			tailStart := max(len(lines)-opts.TailLines, headEnd, 0)
			if tailStart < len(lines) {
				fmt.Fprintf(b, "--- tail (%d..%d) ---\n", tailStart+1, len(lines))
				appendBoundedNumberedLinesAt(b, lines[tailStart:], tailStart+1, share)
			}
		},
	)
	return b.String()
}

type readSmartPrepared struct {
	entry       readSmartEntry
	lineCount   int
	fullHeader  string
	fullBodyLen int
	isSmall     bool
}

func prepareReadSmartEntry(e readSmartEntry, opts readSmartOptions) (readSmartPrepared, int) {
	if e.Missing {
		hdr := fmt.Sprintf("=== %s [not found] ===\n", e.Rel)
		return readSmartPrepared{entry: e, fullHeader: hdr, isSmall: true}, len(hdr)
	}
	if e.Bounded {
		return readSmartPrepared{entry: e, isSmall: false}, 0
	}
	lineCount := bytes.Count(e.Data, []byte{'\n'}) + 1
	hdr := fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", e.Rel, lineCount, len(e.Data))
	bodyLen := numberedLinesByteLen(len(e.Data), lineCount)
	small := lineCount <= opts.MaxLines
	return readSmartPrepared{
		entry:       e,
		lineCount:   lineCount,
		fullHeader:  hdr,
		fullBodyLen: bodyLen,
		isSmall:     small,
	}, len(hdr) + bodyLen + 1
}

func computeReadSmartShare(remaining, totalFiles, idx int) int {
	filesLeft := totalFiles - idx
	if filesLeft <= 0 {
		return 0
	}
	share := remaining / filesLeft
	if totalFiles == 1 {
		share = remaining
	} else if share < 400 && remaining >= 400 {
		share = 400
	}
	if share > remaining {
		share = remaining
	}
	if share < 0 {
		share = 0
	}
	return share
}

func formatReadSmartFull(prep []readSmartPrepared, totalFullBytes int) string {
	var b strings.Builder
	b.Grow(totalFullBytes)
	for _, p := range prep {
		b.WriteString(p.fullHeader)
		if !p.entry.Missing {
			lines := p.entry.Lines
			if lines == nil {
				lines = strings.Split(string(p.entry.Data), "\n")
			}
			b.WriteString(formatNumberedLines(lines, 1))
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func appendReadSmartSection(b *strings.Builder, p readSmartPrepared, share int, opts readSmartOptions) int {
	if p.entry.Missing {
		b.WriteString(p.fullHeader)
		return len(p.fullHeader)
	}
	if p.entry.Bounded {
		sec := formatReadSmartBoundedOutline(p.entry.Rel, p.entry.ByteSize, p.entry.HeadLines, p.entry.TailLines, share, opts)
		b.WriteString(sec)
		if !strings.HasSuffix(sec, "\n") {
			b.WriteByte('\n')
		}
		return len(sec)
	}
	if p.isSmall && len(p.fullHeader)+p.fullBodyLen+1 <= share {
		lines := p.entry.Lines
		if lines == nil {
			lines = strings.Split(string(p.entry.Data), "\n")
		}
		b.WriteString(p.fullHeader)
		b.WriteString(formatNumberedLines(lines, 1))
		b.WriteByte('\n')
		return len(p.fullHeader) + p.fullBodyLen + 1
	}

	var sec string
	if opts.Symbols && supportsSymbolExtraction(p.entry.Rel) {
		var text string
		lines := p.entry.Lines
		if !p.entry.SymbolsReady || lines == nil {
			text = string(p.entry.Data)
			if lines == nil {
				lines = strings.Split(text, "\n")
			}
		}
		sec = formatReadSmartOutlineWithSymbols(p.entry.Rel, text, lines, p.entry.Symbols, p.entry.SymbolsReady, len(p.entry.Data), share, opts)
	} else {
		sec = formatReadSmartOutlineFromBytes(p.entry.Rel, p.entry.Data, p.lineCount, share, opts)
	}
	b.WriteString(sec)
	if !strings.HasSuffix(sec, "\n") {
		b.WriteByte('\n')
	}
	return len(sec)
}
