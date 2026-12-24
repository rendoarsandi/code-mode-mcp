package main

import (
	"bytes"
	"path"
	"path/filepath"
	"strings"

	"github.com/dop251/goja"
)

type callerEntry struct {
	File      string   `json:"file"`
	Caller    string   `json:"caller"`
	Receiver  string   `json:"receiver,omitempty"`
	StartLine int      `json:"startLine"`
	EndLine   int      `json:"endLine"`
	HitLines  []int    `json:"hitLines"`
	Snippets  []string `json:"snippets"`
	Text      string   `json:"text,omitempty"`
	fileIdx   int
}

// ToJSON is invoked only by Goja's JSON.stringify (via TagFieldNameMapper
// mapping ToJSON -> toJSON) so empty receiver/text fields are omitted in JS
// JSON output while Go encoding/json marshals the struct directly using tags
// without json.Marshaler/appendCompact overhead.
func (e *callerEntry) ToJSON() map[string]any {
	m := map[string]any{
		"file":      e.File,
		"caller":    e.Caller,
		"startLine": e.StartLine,
		"endLine":   e.EndLine,
		"hitLines":  e.HitLines,
		"snippets":  e.Snippets,
	}
	if e.Receiver != "" {
		m["receiver"] = e.Receiver
	}
	if e.Text != "" {
		m["text"] = e.Text
	}
	return m
}

func (s *sandbox) expandSearchDirGlob(pattern string) string {
	pat := strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/")
	if pat == "" || strings.ContainsAny(pat, "*?{") || filepath.IsAbs(pat) || filepath.VolumeName(pat) != "" {
		return pattern
	}
	for _, seg := range strings.Split(pat, "/") {
		if seg == ".." {
			return pattern
		}
	}
	clean := path.Clean(pat)
	if strings.HasPrefix(clean, "/") {
		return pattern
	}
	realRoot, ok, err := s.resolveWalkRealRoot()
	if err != nil || !ok {
		return pattern
	}
	if clean == "." {
		return "**/*"
	}
	if _, isDir := s.narrowWalkRoot(realRoot, clean, compiledGlobSet{}); isDir {
		return clean + "/**/*"
	}
	return pattern
}

func fsGrep(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grep(regex, globOrOpts?, optsOrMaxHits?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
	}
	rawPattern, re := parseRegexArg(vm, call.Arguments[0], sig)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 200, "maxHits", "max")
	rawPattern, re = applyRegexOptFlags(vm, rawPattern, re, opts.ignoreCase, opts.flags, sig)
	matcher := newGrepMatcher(re)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgs(vm, sb, opts, entries, rawPattern, "fs.grep", sig)
	type hit struct {
		File string `json:"file"`
		Line int    `json:"line"`
		Text string `json:"text"`
	}
	perFile := make([][]hit, len(entries))
	skippedLarge, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		var local []hit
		matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			trimmed := strings.TrimSpace(string(lineBytes))
			if len(trimmed) > 200 {
				trimmed = trimmed[:200] + "..."
			}
			local = append(local, hit{File: rel, Line: lineNum, Text: trimmed})
			return len(local) < opts.maxCount+1
		})
		perFile[idx] = local
		return len(local)
	})
	if err != nil {
		panic(vm.NewGoError(err))
	}
	hits, truncated := flattenSearchResults(perFile, opts.maxCount)
	props := map[string]any{"truncated": truncated}
	if skippedLarge > 0 {
		props["skippedLargeFiles"] = skippedLarge
	}
	return toJSArrayWithProps(vm, hits, props)
}

type grepFnEntry struct {
	Found     bool   `json:"found"`
	File      string `json:"file"`
	Symbol    string `json:"symbol"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature,omitempty"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	HitLines  []int  `json:"hitLines"`
	Truncated bool   `json:"truncated,omitempty"`
	Text      string `json:"text"`
	fileIdx   int
}

func (e grepFnEntry) ToJSON() map[string]any {
	m := map[string]any{
		"found":     e.Found,
		"file":      e.File,
		"symbol":    e.Symbol,
		"startLine": e.StartLine,
		"endLine":   e.EndLine,
		"hitLines":  e.HitLines,
		"text":      e.Text,
	}
	if e.Receiver != "" {
		m["receiver"] = e.Receiver
	}
	if e.Signature != "" {
		m["signature"] = e.Signature
	}
	if e.Truncated {
		m["truncated"] = true
	}
	return m
}

type symHit struct {
	File      string `json:"file"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature,omitempty"`
	Line      int    `json:"line"`
	EndLine   int    `json:"endLine"`
	Truncated bool   `json:"truncated,omitempty"`
	Text      string `json:"text,omitempty"`
}

func (h symHit) ToJSON() map[string]any {
	m := map[string]any{
		"file":    h.File,
		"name":    h.Name,
		"kind":    h.Kind,
		"line":    h.Line,
		"endLine": h.EndLine,
	}
	if h.Receiver != "" {
		m["receiver"] = h.Receiver
	}
	if h.Signature != "" {
		m["signature"] = h.Signature
	}
	if h.Truncated {
		m["truncated"] = true
	}
	if h.Text != "" {
		m["text"] = h.Text
	}
	return m
}

func fsGrepFn(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
	}
	rawPattern, re := parseRegexArg(vm, call.Arguments[0], sig)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 8, "maxFns", "max")
	opts.maxCount = min(opts.maxCount, 30)
	rawPattern, re = applyRegexOptFlags(vm, rawPattern, re, opts.ignoreCase, opts.flags, sig)
	matcher := newGrepMatcher(re)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgs(vm, sb, opts, entries, rawPattern, "fs.grepFn", sig)

	type grepFnKey struct {
		startLine int
		endLine   int
	}
	perFile := make([][]*grepFnEntry, len(entries))
	if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		var lineCount int
		var initialized bool
		var zeroCopySyms bool
		var cursor symbolCursor
		var local []*grepFnEntry
		var seen map[grepFnKey]*grepFnEntry
		matcher.scanLines(data, func(lineNum int, _ []byte) bool {
			if !initialized {
				initialized = true
				var syms []symbolInfo
				isGo := strings.EqualFold(filepath.Ext(rel), ".go")
				if isGo {
					if goSyms, ok := extractGoSymbolsFromBytes(rel, data); ok {
						syms = goSyms
						lineCount = bytes.Count(data, newlineByteSlice) + 1
						zeroCopySyms = true
					}
				}
				if !zeroCopySyms {
					text := string(data)
					lines := strings.Split(text, "\n")
					lineCount = len(lines)
					if isGo {
						syms = extractSymbolsFromLinesNonAST(rel, ".go", lines)
					} else {
						syms = extractSymbolsWithText(rel, text, lines)
					}
				}
				cursor = newSymbolCursor(syms)
				local = make([]*grepFnEntry, 0, 4)
				seen = make(map[grepFnKey]*grepFnEntry)
			}
			fn := cursor.atMetaLineCount(rel, lineCount, lineNum, opts.maxLines)
			key := grepFnKey{startLine: fn.StartLine, endLine: fn.EndLine}
			if existing, ok := seen[key]; ok {
				existing.HitLines = append(existing.HitLines, lineNum)
				return true
			}
			if len(local) >= opts.maxCount+1 {
				return false
			}
			storedSymbol := fn.Symbol
			storedReceiver := fn.Receiver
			storedSignature := fn.Signature
			if zeroCopySyms {
				if storedSymbol != "" {
					storedSymbol = strings.Clone(storedSymbol)
				}
				if storedReceiver != "" {
					storedReceiver = strings.Clone(storedReceiver)
				}
				if storedSignature != "" {
					storedSignature = strings.Clone(storedSignature)
				}
			}
			entry := &grepFnEntry{
				Found:     fn.Found,
				File:      fn.File,
				Symbol:    storedSymbol,
				Receiver:  storedReceiver,
				Signature: storedSignature,
				StartLine: fn.StartLine,
				EndLine:   fn.EndLine,
				HitLines:  []int{lineNum},
				Truncated: fn.Truncated,
				fileIdx:   idx,
			}
			seen[key] = entry
			local = append(local, entry)
			return true
		})
		perFile[idx] = local
		return len(local)
	}); err != nil {
		panic(vm.NewGoError(err))
	}

	results, truncated := flattenSearchResults(perFile, opts.maxCount)
	var fmtScratch []byte
	for i := 0; i < len(results); {
		fileIdx := results[i].fileIdx
		j := i + 1
		for j < len(results) && results[j].fileIdx == fileIdx {
			j++
		}
		data, nextScratch, ok := sb.readEntryForDeferredFormat(entries[fileIdx], fmtScratch)
		fmtScratch = nextScratch
		if ok {
			for k := i; k < j; k++ {
				results[k].Text = formatFnResultTextBytes(data, results[k].StartLine, results[k].EndLine)
			}
		}
		i = j
	}
	return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
}

func fsFindSymbol(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.findSymbol(name, globOrOpts?, opts?)"
	query := requireJSTrimmedStringArg(vm, call, 0, sig, "symbol name")
	baseName := extractBaseSymbolName(query)
	baseBytes := []byte(baseName)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 20, "maxResults", "max")
	opts.maxCount = min(opts.maxCount, 100)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntriesFilteredView(opts.globPat, 2000, opts.ignore, supportsSymbolExtraction)
	if err != nil {
		panic(vm.NewGoError(err))
	}

	perFile := make([][]symHit, len(entries))
	if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		if !bytes.Contains(data, baseBytes) {
			return 0
		}
		ext := strings.ToLower(filepath.Ext(rel))
		if ext == ".go" {
			if !mayDeclareGoSymbol(data, baseBytes) {
				return 0
			}
		} else if !mayDeclareNonGoSymbol(ext, data, baseBytes) {
			return 0
		}
		text := string(data)
		syms := extractSymbols(rel, text)
		var lines []string
		var local []symHit
		for _, sym := range syms {
			if !matchesSymbolQuery(sym, query) {
				continue
			}
			h := symHit{
				File:      rel,
				Name:      sym.Name,
				Kind:      sym.Kind,
				Receiver:  sym.Receiver,
				Signature: sym.Signature,
				Line:      sym.Line,
				EndLine:   sym.EndLine,
			}
			if opts.includeText {
				if lines == nil {
					lines = strings.Split(text, "\n")
				}
				fn := buildFnResult(rel, sym.Name, lines, sym.Line-1, sym.EndLine-1, opts.maxLines, nil)
				h.Text = fn.Text
				h.Truncated = fn.Truncated
			}
			local = append(local, h)
			if len(local) >= opts.maxCount+1 {
				break
			}
		}
		perFile[idx] = local
		return len(local)
	}); err != nil {
		panic(vm.NewGoError(err))
	}

	results, truncated := flattenSearchResults(perFile, opts.maxCount)
	return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
}

func fsCallers(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.callers(symbol, globOrOpts?, opts?)"
	rawSym := requireJSTrimmedStringArg(vm, call, 0, sig, "symbol name")
	baseName := extractBaseSymbolName(rawSym)
	if baseName == "" {
		panic(vm.NewTypeError(sig + ": symbol name cannot be empty"))
	}
	matcher := newWordBoundaryMatcher(baseName)
	matcher.skipComments = true
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 30, "maxCallers", "max")
	opts.maxCount = min(opts.maxCount, 100)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}

	type callerKey struct {
		caller    string
		startLine int
		endLine   int
	}
	perFile := make([][]*callerEntry, len(entries))
	if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		var lines []string
		var lineCount int
		var initialized bool
		var zeroCopySyms bool
		var cursor symbolCursor
		var defLines map[int]bool
		var local []*callerEntry
		var seen map[callerKey]*callerEntry

		matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			if !initialized {
				initialized = true
				var syms []symbolInfo
				isGo := strings.EqualFold(filepath.Ext(rel), ".go")
				if isGo {
					if goSyms, ok := extractGoSymbolsFromBytes(rel, data); ok {
						syms = goSyms
						lineCount = bytes.Count(data, newlineByteSlice) + 1
						zeroCopySyms = true
					}
				}
				if !zeroCopySyms {
					text := string(data)
					lines = strings.Split(text, "\n")
					lineCount = len(lines)
					if isGo {
						syms = extractSymbolsFromLinesNonAST(rel, ".go", lines)
					} else {
						syms = extractSymbolsWithText(rel, text, lines)
					}
				}
				cursor = newSymbolCursor(syms)
				for _, s := range syms {
					if s.Name == baseName {
						if defLines == nil {
							defLines = make(map[int]bool)
						}
						defLines[s.Line] = true
					}
				}
				local = make([]*callerEntry, 0, 4)
				seen = make(map[callerKey]*callerEntry)
			}
			if defLines[lineNum] {
				return true
			}
			var fn readFnResult
			if opts.includeText {
				fn = cursor.atMetaLineCount(rel, lineCount, lineNum, opts.maxLines)
			} else {
				fn = cursor.atExactMetaLineCount(rel, lineCount, lineNum)
			}
			callerName := fn.Symbol
			if !fn.Found || callerName == "" {
				callerName = "<top-level>"
			}
			key := callerKey{caller: callerName, startLine: fn.StartLine, endLine: fn.EndLine}
			if existing, ok := seen[key]; ok {
				existing.HitLines = append(existing.HitLines, lineNum)
				if len(existing.Snippets) < 3 {
					if zeroCopySyms {
						existing.Snippets = append(existing.Snippets, formatCallerSnippetBytes(lineBytes))
					} else {
						existing.Snippets = append(existing.Snippets, formatCallerSnippet(lines[lineNum-1]))
					}
				}
				return true
			}
			if len(local) >= opts.maxCount+1 {
				return false
			}
			storedCaller := callerName
			storedReceiver := fn.Receiver
			if zeroCopySyms {
				if callerName != "<top-level>" {
					storedCaller = strings.Clone(callerName)
				}
				if storedReceiver != "" {
					storedReceiver = strings.Clone(storedReceiver)
				}
			}
			var snippet string
			if zeroCopySyms {
				snippet = formatCallerSnippetBytes(lineBytes)
			} else {
				snippet = formatCallerSnippet(lines[lineNum-1])
			}
			entry := &callerEntry{
				File:      rel,
				Caller:    storedCaller,
				Receiver:  storedReceiver,
				StartLine: fn.StartLine,
				EndLine:   fn.EndLine,
				HitLines:  []int{lineNum},
				Snippets:  []string{snippet},
				fileIdx:   idx,
			}
			seen[key] = entry
			local = append(local, entry)
			return true
		})
		perFile[idx] = local
		return len(local)
	}); err != nil {
		panic(vm.NewGoError(err))
	}

	results, truncated := flattenSearchResults(perFile, opts.maxCount)
	if opts.includeText {
		var fmtScratch []byte
		for i := 0; i < len(results); {
			fileIdx := results[i].fileIdx
			j := i + 1
			for j < len(results) && results[j].fileIdx == fileIdx {
				j++
			}
			data, nextScratch, ok := sb.readEntryForDeferredFormat(entries[fileIdx], fmtScratch)
			fmtScratch = nextScratch
			if ok {
				for k := i; k < j; k++ {
					results[k].Text = formatFnResultTextBytes(data, results[k].StartLine, results[k].EndLine)
				}
			}
			i = j
		}
	}
	return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
}
