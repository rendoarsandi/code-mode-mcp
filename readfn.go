package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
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
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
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
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score < ranked[j].score
		}
		return ranked[i].name < ranked[j].name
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
		first := startLine
		if first < threshold {
			first = threshold
		}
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
	var lastWord strings.Builder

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
				lastWord.Reset()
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
				lastWord.Reset()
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
				lastWord.Reset()
			}
			continue
		}

		if st.inBacktick {
			if st.isGo {
				// Go raw strings have no escapes and no interpolations.
				if c == '`' {
					st.inBacktick = false
					lastSigByte = '`'
					lastWord.Reset()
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
				lastWord.Reset()
				continue
			}
			if st.isJS && c == '$' && i+1 < len(line) && line[i+1] == '{' {
				// Enter JS template interpolation expression; braces inside are real code.
				st.inBacktick = false
				st.tplExprDepths = append(st.tplExprDepths, 1)
				lastSigByte = '{'
				lastWord.Reset()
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
		if st.isJS && c == '/' && (isRegexLeadChar(lastSigByte) || isRegexLeadWord(lastWord.String())) {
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
			lastWord.Reset()
		case ')':
			parenDelta--
			lastSigByte = c
			lastWord.Reset()
		case '{':
			if len(st.tplExprDepths) > 0 {
				st.tplExprDepths[len(st.tplExprDepths)-1]++
			} else {
				opened++
				delta++
			}
			lastSigByte = c
			lastWord.Reset()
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
			lastWord.Reset()
		default:
			if c == ' ' || c == '\t' || c == '\r' {
				// preserve lastSigByte/lastWord across spaces
			} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' {
				if lastSigByte != 'W' {
					lastWord.Reset()
				}
				lastWord.WriteByte(c)
				lastSigByte = 'W'
			} else {
				lastSigByte = c
				lastWord.Reset()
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

// looksLikeMultilineMethod peeks ahead from a line matching `name(` to verify that the
// matching `)` is followed by `{` (optionally with a `: ReturnType` annotation) rather than `;`/`,`/`.`.
func looksLikeMultilineMethod(rel string, lines []string, startIdx int) bool {
	st := newBraceScanState(rel)
	parenDepth := 0
	maxLook := startIdx + 15
	if maxLook > len(lines) {
		maxLook = len(lines)
	}
	for i := startIdx; i < maxLook; i++ {
		opened, _, pDelta := st.scanLine(lines[i])
		parenDepth += pDelta
		if parenDepth <= 0 {
			if opened > 0 {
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

func findBlockEnd(rel string, lines []string, defIdx int, isPy bool) int {
	endIdx := defIdx
	if isPy {
		baseIndent := leadingIndent(lines[defIdx])
		for i := defIdx + 1; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				endIdx = i
				continue
			}
			if leadingIndent(lines[i]) <= baseIndent {
				break
			}
			endIdx = i
		}
		for endIdx > defIdx && strings.TrimSpace(lines[endIdx]) == "" {
			endIdx--
		}
		return endIdx
	}

	st := newBraceScanState(rel)
	depth := 0
	parenDepth := 0
	seenBrace := false
	for i := defIdx; i < len(lines); i++ {
		opened, delta, pDelta := st.scanLine(lines[i])
		parenDepth += pDelta
		if opened > 0 {
			seenBrace = true
		}
		depth += delta
		endIdx = i
		if seenBrace && depth <= 0 {
			break
		}
		if !seenBrace {
			// Single-expression arrow function or one-liner ending on defIdx (e.g. `const f = x => x + 1;`).
			if i == defIdx && parenDepth <= 0 {
				trimmed := strings.TrimSpace(lines[i])
				if strings.HasSuffix(trimmed, ";") {
					return defIdx
				}
			}
			// If parentheses closed and we still haven't seen `{` after 2 more lines (or 15 lines total), stop cleanly.
			if i >= defIdx+15 || (i > defIdx && parenDepth <= 0 && i >= defIdx+2) {
				trimmed := strings.TrimSpace(lines[i])
				if !strings.HasSuffix(trimmed, "{") && !strings.HasSuffix(trimmed, "=>") && !strings.HasSuffix(trimmed, ":") {
					return defIdx
				}
			}
		}
	}
	return endIdx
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
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].EndLine < out[j].EndLine
	})
	return out, true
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
	lines := strings.Split(text, "\n")
	return extractSymbolsFromLines(rel, lines)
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
	isPy := ext == ".py"
	st := newBraceScanState(rel)
	var out []symbolInfo
	for i, line := range lines {
		atCode := st.atCodeLevel()
		if !isPy {
			st.scanLine(line)
		}
		if !atCode {
			continue
		}

		matched := false
		for _, spec := range symbolExtractors {
			if m := spec.re.FindStringSubmatch(line); len(m) == 2 {
				name := m[1]
				if !ignoredControlKeywords[name] {
					endIdx := findBlockEnd(rel, lines, i, isPy)
					out = append(out, symbolInfo{
						Name:    name,
						Kind:    spec.kind,
						Line:    i + 1,
						EndLine: endIdx + 1,
					})
				}
				matched = true
				break
			}
		}
		if !matched && !isPy {
			if m := multilineMethodStart.FindStringSubmatch(line); len(m) == 2 {
				name := m[1]
				if !ignoredControlKeywords[name] && looksLikeMultilineMethod(rel, lines, i) {
					endIdx := findBlockEnd(rel, lines, i, isPy)
					out = append(out, symbolInfo{
						Name:    name,
						Kind:    "method",
						Line:    i + 1,
						EndLine: endIdx + 1,
					})
				}
			}
		}
	}
	return out
}

// extractFunctionAt finds the innermost enclosing function/method/class containing 1-based lineNum.
// If lineNum is top-level (not inside any symbol), Found is false and Text contains ±15 lines around lineNum.
func extractFunctionAt(rel, text string, lineNum, maxLines int) readFnResult {
	lines := strings.Split(text, "\n")
	if lineNum < 1 || lineNum > len(lines) {
		return readFnResult{Found: false, File: rel}
	}
	syms := extractSymbolsFromLines(rel, lines)
	return extractFunctionAtWithSymbols(rel, lines, syms, lineNum, maxLines)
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
	syms := extractSymbolsFromLines(rel, lines)
	return extractFunctionWithSymbols(rel, lines, syms, symbol, maxLines)
}

// extractFunctionsBatch resolves an ordered list of symbol names in a single parse pass.
func extractFunctionsBatch(rel, text string, symbols []string, maxLines int) []readFnResult {
	lines := strings.Split(text, "\n")
	syms := extractSymbolsFromLines(rel, lines)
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
	Rel     string
	Data    []byte
	Missing bool
}

func appendBoundedNumberedLines(b *strings.Builder, lines []string, startIdx, endIdx, maxBytes int) {
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx > len(lines) {
		endIdx = len(lines)
	}
	for i := startIdx; i < endIdx; i++ {
		lineStr := fmt.Sprintf("%4d: %s\n", i+1, lines[i])
		if maxBytes > 0 && b.Len()+len(lineStr) > maxBytes {
			break
		}
		b.WriteString(lineStr)
	}
}

func formatReadSmartOutline(rel string, lines []string, byteSize, share int, opts readSmartOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, len(lines), byteSize)

	var syms []symbolInfo
	if opts.Symbols {
		syms = extractSymbolsFromLines(rel, lines)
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
			headEnd := opts.HeadLines
			if headEnd > len(lines) {
				headEnd = len(lines)
			}
			fmt.Fprintf(&b, "--- head (1..%d) ---\n", headEnd)
			appendBoundedNumberedLines(&b, lines, 0, headEnd, share)
		}
		return b.String()
	}

	headEnd := opts.HeadLines
	if headEnd > len(lines) {
		headEnd = len(lines)
	}
	hasTail := opts.TailLines > 0 && len(lines) > headEnd
	headLimit := share
	if hasTail && share > b.Len() {
		headLimit = b.Len() + ((share-b.Len())*65)/100
	}
	if headEnd > 0 && share-b.Len() >= 60 {
		fmt.Fprintf(&b, "--- head (1..%d) ---\n", headEnd)
		appendBoundedNumberedLines(&b, lines, 0, headEnd, headLimit)
	}
	if hasTail && share-b.Len() >= 80 {
		tailStart := max(len(lines)-opts.TailLines, headEnd)
		if tailStart < len(lines) {
			fmt.Fprintf(&b, "--- tail (%d..%d) ---\n", tailStart+1, len(lines))
			appendBoundedNumberedLines(&b, lines, tailStart, len(lines), share)
		}
	}
	return b.String()
}

// formatReadSmart formats small files with full 1-based numbered lines and automatically
// switches large or budget-exceeding files to symbol/head/tail outlines within MaxBytes.
func formatReadSmart(entries []readSmartEntry, opts readSmartOptions) string {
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
	if len(entries) == 0 {
		return ""
	}

	type prepared struct {
		entry       readSmartEntry
		lines       []string
		fullHeader  string
		fullBodyLen int
		isSmall     bool
	}

	prep := make([]prepared, len(entries))
	allSmall := true
	totalFullBytes := 0
	for i, e := range entries {
		if e.Missing {
			hdr := fmt.Sprintf("=== %s [not found] ===\n", e.Rel)
			prep[i] = prepared{entry: e, fullHeader: hdr, isSmall: true}
			totalFullBytes += len(hdr)
			continue
		}
		lines := strings.Split(string(e.Data), "\n")
		hdr := fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", e.Rel, len(lines), len(e.Data))
		bodyLen := numberedLinesByteLen(len(e.Data), len(lines))
		small := len(lines) <= opts.MaxLines
		if !small {
			allSmall = false
		}
		prep[i] = prepared{
			entry:       e,
			lines:       lines,
			fullHeader:  hdr,
			fullBodyLen: bodyLen,
			isSmall:     small,
		}
		totalFullBytes += len(hdr) + bodyLen + 1
	}

	if allSmall && totalFullBytes <= opts.MaxBytes {
		var b strings.Builder
		b.Grow(totalFullBytes)
		for _, p := range prep {
			b.WriteString(p.fullHeader)
			if !p.entry.Missing {
				b.WriteString(formatNumberedLines(p.lines, 1))
				b.WriteByte('\n')
			}
		}
		return strings.TrimRight(b.String(), "\n")
	}

	var b strings.Builder
	remaining := opts.MaxBytes
	for i, p := range prep {
		if p.entry.Missing {
			b.WriteString(p.fullHeader)
			remaining -= len(p.fullHeader)
			continue
		}
		filesLeft := len(prep) - i
		share := remaining / filesLeft
		if len(prep) == 1 {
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

		if p.isSmall && len(p.fullHeader)+p.fullBodyLen+1 <= share {
			b.WriteString(p.fullHeader)
			b.WriteString(formatNumberedLines(p.lines, 1))
			b.WriteByte('\n')
			remaining -= len(p.fullHeader) + p.fullBodyLen + 1
			continue
		}

		sec := formatReadSmartOutline(p.entry.Rel, p.lines, len(p.entry.Data), share, opts)
		b.WriteString(sec)
		if !strings.HasSuffix(sec, "\n") {
			b.WriteByte('\n')
		}
		remaining -= len(sec)
	}
	return strings.TrimRight(b.String(), "\n")
}
