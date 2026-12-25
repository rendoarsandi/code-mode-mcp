package main

import (
	"bytes"
	"path"
	"path/filepath"
	"strings"

	"github.com/dop251/goja"
)

const lazySeenMapThreshold = 8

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
	rawPattern, re, opts := parseSearchRegexAndOpts(vm, sb.ctx, call.Arguments, sig, "", 200, grepOptSpec)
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
	return toJSGrepArray(vm, hits, props)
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
	rawPattern, re, opts := parseSearchRegexAndOpts(vm, sb.ctx, call.Arguments, sig, "", 8, grepFnOptSpec)
	opts.maxCount = min(opts.maxCount, 30)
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
	if _, err := sb.scanEntriesParallelWithSymbols(entries, opts.maxCount, func(idx int, rel string, data []byte, symScratch []symbolInfo) (int, []symbolInfo) {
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
					if goSyms, ok := extractGoSymbolsFromBytesInto(rel, data, symScratch); ok {
						syms = goSyms
						symScratch = goSyms
						lineCount = bytes.Count(data, newlineByteSlice) + 1
						zeroCopySyms = true
					}
				}
				if !zeroCopySyms {
					text := string(data)
					lines := strings.Split(text, "\n")
					lineCount = len(lines)
					if isGo {
						syms = extractSymbolsFromLinesNonASTInto(rel, ".go", lines, symScratch)
					} else {
						syms = extractSymbolsWithTextInto(rel, text, lines, symScratch)
					}
					symScratch = syms
				}
				cursor = newSymbolCursor(syms)
				local = make([]*grepFnEntry, 0, 4)
			}
			fn := cursor.atMetaLineCount(rel, lineCount, lineNum, opts.maxLines)
			key := grepFnKey{startLine: fn.StartLine, endLine: fn.EndLine}
			var existing *grepFnEntry
			if n := len(local); n > 0 {
				if last := local[n-1]; last.StartLine == fn.StartLine && last.EndLine == fn.EndLine {
					existing = last
				} else if seen != nil {
					existing = seen[key]
				} else {
					for i := n - 2; i >= 0; i-- {
						cand := local[i]
						if cand.StartLine == fn.StartLine && cand.EndLine == fn.EndLine {
							existing = cand
							break
						}
					}
				}
			}
			if existing != nil {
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
			hitLines := make([]int, 1, 4)
			hitLines[0] = lineNum
			entry := &grepFnEntry{
				Found:     fn.Found,
				File:      fn.File,
				Symbol:    storedSymbol,
				Receiver:  storedReceiver,
				Signature: storedSignature,
				StartLine: fn.StartLine,
				EndLine:   fn.EndLine,
				HitLines:  hitLines,
				Truncated: fn.Truncated,
				fileIdx:   idx,
			}
			local = append(local, entry)
			if seen != nil {
				seen[key] = entry
			} else if len(local) > lazySeenMapThreshold {
				seen = make(map[grepFnKey]*grepFnEntry, len(local)*2)
				for _, e := range local {
					seen[grepFnKey{startLine: e.StartLine, endLine: e.EndLine}] = e
				}
			}
			return true
		})
		perFile[idx] = local
		return len(local), symScratch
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
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 20, findSymbolOptSpec)
	opts.maxCount = min(opts.maxCount, 100)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntriesFilteredView(opts.globPat, 2000, opts.ignore, supportsSymbolExtraction)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgs(vm, sb, opts, entries, query, "fs.findSymbol", sig)

	perFile := make([][]symHit, len(entries))
	if _, err := sb.scanEntriesParallelWithSymbols(entries, opts.maxCount, func(idx int, rel string, data []byte, symScratch []symbolInfo) (int, []symbolInfo) {
		if !bytes.Contains(data, baseBytes) {
			return 0, symScratch
		}
		ext := strings.ToLower(filepath.Ext(rel))
		if ext == ".go" {
			if !mayDeclareGoSymbol(data, baseBytes) {
				return 0, symScratch
			}
		} else if !mayDeclareNonGoSymbol(ext, data, baseBytes) {
			return 0, symScratch
		}
		text := string(data)
		syms := extractSymbolsInto(rel, text, symScratch)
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
		return len(local), syms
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
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 60, callersOptSpec)
	opts.maxCount = min(opts.maxCount, 100)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgs(vm, sb, opts, entries, rawSym, "fs.callers", sig)

	type callerKey struct {
		caller    string
		startLine int
		endLine   int
	}
	perFile := make([][]*callerEntry, len(entries))
	if _, err := sb.scanEntriesParallelWithSymbols(entries, opts.maxCount, func(idx int, rel string, data []byte, symScratch []symbolInfo) (int, []symbolInfo) {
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
					if goSyms, ok := extractGoSymbolsFromBytesInto(rel, data, symScratch); ok {
						syms = goSyms
						symScratch = goSyms
						lineCount = bytes.Count(data, newlineByteSlice) + 1
						zeroCopySyms = true
					}
				}
				if !zeroCopySyms {
					text := string(data)
					lines = strings.Split(text, "\n")
					lineCount = len(lines)
					if isGo {
						syms = extractSymbolsFromLinesNonASTInto(rel, ".go", lines, symScratch)
					} else {
						syms = extractSymbolsWithTextInto(rel, text, lines, symScratch)
					}
					symScratch = syms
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
			var existing *callerEntry
			if n := len(local); n > 0 {
				if last := local[n-1]; last.StartLine == fn.StartLine && last.EndLine == fn.EndLine && last.Caller == callerName {
					existing = last
				} else if seen != nil {
					existing = seen[callerKey{caller: callerName, startLine: fn.StartLine, endLine: fn.EndLine}]
				} else {
					for i := n - 2; i >= 0; i-- {
						cand := local[i]
						if cand.StartLine == fn.StartLine && cand.EndLine == fn.EndLine && cand.Caller == callerName {
							existing = cand
							break
						}
					}
				}
			}
			if existing != nil {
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
			hitLines := make([]int, 1, 4)
			hitLines[0] = lineNum
			snippets := make([]string, 1, 3)
			snippets[0] = snippet
			entry := &callerEntry{
				File:      rel,
				Caller:    storedCaller,
				Receiver:  storedReceiver,
				StartLine: fn.StartLine,
				EndLine:   fn.EndLine,
				HitLines:  hitLines,
				Snippets:  snippets,
				fileIdx:   idx,
			}
			local = append(local, entry)
			if seen != nil {
				seen[callerKey{caller: storedCaller, startLine: fn.StartLine, endLine: fn.EndLine}] = entry
			} else if len(local) > lazySeenMapThreshold {
				seen = make(map[callerKey]*callerEntry, len(local)*2)
				for _, e := range local {
					seen[callerKey{caller: e.Caller, startLine: e.StartLine, endLine: e.EndLine}] = e
				}
			}
			return true
		})
		perFile[idx] = local
		return len(local), symScratch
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
