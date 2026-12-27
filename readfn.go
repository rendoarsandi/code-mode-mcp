package main

import (
	"bytes"
	"cmp"
	"slices"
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

func (r readFnResult) ToJSON() map[string]any {
	m := map[string]any{
		"found":  r.Found,
		"file":   r.File,
		"symbol": r.Symbol,
	}
	if r.Receiver != "" {
		m["receiver"] = r.Receiver
	}
	if r.Signature != "" {
		m["signature"] = r.Signature
	}
	if r.StartLine != 0 {
		m["startLine"] = r.StartLine
	}
	if r.EndLine != 0 {
		m["endLine"] = r.EndLine
	}
	if r.Truncated {
		m["truncated"] = true
	}
	if r.Text != "" {
		m["text"] = r.Text
	}
	if len(r.Matches) > 0 {
		m["matches"] = r.Matches
	}
	if len(r.Suggestions) > 0 {
		m["suggestions"] = r.Suggestions
	}
	return m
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

func buildFnResultMeta(rel, symbol string, totalLines, defIdx, endIdx, maxLines int, matches []int) readFnResult {
	if maxLines <= 0 {
		maxLines = 200
	}
	maxLines = min(maxLines, 1000)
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
	endLine = min(endLine, len(lines))
	return formatNumberedLines(lines[startLine-1:endLine], startLine)
}

// formatFnResultTextBytes formats 1-based inclusive line range [startLine, endLine]
// directly from raw file bytes without copying the whole file to a string or splitting
// all lines. Output is byte-for-byte identical to formatFnResultText(strings.Split(string(data), "\n"), startLine, endLine).
func formatFnResultTextBytes(data []byte, startLine, endLine int) string {
	if startLine < 1 || endLine < startLine {
		return ""
	}
	pos := 0
	line := 1
	for line < startLine {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			return ""
		}
		pos += nl + 1
		line++
	}
	rangeStart := pos
	actualLines := 1
	for line < endLine {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			pos = len(data)
			break
		}
		pos += nl + 1
		line++
		actualLines++
	}
	var rangeEnd int
	if line == endLine {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			rangeEnd = len(data)
		} else {
			rangeEnd = pos + nl
		}
	} else {
		rangeEnd = len(data)
	}
	span := data[rangeStart:rangeEnd]
	total := len(span) + numberedLinePrefixBytes(startLine, actualLines)
	var b strings.Builder
	b.Grow(total)
	var prefixBuf [24]byte
	cur := span
	for i := range actualLines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.Write(formatLinePrefix(&prefixBuf, startLine+i))
		nl := bytes.IndexByte(cur, '\n')
		if nl < 0 {
			b.Write(cur)
			break
		}
		b.Write(cur[:nl])
		cur = cur[nl+1:]
	}
	return b.String()
}

func buildFnResult(rel, symbol string, lines []string, defIdx, endIdx, maxLines int, matches []int) readFnResult {
	res := buildFnResultMeta(rel, symbol, len(lines), defIdx, endIdx, maxLines, matches)
	res.Text = formatFnResultText(lines, res.StartLine, res.EndLine)
	return res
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

// isBetterEnclosingSymbol reports whether cand is a better innermost enclosing
// symbol than syms[bestIdx] (with span bestSpan), preferring smaller line spans
// and breaking exact ties in favor of non-class symbols over class symbols.
func isBetterEnclosingSymbol(syms []symbolInfo, bestIdx, bestSpan int, cand symbolInfo, span int) bool {
	return bestIdx < 0 || span < bestSpan || (span == bestSpan && syms[bestIdx].Kind == "class" && cand.Kind != "class")
}

// extractFunctionAt finds the innermost enclosing function/method/class containing 1-based lineNum.
// If lineNum is top-level (not inside any symbol), Found is false and Text contains ±15 lines around lineNum.
func extractFunctionAt(rel, text string, lineNum, maxLines int) readFnResult {
	return extractFunctionAtBytes(rel, stringToReadOnlyBytes(text), lineNum, maxLines)
}

// extractFunctionAtBytes is the byte-slice variant of extractFunctionAt.
// Retained symbol strings are cloned so the returned result never aliases data.
func extractFunctionAtBytes(rel string, data []byte, lineNum, maxLines int) readFnResult {
	lineCount := bytes.Count(data, []byte{'\n'}) + 1
	if lineNum < 1 || lineNum > lineCount {
		return readFnResult{Found: false, File: rel}
	}
	symPtr := getSymbolScratch()
	defer putSymbolScratch(symPtr)
	syms := extractSymbolsFromBytesInto(rel, data, *symPtr)
	*symPtr = syms
	bestIdx := -1
	bestSpan := lineCount + 1
	for i, sym := range syms {
		if sym.Line <= lineNum && lineNum <= sym.EndLine {
			span := sym.EndLine - sym.Line
			if isBetterEnclosingSymbol(syms, bestIdx, bestSpan, sym, span) {
				bestIdx = i
				bestSpan = span
			}
		}
	}
	res := buildFunctionAtMetaResult(rel, lineCount, syms, bestIdx, lineNum, maxLines)
	res.Symbol = strings.Clone(res.Symbol)
	res.Receiver = strings.Clone(res.Receiver)
	res.Signature = strings.Clone(res.Signature)
	res.Text = formatFnResultTextBytes(data, res.StartLine, res.EndLine)
	return res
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
	return c.atMetaLineCount(rel, len(lines), lineNum, maxLines)
}

func (c *symbolCursor) bestEnclosingIdx(lineCount, lineNum int) int {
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
	bestSpan := lineCount + 1
	for _, idx := range c.active {
		sym := c.syms[idx]
		span := sym.EndLine - sym.Line
		if isBetterEnclosingSymbol(c.syms, bestIdx, bestSpan, sym, span) {
			bestIdx = idx
			bestSpan = span
		}
	}
	return bestIdx
}

func (c *symbolCursor) atMetaLineCount(rel string, lineCount, lineNum, maxLines int) readFnResult {
	if lineNum < 1 || lineNum > lineCount {
		return readFnResult{Found: false, File: rel}
	}
	bestIdx := c.bestEnclosingIdx(lineCount, lineNum)
	return buildFunctionAtMetaResult(rel, lineCount, c.syms, bestIdx, lineNum, maxLines)
}

// atExactMetaLineCount returns the exact enclosing symbol bounds (Line..EndLine)
// without ±2 context padding or maxLines clamping, so callers like fs.callers
// always enclose every hitLine inside [StartLine, EndLine].
func (c *symbolCursor) atExactMetaLineCount(rel string, lineCount, lineNum int) readFnResult {
	if lineNum < 1 || lineNum > lineCount {
		return readFnResult{Found: false, File: rel}
	}
	bestIdx := c.bestEnclosingIdx(lineCount, lineNum)
	if bestIdx >= 0 {
		best := c.syms[bestIdx]
		return readFnResult{
			Found:     true,
			File:      rel,
			Symbol:    best.Name,
			Receiver:  best.Receiver,
			Signature: best.Signature,
			StartLine: best.Line,
			EndLine:   best.EndLine,
		}
	}
	return buildFunctionAtMetaResult(rel, lineCount, c.syms, -1, lineNum, 0)
}

func buildFunctionAtMetaResult(rel string, lineCount int, syms []symbolInfo, bestIdx, lineNum, maxLines int) readFnResult {
	if bestIdx >= 0 {
		best := syms[bestIdx]
		res := buildFnResultMeta(rel, best.Name, lineCount, best.Line-1, best.EndLine-1, maxLines, nil)
		res.Receiver = best.Receiver
		res.Signature = best.Signature
		return res
	}

	// Fallback for top-level code: compute ±15 line window around lineNum with Found: false.
	startIdx := max(lineNum-1-15, 0)
	endIdx := lineNum - 1 + 15
	if endIdx >= lineCount {
		endIdx = lineCount - 1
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
			if isBetterEnclosingSymbol(syms, bestIdx, bestSpan, sym, span) {
				bestIdx = i
				bestSpan = span
			}
		}
	}
	return buildFunctionAtMetaResult(rel, len(lines), syms, bestIdx, lineNum, maxLines)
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

// extractFunctionWithSymbolsBytes locates a symbol definition using raw bytes
// and pre-extracted symbols. Retained symbol and suggestion strings are cloned
// so the returned result never aliases data.
func extractFunctionWithSymbolsBytes(rel string, data []byte, lineCount int, syms []symbolInfo, symbol string, maxLines int) readFnResult {
	var matchedSyms []symbolInfo
	var matchLines []int
	for _, sym := range syms {
		if matchesSymbolQuery(sym, symbol) {
			matchedSyms = append(matchedSyms, sym)
			matchLines = append(matchLines, sym.Line)
		}
	}

	if len(matchedSyms) == 0 {
		suggestions := suggestFromSymbols(syms, symbol, 5)
		for i, s := range suggestions {
			suggestions[i] = strings.Clone(s)
		}
		return readFnResult{
			Found:       false,
			File:        rel,
			Symbol:      symbol,
			Suggestions: suggestions,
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

	res := buildFnResultMeta(rel, strings.Clone(chosen.Name), lineCount, chosen.Line-1, chosen.EndLine-1, maxLines, matchLines)
	res.Receiver = strings.Clone(chosen.Receiver)
	res.Signature = strings.Clone(chosen.Signature)
	res.Text = formatFnResultTextBytes(data, res.StartLine, res.EndLine)
	return res
}

// extractFunction locates a function/method/class definition by symbol name and returns
// its full body with 1-based line numbers so callers never miss surrounding lines.
// If multiple symbols share the name, Matches lists all 1-based definition line numbers.
func extractFunction(rel, text, symbol string, maxLines int) readFnResult {
	return extractFunctionBytes(rel, stringToReadOnlyBytes(text), symbol, maxLines)
}

// extractFunctionBytes is the byte-slice variant of extractFunction.
func extractFunctionBytes(rel string, data []byte, symbol string, maxLines int) readFnResult {
	lineCount := bytes.Count(data, []byte{'\n'}) + 1
	symPtr := getSymbolScratch()
	defer putSymbolScratch(symPtr)
	syms := extractSymbolsFromBytesInto(rel, data, *symPtr)
	*symPtr = syms
	return extractFunctionWithSymbolsBytes(rel, data, lineCount, syms, symbol, maxLines)
}

// extractFunctionsBatch resolves an ordered list of symbol names in a single parse pass.
func extractFunctionsBatch(rel, text string, symbols []string, maxLines int) []readFnResult {
	return extractFunctionsBatchBytes(rel, stringToReadOnlyBytes(text), symbols, maxLines)
}

// extractFunctionsBatchBytes is the byte-slice variant of extractFunctionsBatch.
func extractFunctionsBatchBytes(rel string, data []byte, symbols []string, maxLines int) []readFnResult {
	lineCount := bytes.Count(data, []byte{'\n'}) + 1
	symPtr := getSymbolScratch()
	defer putSymbolScratch(symPtr)
	syms := extractSymbolsFromBytesInto(rel, data, *symPtr)
	*symPtr = syms
	out := make([]readFnResult, len(symbols))
	for i, sym := range symbols {
		trimmed := strings.TrimSpace(sym)
		if trimmed == "" {
			out[i] = readFnResult{Found: false, File: rel, Symbol: ""}
			continue
		}
		out[i] = extractFunctionWithSymbolsBytes(rel, data, lineCount, syms, trimmed, maxLines)
	}
	return out
}
