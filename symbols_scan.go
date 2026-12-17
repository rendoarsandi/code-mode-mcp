package main

import (
	"path/filepath"
	"regexp"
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

type symbolSpec struct {
	re   *regexp.Regexp
	kind string
}

var symbolExtractors = []symbolSpec{
	{regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)`), "function"},
	{regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s*(?:async\s*)?(?:<[^>]*>\s*)?(?:\(|function\b|[A-Za-z_$][\w$]*\s*=>)`), "function"},
	{regexp.MustCompile(`^\s*func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)(?:\[[^\]]*\])?\s*\(`), "func"},
	{regexp.MustCompile(`^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(`), "def"},
	{regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)`), "class"},
	{regexp.MustCompile(`^\s*type\s+([A-Za-z_]\w*)(?:\[[^\]]*\])?\s+(?:struct|interface)\b`), "type"},
	{regexp.MustCompile(`^\s*(?:export\s+)?interface\s+([A-Za-z_$][\w$]*)`), "interface"},
	{regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:unsafe\s+)?fn\s+([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(`), "fn"},
	{regexp.MustCompile(`^\s*export\s+(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=`), "const"},
	{regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^={;]+)?\{`), "method"},
	{regexp.MustCompile(`^\s*([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?(?:function\b|\([^)]*\)\s*(?::\s*[^=]+)?=>)`), "method"},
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

// braceScanState tracks multi-line lexical state (block comments, backtick strings/template literals,
// and JS regex literals) so braces inside comments/strings/regexes never corrupt block boundaries.
type braceScanState struct {
	isGo           bool
	isJS           bool
	inBlockComment bool
	inBacktick     bool
	tplExprDepths  []int // nested `${ ... }` brace depths inside JS template literals
}

func newBraceScanState(rel string) braceScanState {
	ext := strings.ToLower(filepath.Ext(rel))
	return braceScanState{
		isGo: ext == ".go",
		isJS: ext == ".js" || ext == ".mjs" || ext == ".cjs" || ext == ".ts" || ext == ".tsx" || ext == ".jsx",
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

// scanLine advances st across line and returns brace counts (opened, net delta) and paren delta.
func (st *braceScanState) scanLine(line string) (opened int, delta int, parenDelta int) {
	inSingle, inDouble := false, false
	inRegex, inRegexClass := false, false
	escaped := false
	var lastSigByte byte
	wordStart, wordEnd := 0, 0
	inWord := false

	for i := 0; i < len(line); i++ {
		c := line[i]

		if st.inBlockComment {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				st.inBlockComment = false
				i++
			}
			continue
		}

		if inRegex {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if inRegexClass {
				if c == ']' {
					inRegexClass = false
				}
				continue
			}
			if c == '[' {
				inRegexClass = true
				continue
			}
			if c == '/' {
				inRegex = false
				lastSigByte = '/'
				wordStart, wordEnd = 0, 0
				inWord = false
			}
			continue
		}

		if inSingle {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '\'' {
				inSingle = false
				lastSigByte = '\''
				wordStart, wordEnd = 0, 0
				inWord = false
			}
			continue
		}

		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
				lastSigByte = '"'
				wordStart, wordEnd = 0, 0
				inWord = false
			}
			continue
		}

		if st.inBacktick {
			if st.isGo {
				// Go raw strings have no escapes and no interpolations.
				if c == '`' {
					st.inBacktick = false
					lastSigByte = '`'
					wordStart, wordEnd = 0, 0
					inWord = false
				}
				continue
			}
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '`' {
				st.inBacktick = false
				lastSigByte = '`'
				wordStart, wordEnd = 0, 0
				inWord = false
				continue
			}
			if st.isJS && c == '$' && i+1 < len(line) && line[i+1] == '{' {
				// Enter JS template interpolation expression; braces inside are real code.
				st.inBacktick = false
				st.tplExprDepths = append(st.tplExprDepths, 1)
				lastSigByte = '{'
				wordStart, wordEnd = 0, 0
				inWord = false
				i++
				continue
			}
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
		if st.isJS && c == '/' && (isRegexLeadChar(lastSigByte) || (wordEnd > wordStart && isRegexLeadWord(line[wordStart:wordEnd]))) {
			inRegex = true
			inRegexClass = false
			escaped = false
			continue
		}

		switch c {
		case '\'':
			inSingle = true
			escaped = false
		case '"':
			inDouble = true
			escaped = false
		case '`':
			st.inBacktick = true
			escaped = false
		case '(':
			parenDelta++
			lastSigByte = c
			wordStart, wordEnd = 0, 0
			inWord = false
		case ')':
			parenDelta--
			lastSigByte = c
			wordStart, wordEnd = 0, 0
			inWord = false
		case '{':
			if len(st.tplExprDepths) > 0 {
				st.tplExprDepths[len(st.tplExprDepths)-1]++
			} else {
				opened++
				delta++
			}
			lastSigByte = c
			wordStart, wordEnd = 0, 0
			inWord = false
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
			lastSigByte = c
			wordStart, wordEnd = 0, 0
			inWord = false
		default:
			if c == ' ' || c == '\t' || c == '\r' {
				// preserve lastSigByte and last word span across spaces
				inWord = false
			} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' {
				if !inWord {
					wordStart = i
					inWord = true
				}
				wordEnd = i + 1
				lastSigByte = 'W'
			} else {
				lastSigByte = c
				wordStart, wordEnd = 0, 0
				inWord = false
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

// matchSymbolLine pre-filters line by leading token and file extension before evaluating
// any regex in symbolExtractors or multilineMethodStart, preserving exact match priority.
func matchSymbolLine(line, ext string, isPy bool) (name, kind string, isMultiline, ok bool) {
	i := 0
	for i < len(line) && isASCIIWhitespace(line[i]) {
		i++
	}
	if i >= len(line) || !isIdentStart(line[i]) {
		return "", "", false, false
	}
	s := line[i:]
	k := 1
	for k < len(s) && isIdentPart(s[k]) {
		k++
	}
	tok := s[:k]
	rest := s[k:]

	if ignoredControlKeywords[tok] && tok != "func" && tok != "function" {
		return "", "", false, false
	}

	if isPy {
		switch tok {
		case "def", "async":
			if m := symbolExtractors[3].re.FindStringSubmatch(line); len(m) == 2 {
				if !ignoredControlKeywords[m[1]] {
					return m[1], symbolExtractors[3].kind, false, true
				}
			}
		case "class":
			if m := symbolExtractors[4].re.FindStringSubmatch(line); len(m) == 2 {
				if !ignoredControlKeywords[m[1]] {
					return m[1], symbolExtractors[4].kind, false, true
				}
			}
		}
		return "", "", false, false
	}

	isJS := ext == ".js" || ext == ".mjs" || ext == ".cjs" || ext == ".ts" || ext == ".tsx" || ext == ".jsx"
	isGo := ext == ".go"
	isRS := ext == ".rs"

	// Helper: returns (name, kind, handled, ok) where handled=true means an extractor matched
	// (even if rejected by ignoredControlKeywords) so we must stop without trying later rules.
	trySpec := func(idx int) (string, string, bool, bool) {
		if m := symbolExtractors[idx].re.FindStringSubmatch(line); len(m) == 2 {
			if !ignoredControlKeywords[m[1]] {
				return m[1], symbolExtractors[idx].kind, true, true
			}
			return "", "", true, false
		}
		return "", "", false, false
	}

	switch tok {
	case "export":
		if !isGo && !isRS {
			if strings.Contains(rest, "function") {
				if n, kd, handled, matched := trySpec(0); handled {
					return n, kd, false, matched
				}
			}
			if hasArrowOrFnAfterEq(rest) {
				if n, kd, handled, matched := trySpec(1); handled {
					return n, kd, false, matched
				}
			}
			if strings.Contains(rest, "class") {
				if n, kd, handled, matched := trySpec(4); handled {
					return n, kd, false, matched
				}
			}
			if strings.Contains(rest, "interface") {
				if n, kd, handled, matched := trySpec(6); handled {
					return n, kd, false, matched
				}
			}
			if strings.IndexByte(rest, '=') >= 0 {
				if n, kd, handled, matched := trySpec(8); handled {
					return n, kd, false, matched
				}
			}
		}
	case "default":
		if !isGo && !isRS {
			if strings.Contains(rest, "function") {
				if n, kd, handled, matched := trySpec(0); handled {
					return n, kd, false, matched
				}
			}
			if strings.Contains(rest, "class") {
				if n, kd, handled, matched := trySpec(4); handled {
					return n, kd, false, matched
				}
			}
		}
	case "async":
		if !isGo && !isRS && strings.Contains(rest, "function") {
			if n, kd, handled, matched := trySpec(0); handled {
				return n, kd, false, matched
			}
		}
		if !isJS && !isGo && !isRS && strings.Contains(rest, "def") {
			if n, kd, handled, matched := trySpec(3); handled {
				return n, kd, false, matched
			}
		}
		if (isRS || (!isJS && !isGo)) && strings.Contains(rest, "fn") {
			if n, kd, handled, matched := trySpec(7); handled {
				return n, kd, false, matched
			}
		}
	case "function":
		if !isGo && !isRS {
			if n, kd, handled, matched := trySpec(0); handled {
				return n, kd, false, matched
			}
		}
		return "", "", false, false
	case "const", "let", "var":
		if !isGo && !isRS && hasArrowOrFnAfterEq(rest) {
			if n, kd, handled, matched := trySpec(1); handled {
				return n, kd, false, matched
			}
		}
	case "func":
		if !isJS && !isRS {
			if n, kd, handled, matched := trySpec(2); handled {
				return n, kd, false, matched
			}
		}
		return "", "", false, false
	case "def":
		if !isJS && !isGo && !isRS {
			if n, kd, handled, matched := trySpec(3); handled {
				return n, kd, false, matched
			}
		}
	case "class":
		if !isGo && !isRS {
			if n, kd, handled, matched := trySpec(4); handled {
				return n, kd, false, matched
			}
		}
	case "abstract":
		if !isGo && !isRS && strings.Contains(rest, "class") {
			if n, kd, handled, matched := trySpec(4); handled {
				return n, kd, false, matched
			}
		}
	case "type":
		if !isJS && !isRS && (strings.Contains(rest, "struct") || strings.Contains(rest, "interface")) {
			if n, kd, handled, matched := trySpec(5); handled {
				return n, kd, false, matched
			}
		}
	case "interface":
		if !isGo && !isRS {
			if n, kd, handled, matched := trySpec(6); handled {
				return n, kd, false, matched
			}
		}
	case "pub", "unsafe", "fn":
		if (isRS || (!isJS && !isGo)) && (tok == "fn" || strings.Contains(rest, "fn")) {
			if n, kd, handled, matched := trySpec(7); handled {
				return n, kd, false, matched
			}
		}
	}

	// Method / object-literal method / multiline method fallbacks.
	nextByte := firstNonWSByte(rest)
	mod := isMethodModifier(tok)
	if mod || nextByte == '(' || nextByte == '<' {
		if strings.IndexByte(rest, '(') >= 0 && strings.IndexByte(rest, '{') >= 0 {
			if n, kd, handled, matched := trySpec(9); handled {
				return n, kd, false, matched
			}
		}
	}
	if nextByte == ':' && (strings.Contains(rest, "=>") || strings.Contains(rest, "function")) {
		if n, kd, handled, matched := trySpec(10); handled {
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

func extractBraceSymbols(rel, ext string, lines []string) []symbolInfo {
	if len(lines) == 0 {
		return nil
	}
	// Single lexical pass recording code-level status and per-line brace/paren deltas.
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

	var out []symbolInfo
	var braceStack []openBraceSym
	var pending []pendingBraceSym

	pushBrace := func(item openBraceSym) {
		braceStack = append(braceStack, item)
		// Maintain monotonic non-decreasing baseBrace (almost always O(1) at top).
		for j := len(braceStack) - 1; j > 0 && braceStack[j].baseBrace < braceStack[j-1].baseBrace; j-- {
			braceStack[j], braceStack[j-1] = braceStack[j-1], braceStack[j]
		}
	}

	cumBrace := 0
	cumParen := 0

	for i, line := range lines {
		sc := scans[i]
		prevBrace := cumBrace
		prevParen := cumParen
		cumBrace += sc.delta
		cumParen += sc.parenDelta

		// 1. Resolve open brace-delimited blocks whose brace depth returned to <= baseBrace.
		for len(braceStack) > 0 && cumBrace <= braceStack[len(braceStack)-1].baseBrace {
			top := braceStack[len(braceStack)-1]
			braceStack = braceStack[:len(braceStack)-1]
			out[top.symIdx].EndLine = i + 1
		}

		// 2. Advance pending symbols waiting for their opening `{` or fallback termination.
		if len(pending) > 0 {
			trimmed := ""
			trimmedComputed := false
			w := 0
			for _, p := range pending {
				if sc.opened > 0 {
					if cumBrace <= p.baseBrace {
						out[p.symIdx].EndLine = i + 1
					} else {
						pushBrace(openBraceSym{symIdx: p.symIdx, baseBrace: p.baseBrace})
					}
					continue
				}
				if i >= p.defIdx+15 || (i > p.defIdx && (cumParen-p.baseParen) <= 0 && i >= p.defIdx+2) {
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
			pending = pending[:w]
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
				pushBrace(openBraceSym{symIdx: symIdx, baseBrace: prevBrace})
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

// tryExtractGoSymbols attempts Go AST-based symbol extraction when ext is ".go",
// falling back to joining lines only when text is empty.
func tryExtractGoSymbols(rel, ext, text string, lines []string) ([]symbolInfo, bool) {
	if ext != ".go" {
		return nil, false
	}
	if text == "" && len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}
	return extractGoSymbolsAST(rel, text)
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
