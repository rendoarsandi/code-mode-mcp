package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"unsafe"
)

// stringToReadOnlyBytes returns a zero-copy read-only byte slice view over s.
// Callers must never mutate the returned slice.
func stringToReadOnlyBytes(s string) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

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

func symbolSliceCapHint(lineCount, linesPerSym int) int {
	hint := lineCount/linesPerSym + 4
	if hint < 8 {
		return 8
	}
	if hint > 64 {
		return 64
	}
	return hint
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

func extractBraceSymbolsInto(ext string, lines []string, dst []symbolInfo) []symbolInfo {
	if len(lines) == 0 {
		if cap(dst) > 0 {
			return dst[:0]
		}
		return nil
	}
	var ring lineScanRing
	ring.init(lines, ext == ".go", isJSOrTSExt(ext))
	return extractBraceSymbolsFromRing(ext, &ring, symbolSliceCapHint(len(lines), 16), dst)
}

// extractBraceSymbolsFromBytesInto scans brace-delimited symbols directly over
// raw file bytes without copying string(data) or splitting lines. Returned
// symbol strings may alias data.
func extractBraceSymbolsFromBytesInto(ext string, data []byte, dst []symbolInfo) []symbolInfo {
	var ring lineScanRing
	ring.initBytes(data, ext == ".go", isJSOrTSExt(ext))
	return extractBraceSymbolsFromRing(ext, &ring, symbolSliceCapHint(len(data)/40+1, 16), dst)
}

func extractBraceSymbolsFromRing(ext string, ring *lineScanRing, capHint int, dst []symbolInfo) []symbolInfo {
	isJS := isJSOrTSExt(ext)
	isGo := ext == ".go"
	isRS := ext == ".rs"

	var out []symbolInfo
	if cap(dst) > 0 {
		out = dst[:0]
	}
	var braceStackBuf [32]openBraceSym
	braceStack := braceStackBuf[:0]
	var pendingBuf [8]pendingBraceSym
	pending := pendingBuf[:0]

	cumBrace := 0
	cumParen := 0
	lineCount := 0

	for i := 0; ; i++ {
		var line string
		var sc lineScan
		if i == ring.scanned {
			var ok bool
			line, ok = ring.nextRawLine()
			if !ok {
				break
			}
			atCode := !ring.st.inBlockComment && !ring.st.inBacktick
			opened, delta, pDelta := ring.st.scanLine(line)
			ring.scanned = i + 1
			sc = lineScan{
				atCode:     atCode,
				opened:     opened,
				delta:      delta,
				parenDelta: pDelta,
			}
		} else {
			ent, ok := ring.entryAt(i)
			if !ok {
				break
			}
			line = ent.line
			sc = ent.scan
		}
		lineCount = i + 1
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
		if isMultiline && !looksLikeMultilineMethod(ring, i, line, sc) {
			continue
		}

		if out == nil {
			out = make([]symbolInfo, 0, capHint)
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
	eofLine := lineCount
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

// tryExtractGoSymbolsInto attempts Go symbol extraction when ext is ".go",
// falling back to joining lines only when text is empty.
func tryExtractGoSymbolsInto(rel, ext, text string, lines []string, dst []symbolInfo) ([]symbolInfo, bool) {
	if ext != ".go" {
		return nil, false
	}
	if text == "" && len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}
	return extractGoSymbolsInto(rel, text, dst)
}

func extractSymbolsFromLinesNonAST(rel, ext string, lines []string) []symbolInfo {
	return extractSymbolsFromLinesNonASTInto(rel, ext, lines, nil)
}

func extractSymbolsFromLinesNonASTInto(rel, ext string, lines []string, dst []symbolInfo) []symbolInfo {
	if ext == ".smali" {
		return extractSmaliSymbolsInto(lines, dst)
	}
	if ext == ".py" || ext == ".pyi" {
		return extractPythonSymbolsInto(lines, dst)
	}
	if !supportsSymbolExtraction(rel) {
		if cap(dst) > 0 {
			return dst[:0]
		}
		return nil
	}
	return extractBraceSymbolsInto(ext, lines, dst)
}

// extractSymbolsFromBytesInto extracts symbol declarations directly from raw
// file bytes across Go, Python, Smali, and brace-delimited languages without
// copying string(data) or splitting lines. Returned Name/Receiver/Signature
// strings may alias data; callers must clone retained fields with strings.Clone
// whenever symbols outlive a pooled or mutable byte buffer.
func extractSymbolsFromBytesInto(rel string, data []byte, dst []symbolInfo) []symbolInfo {
	if !supportsSymbolExtraction(rel) {
		if cap(dst) > 0 {
			return dst[:0]
		}
		return nil
	}
	ext := strings.ToLower(filepath.Ext(rel))
	if ext == ".go" {
		if syms, ok := extractGoSymbolsFromBytesInto(rel, data, dst); ok {
			return syms
		}
		return extractBraceSymbolsFromBytesInto(".go", data, dst)
	}
	if ext == ".smali" {
		return extractSmaliSymbolsFromBytesInto(data, dst)
	}
	if ext == ".py" || ext == ".pyi" {
		return extractPythonSymbolsFromBytesInto(data, dst)
	}
	return extractBraceSymbolsFromBytesInto(ext, data, dst)
}

// extractSymbols returns all top-level and nested symbol declarations with 1-based line ranges,
// skipping matches inside multi-line block comments and template/raw strings.
func extractSymbols(rel, text string) []symbolInfo {
	return extractSymbolsInto(rel, text, nil)
}

func extractSymbolsInto(rel, text string, dst []symbolInfo) []symbolInfo {
	return extractSymbolsFromBytesInto(rel, stringToReadOnlyBytes(text), dst)
}

func extractSymbolsWithText(rel, text string, lines []string) []symbolInfo {
	return extractSymbolsWithTextInto(rel, text, lines, nil)
}

func extractSymbolsWithTextInto(rel, text string, lines []string, dst []symbolInfo) []symbolInfo {
	ext := strings.ToLower(filepath.Ext(rel))
	if syms, ok := tryExtractGoSymbolsInto(rel, ext, text, lines, dst); ok {
		return syms
	}
	return extractSymbolsFromLinesNonASTInto(rel, ext, lines, dst)
}

// matchSmaliDeclLine checks whether line is a Smali .method declaration whose
// bare name or full name+signature equals baseName, with zero heap allocations.
func matchSmaliDeclLine(line, baseName string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, ".method ") && !strings.HasPrefix(trimmed, ".method\t") {
		return false
	}
	decl := trimmed
	if hash := strings.IndexByte(decl, '#'); hash >= 0 {
		decl = strings.TrimSpace(decl[:hash])
	}
	tok, ok := smaliMethodToken(decl)
	if !ok {
		return false
	}
	if tok == baseName {
		return true
	}
	if paren := strings.IndexByte(tok, '('); paren > 0 {
		return tok[:paren] == baseName
	}
	return false
}

func isLineSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\f'
}

func isBraceDeclPrefixKeyword(tok string) bool {
	switch tok {
	case "function", "const", "let", "var", "class", "interface",
		"fn", "func", "type", "def",
		"public", "private", "protected", "static", "readonly",
		"override", "abstract", "async", "get", "set":
		return true
	}
	return false
}

// mayBePythonDeclHit cheaply checks whether data[hit:hitEnd] can be the symbol
// name in a Python `def` or `class` declaration (matching matchPythonDecl in
// symbols_nonbrace.go) before slicing the enclosing line.
func mayBePythonDeclHit(data []byte, hit, hitEnd int) bool {
	if hit == 0 {
		return false
	}
	if hitEnd < len(data) && asciiCharFlags[data[hitEnd]]&asciiFlagIdentPart != 0 {
		return false
	}
	if !isLineSpace(data[hit-1]) {
		return false
	}
	i := hit - 2
	for i >= 0 && isLineSpace(data[i]) {
		i--
	}
	end := i + 1
	if end >= 3 && data[end-3] == 'd' && data[end-2] == 'e' && data[end-1] == 'f' {
		return end == 3 || isASCIIWhitespace(data[end-4])
	}
	if end >= 5 && data[end-5] == 'c' && data[end-4] == 'l' && data[end-3] == 'a' && data[end-2] == 's' && data[end-1] == 's' {
		return end == 5 || isASCIIWhitespace(data[end-6])
	}
	return false
}

// mayBeSmaliDeclHit cheaply checks whether data[hit:hitEnd] can be the method
// name or full signature in a Smali `.method` declaration (matching
// matchSmaliDeclLine) before slicing the enclosing line.
func mayBeSmaliDeclHit(data []byte, hit, hitEnd int) bool {
	if hit == 0 {
		return false
	}
	prev := data[hit-1]
	if prev < 0x80 && prev != ' ' && prev != '\t' && prev != '\v' && prev != '\f' && prev != '\r' {
		return false
	}
	if hitEnd < len(data) {
		next := data[hitEnd]
		if next < 0x80 && next != '(' && next != '#' && next != ' ' && next != '\t' && next != '\n' && next != '\r' && next != '\v' && next != '\f' {
			return false
		}
	}
	return true
}

// mayBeBraceDeclHit cheaply checks whether data[hit:hitEnd] can be the declared
// symbol name in matchSymbolLine(line, isJS, false, isRS) before slicing the
// enclosing line.
func mayBeBraceDeclHit(data []byte, hit, hitEnd int, isRS bool) bool {
	if hitEnd < len(data) && asciiCharFlags[data[hitEnd]]&asciiFlagIdentPart != 0 {
		return false
	}
	if hit > 0 && asciiCharFlags[data[hit-1]]&asciiFlagIdentPart != 0 {
		// matchExportSymbolLine/matchAsyncSymbolLine/matchDefaultSymbolLine allow
		// parseFunctionDeclFromFunction with no whitespace after "function".
		return !isRS && hit >= 8 &&
			bytesToReadOnlyString(data[hit-8:hit]) == "function" &&
			(hit == 8 || isASCIIWhitespace(data[hit-9]))
	}
	i := hit - 1
	for i >= 0 && isLineSpace(data[i]) {
		i--
	}
	if i < 0 || data[i] == '\n' || data[i] == '*' || data[i] == ')' {
		return true
	}
	if asciiCharFlags[data[i]]&asciiFlagIdentPart == 0 {
		return false
	}
	tokEnd := i + 1
	for i > 0 && asciiCharFlags[data[i-1]]&asciiFlagIdentPart != 0 {
		i--
	}
	if i > 0 && !isASCIIWhitespace(data[i-1]) {
		return false
	}
	return isBraceDeclPrefixKeyword(bytesToReadOnlyString(data[i:tokEnd]))
}

// mayDeclareNonGoSymbol reports whether non-Go source data may contain a
// declaration of baseBytes for the given file extension. It jumps directly to
// candidate lines containing baseBytes using indexExactAnchored, rejects decoy
// hits with cheap boundary and prefix guards before slicing lines, and runs the
// exact single-line declaration matcher for ext using a temporary read-only
// string view that never escapes, allocating 0 bytes on decoy files.
func mayDeclareNonGoSymbol(ext string, data, baseBytes []byte) bool {
	if len(baseBytes) == 0 {
		return true
	}
	anchor := selectExactAnchor(baseBytes)
	firstHit := indexExactAnchored(data, baseBytes, anchor)
	if firstHit < 0 {
		return false
	}
	return mayDeclareNonGoSymbolAnchored(ext, data, baseBytes, anchor, firstHit)
}

func mayDeclareNonGoSymbolAnchored(ext string, data, baseBytes []byte, anchor, firstHit int) bool {
	if len(baseBytes) == 0 {
		return true
	}
	if firstHit < 0 {
		return false
	}
	ext = strings.ToLower(ext)
	isSmali := ext == ".smali"
	isPython := ext == ".py" || ext == ".pyi"
	isJS := !isSmali && !isPython && isJSOrTSExt(ext)
	isRS := ext == ".rs"
	baseName := bytesToReadOnlyString(baseBytes)

	n := len(data)
	baseLen := len(baseBytes)
	lastLineStart := 0
	for hit := firstHit; hit >= 0 && hit < n; {
		hitEnd := hit + baseLen
		var plausible bool
		if isSmali {
			plausible = mayBeSmaliDeclHit(data, hit, hitEnd)
		} else if isPython {
			plausible = mayBePythonDeclHit(data, hit, hitEnd)
		} else {
			plausible = mayBeBraceDeclHit(data, hit, hitEnd, isRS)
		}

		var nextPos int
		if plausible {
			lineStart := lastLineStart
			if prevNL := bytes.LastIndexByte(data[lastLineStart:hit], '\n'); prevNL >= 0 {
				lineStart = lastLineStart + prevNL + 1
			}
			lineEnd := n
			if nextNL := bytes.IndexByte(data[hitEnd:], '\n'); nextNL >= 0 {
				lineEnd = hitEnd + nextNL
			}
			lineView := bytesToReadOnlyString(data[lineStart:lineEnd])
			if isSmali {
				if matchSmaliDeclLine(lineView, baseName) {
					return true
				}
			} else if isPython {
				_, rest, isBlank, isComment := parsePythonLine(lineView)
				if !isBlank && !isComment {
					if name, _, ok := matchPythonDecl(rest); ok && name == baseName {
						return true
					}
				}
			} else {
				if name, _, _, ok := matchSymbolLine(lineView, isJS, false, isRS); ok && name == baseName {
					return true
				}
			}
			if lineEnd >= n {
				return false
			}
			nextPos = lineEnd + 1
			lastLineStart = nextPos
		} else {
			nextPos = hitEnd
		}

		if nextPos >= n {
			return false
		}
		relIdx := indexExactAnchored(data[nextPos:], baseBytes, anchor)
		if relIdx < 0 {
			return false
		}
		hit = nextPos + relIdx
	}
	return false
}
