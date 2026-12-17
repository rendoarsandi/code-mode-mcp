package main

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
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
	inWord      bool
}

func (t *lineTokenTracker) setPunct(c byte) {
	t.lastSigByte = c
	t.wordStart = 0
	t.wordEnd = 0
	t.inWord = false
}

func (t *lineTokenTracker) recordWordByte(i int) {
	if !t.inWord {
		t.wordStart = i
		t.inWord = true
	}
	t.wordEnd = i + 1
	t.lastSigByte = 'W'
}

func (t *lineTokenTracker) canLeadRegex(line string) bool {
	return isRegexLeadChar(t.lastSigByte) || (t.wordEnd > t.wordStart && isRegexLeadWord(line[t.wordStart:t.wordEnd]))
}

type regexScanState struct {
	active  bool
	inClass bool
	escaped bool
}

func (r *regexScanState) advance(c byte, tok *lineTokenTracker) {
	if r.escaped {
		r.escaped = false
		return
	}
	if c == '\\' {
		r.escaped = true
		return
	}
	if r.inClass {
		if c == ']' {
			r.inClass = false
		}
		return
	}
	if c == '[' {
		r.inClass = true
		return
	}
	if c == '/' {
		r.active = false
		tok.setPunct('/')
	}
}

func (st *braceScanState) advanceBacktick(line string, i int, escaped bool, tok *lineTokenTracker) (nextIdx int, nextEscaped bool) {
	c := line[i]
	if st.isGo {
		// Go raw strings have no escapes and no interpolations.
		if c == '`' {
			st.inBacktick = false
			tok.setPunct('`')
		}
		return i, escaped
	}
	if escaped {
		return i, false
	}
	if c == '\\' {
		return i, true
	}
	if c == '`' {
		st.inBacktick = false
		tok.setPunct('`')
		return i, false
	}
	if st.isJS && c == '$' && i+1 < len(line) && line[i+1] == '{' {
		// Enter JS template interpolation expression; braces inside are real code.
		st.inBacktick = false
		st.tplExprDepths = append(st.tplExprDepths, 1)
		tok.setPunct('{')
		return i + 1, false
	}
	return i, false
}

// scanLine advances st across line and returns brace counts (opened, net delta) and paren delta.
func (st *braceScanState) scanLine(line string) (opened int, delta int, parenDelta int) {
	var quoteByte byte
	var regex regexScanState
	var tok lineTokenTracker
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]

		if st.inBlockComment {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				st.inBlockComment = false
				i++
			}
			continue
		}

		if regex.active {
			regex.advance(c, &tok)
			continue
		}

		if quoteByte != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == quoteByte {
				tok.setPunct(quoteByte)
				quoteByte = 0
			}
			continue
		}

		if st.inBacktick {
			i, escaped = st.advanceBacktick(line, i, escaped, &tok)
			continue
		}

		// Line comment
		if c == '/' && i+1 < len(line) && line[i+1] == '/' {
			break
		}
		// Block comment start
		if c == '/' && i+1 < len(line) && line[i+1] == '*' {
			st.inBlockComment = true
			i++
			continue
		}
		// JS regex literal heuristic
		if st.isJS && c == '/' && tok.canLeadRegex(line) {
			regex = regexScanState{active: true}
			continue
		}

		switch c {
		case '\'', '"':
			quoteByte = c
			escaped = false
		case '`':
			st.inBacktick = true
			escaped = false
		case '(':
			parenDelta++
			tok.setPunct(c)
		case ')':
			parenDelta--
			tok.setPunct(c)
		case '{':
			if len(st.tplExprDepths) > 0 {
				st.tplExprDepths[len(st.tplExprDepths)-1]++
			} else {
				opened++
				delta++
			}
			tok.setPunct(c)
		case '}':
			if len(st.tplExprDepths) > 0 {
				top := len(st.tplExprDepths) - 1
				st.tplExprDepths[top]--
				if st.tplExprDepths[top] == 0 {
					st.tplExprDepths = st.tplExprDepths[:top]
					st.inBacktick = true
				}
			} else {
				delta--
			}
			tok.setPunct(c)
		default:
			if c == ' ' || c == '\t' || c == '\r' {
				// preserve lastSigByte and last word span across spaces
				tok.inWord = false
			} else if isIdentPart(c) {
				tok.recordWordByte(i)
			} else {
				tok.setPunct(c)
			}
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

// looksLikeMultilineMethod peeks ahead from a line matching `name(` using pre-scanned
// line deltas to verify that the matching `)` is followed by `{` (optionally with a
// `: ReturnType` annotation) rather than `;`/`,`/`.`.
func looksLikeMultilineMethod(lines []string, scans []lineScan, startIdx int) bool {
	parenDepth := 0
	maxLook := min(startIdx+15, len(lines))
	for i := startIdx; i < maxLook; i++ {
		parenDepth += scans[i].parenDelta
		if parenDepth <= 0 {
			if scans[i].opened > 0 {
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
	return c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func firstNonWSByte(s string) byte {
	for i := 0; i < len(s); i++ {
		if !isASCIIWhitespace(s[i]) {
			return s[i]
		}
	}
	return 0
}

func hasArrowOrFnAfterEq(rest string) bool {
	_, after, ok := strings.Cut(rest, "=")
	if !ok {
		return false
	}
	return strings.IndexByte(after, '(') >= 0 || strings.Contains(after, "=>") || strings.Contains(after, "function")
}

func isMethodModifier(tok string) bool {
	switch tok {
	case "public", "private", "protected", "static", "readonly", "override", "abstract", "async", "get", "set":
		return true
	}
	return false
}

func leadingIdentToken(line string) (tok, rest string, ok bool) {
	i := 0
	for i < len(line) && isASCIIWhitespace(line[i]) {
		i++
	}
	if i >= len(line) || !isIdentStart(line[i]) {
		return "", "", false
	}
	s := line[i:]
	k := 1
	for k < len(s) && isIdentPart(s[k]) {
		k++
	}
	return s[:k], s[k:], true
}

// trySymbolSpec evaluates symbolExtractors[idx] against line.
// handled=true means an extractor matched (even if rejected by ignoredControlKeywords),
// so callers must stop without trying later rules.
func trySymbolSpec(line string, idx int) (name, kind string, handled, ok bool) {
	if m := symbolExtractors[idx].re.FindStringSubmatch(line); len(m) == 2 {
		if !ignoredControlKeywords[m[1]] {
			return m[1], symbolExtractors[idx].kind, true, true
		}
		return "", "", true, false
	}
	return "", "", false, false
}

func matchPythonSymbolLine(line, tok string) (name, kind string, isMultiline, ok bool) {
	switch tok {
	case "def", "async":
		if n, kd, _, matched := trySymbolSpec(line, symSpecPyDef); matched {
			return n, kd, false, true
		}
	case "class":
		if n, kd, _, matched := trySymbolSpec(line, symSpecClass); matched {
			return n, kd, false, true
		}
	}
	return "", "", false, false
}

func matchExportSymbolLine(line, rest string) (name, kind string, handled, ok bool) {
	if strings.Contains(rest, "function") {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecJSFunc); handled {
			return n, kd, true, matched
		}
	}
	if hasArrowOrFnAfterEq(rest) {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecJSArrowOrFnVar); handled {
			return n, kd, true, matched
		}
	}
	if strings.Contains(rest, "class") {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecClass); handled {
			return n, kd, true, matched
		}
	}
	if strings.Contains(rest, "interface") {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecInterface); handled {
			return n, kd, true, matched
		}
	}
	if strings.IndexByte(rest, '=') >= 0 {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecExportConst); handled {
			return n, kd, true, matched
		}
	}
	return "", "", false, false
}

func matchAsyncSymbolLine(line, rest string, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	if !isGo && !isRS && strings.Contains(rest, "function") {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecJSFunc); handled {
			return n, kd, true, matched
		}
	}
	if !isJS && !isGo && !isRS && strings.Contains(rest, "def") {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecPyDef); handled {
			return n, kd, true, matched
		}
	}
	if (isRS || (!isJS && !isGo)) && strings.Contains(rest, "fn") {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecRustFn); handled {
			return n, kd, true, matched
		}
	}
	return "", "", false, false
}

func matchKeywordSymbolLine(line, tok, rest, ext string) (name, kind string, handled, ok bool) {
	isJS := isJSOrTSExt(ext)
	isGo := ext == ".go"
	isRS := ext == ".rs"

	switch tok {
	case "export":
		if !isGo && !isRS {
			return matchExportSymbolLine(line, rest)
		}
	case "default":
		if !isGo && !isRS {
			if strings.Contains(rest, "function") {
				if n, kd, handled, matched := trySymbolSpec(line, symSpecJSFunc); handled {
					return n, kd, true, matched
				}
			}
			if strings.Contains(rest, "class") {
				return trySymbolSpec(line, symSpecClass)
			}
		}
	case "async":
		return matchAsyncSymbolLine(line, rest, isJS, isGo, isRS)
	case "function":
		if !isGo && !isRS {
			if n, kd, handled, matched := trySymbolSpec(line, symSpecJSFunc); handled {
				return n, kd, true, matched
			}
		}
		return "", "", true, false
	case "const", "let", "var":
		if !isGo && !isRS && hasArrowOrFnAfterEq(rest) {
			return trySymbolSpec(line, symSpecJSArrowOrFnVar)
		}
	case "func":
		if !isJS && !isRS {
			if n, kd, handled, matched := trySymbolSpec(line, symSpecGoFunc); handled {
				return n, kd, true, matched
			}
		}
		return "", "", true, false
	case "def":
		if !isJS && !isGo && !isRS {
			return trySymbolSpec(line, symSpecPyDef)
		}
	case "class":
		if !isGo && !isRS {
			return trySymbolSpec(line, symSpecClass)
		}
	case "abstract":
		if !isGo && !isRS && strings.Contains(rest, "class") {
			return trySymbolSpec(line, symSpecClass)
		}
	case "type":
		if !isJS && !isRS && (strings.Contains(rest, "struct") || strings.Contains(rest, "interface")) {
			return trySymbolSpec(line, symSpecGoType)
		}
	case "interface":
		if !isGo && !isRS {
			return trySymbolSpec(line, symSpecInterface)
		}
	case "pub", "unsafe", "fn":
		if (isRS || (!isJS && !isGo)) && (tok == "fn" || strings.Contains(rest, "fn")) {
			return trySymbolSpec(line, symSpecRustFn)
		}
	}
	return "", "", false, false
}

func matchMethodFallbackLine(line, tok, rest string) (name, kind string, isMultiline, ok bool) {
	nextByte := firstNonWSByte(rest)
	mod := isMethodModifier(tok)
	if mod || nextByte == '(' || nextByte == '<' {
		if strings.IndexByte(rest, '(') >= 0 && strings.IndexByte(rest, '{') >= 0 {
			if n, kd, handled, matched := trySymbolSpec(line, symSpecClassMethod); handled {
				return n, kd, false, matched
			}
		}
	}
	if nextByte == ':' && (strings.Contains(rest, "=>") || strings.Contains(rest, "function")) {
		if n, kd, handled, matched := trySymbolSpec(line, symSpecObjMethod); handled {
			return n, kd, false, matched
		}
	}
	if mod || nextByte == '(' || nextByte == '<' {
		if lp := strings.LastIndexByte(rest, '('); lp >= 0 && strings.IndexByte(rest[lp+1:], ')') < 0 {
			if m := multilineMethodStart.FindStringSubmatch(line); len(m) == 2 {
				if !ignoredControlKeywords[m[1]] {
					return m[1], "method", true, true
				}
			}
		}
	}
	return "", "", false, false
}

// matchSymbolLine pre-filters line by leading token and file extension before evaluating
// any regex in symbolExtractors or multilineMethodStart, preserving exact match priority.
func matchSymbolLine(line, ext string, isPy bool) (name, kind string, isMultiline, ok bool) {
	tok, rest, ok := leadingIdentToken(line)
	if !ok {
		return "", "", false, false
	}
	if ignoredControlKeywords[tok] && tok != "func" && tok != "function" {
		return "", "", false, false
	}
	if isPy {
		return matchPythonSymbolLine(line, tok)
	}
	if n, kd, handled, matched := matchKeywordSymbolLine(line, tok, rest, ext); handled {
		return n, kd, false, matched
	}
	return matchMethodFallbackLine(line, tok, rest)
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
		if syms, ok := extractGoSymbolsAST(rel, text); ok {
			return syms
		}
	}
	lines := strings.Split(text, "\n")
	return extractSymbolsFromLines(rel, lines)
}

func extractSymbolsWithText(rel, text string, lines []string) []symbolInfo {
	if strings.EqualFold(filepath.Ext(rel), ".go") {
		if syms, ok := extractGoSymbolsAST(rel, text); ok {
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

func scanBraceLines(rel string, lines []string) []lineScan {
	scans := make([]lineScan, len(lines))
	st := newBraceScanState(rel)
	for i, line := range lines {
		atCode := st.atCodeLevel()
		opened, delta, pDelta := st.scanLine(line)
		scans[i] = lineScan{
			atCode:     atCode,
			opened:     opened,
			delta:      delta,
			parenDelta: pDelta,
		}
	}
	return scans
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
	// Single lexical pass recording code-level status and per-line brace/paren deltas.
	scans := scanBraceLines(rel, lines)

	var out []symbolInfo
	var braceStack []openBraceSym
	var pending []pendingBraceSym

	cumBrace := 0
	cumParen := 0

	for i, line := range lines {
		sc := scans[i]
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
		if isMultiline && !looksLikeMultilineMethod(lines, scans, i) {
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
		if syms, ok := extractGoSymbolsAST(rel, strings.Join(lines, "\n")); ok {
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
