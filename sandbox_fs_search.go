package main

import (
	"bytes"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/dop251/goja"
)

const lazySeenMapThreshold = 8

var (
	callerLocalPool  sync.Pool // *[]callerEntry
	callerSymIdxPool sync.Pool // *[]int
)

func getCallerLocalBuf(minCap int) *[]callerEntry {
	if p, ok := callerLocalPool.Get().(*[]callerEntry); ok && p != nil {
		*p = (*p)[:0]
		return p
	}
	buf := make([]callerEntry, 0, minCap)
	return &buf
}

func putCallerLocalBuf(p *[]callerEntry) {
	if p == nil || cap(*p) == 0 || cap(*p) > 128 {
		return
	}
	clear(*p)
	*p = (*p)[:0]
	callerLocalPool.Put(p)
}

func getCallerSymIdxBuf(n int) *[]int {
	if p, ok := callerSymIdxPool.Get().(*[]int); ok && p != nil {
		if cap(*p) >= n {
			*p = (*p)[:n]
			clear(*p)
			return p
		}
	}
	buf := make([]int, n)
	return &buf
}

func putCallerSymIdxBuf(p *[]int) {
	if p == nil || cap(*p) == 0 || cap(*p) > 4096 {
		return
	}
	*p = (*p)[:0]
	callerSymIdxPool.Put(p)
}

type callerEntry struct {
	File        string   `json:"file"`
	Caller      string   `json:"caller"`
	Receiver    string   `json:"receiver,omitempty"`
	StartLine   int      `json:"startLine"`
	EndLine     int      `json:"endLine"`
	HitLines    []int    `json:"hitLines"`
	Snippets    []string `json:"snippets"`
	Text        string   `json:"text,omitempty"`
	fileIdx     int
	hitLinesBuf [4]int
	snippetsBuf [3]string
	hitCount    uint8
	snipCount   uint8
}

// ToJSON is invoked only by Goja's JSON.stringify (via TagFieldNameMapper
// mapping ToJSON -> toJSON) so empty receiver/text fields are omitted in JS
// JSON output while Go encoding/json marshals the struct directly using tags
// without json.Marshaler/appendCompact overhead.
func (e callerEntry) ToJSON() map[string]any {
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

type grepHit struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

func fsGrep(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grep(regex, globOrOpts?, optsOrMaxHits?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
	}
	rawPattern, isRegExp, re, regexErr, opts := parseSearchRegexAndOptsDeferred(vm, sb.ctx, call.Arguments, sig, "", 200, grepOptSpec)
	if regexErr != nil {
		if !isRegExp && opts.hasGlobArg {
			opts.globPat = sb.expandSearchDirGlob(opts.globPat)
			if entries, _, err := sb.walkEntries(opts.globPat, 1, opts.ignore); err == nil {
				checkSwappedGrepArgsWithKind(vm, sb, opts, entries, rawPattern, true, "fs.grep", sig)
			}
		}
		panic(vm.NewGoError(regexErr))
	}
	matcher := newGrepMatcher(re)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgsWithKind(vm, sb, opts, entries, rawPattern, !isRegExp, "fs.grep", sig)
	perFile := make([][]grepHit, len(entries))
	skippedLarge, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		var local []grepHit
		matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			trimmed := strings.TrimSpace(string(lineBytes))
			if len(trimmed) > 200 {
				trimmed = trimmed[:200] + "..."
			}
			local = append(local, grepHit{File: rel, Line: lineNum, Text: trimmed})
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
	rawPattern, isRegExp, re, regexErr, opts := parseSearchRegexAndOptsDeferred(vm, sb.ctx, call.Arguments, sig, "", 8, grepFnOptSpec)
	if regexErr != nil {
		if !isRegExp && opts.hasGlobArg {
			opts.globPat = sb.expandSearchDirGlob(opts.globPat)
			if entries, _, err := sb.walkEntries(opts.globPat, 1, opts.ignore); err == nil {
				checkSwappedGrepArgsWithKind(vm, sb, opts, entries, rawPattern, true, "fs.grepFn", sig)
			}
		}
		panic(vm.NewGoError(regexErr))
	}
	opts.maxCount = min(opts.maxCount, 30)
	matcher := newGrepMatcher(re)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgsWithKind(vm, sb, opts, entries, rawPattern, !isRegExp, "fs.grepFn", sig)

	type grepFnKey struct {
		startLine int
		endLine   int
	}
	perFile := make([][]*grepFnEntry, len(entries))
	if _, err := sb.scanEntriesParallelWithSymbols(entries, opts.maxCount, func(idx int, rel string, data []byte, symScratch []symbolInfo) (int, []symbolInfo) {
		var lineCount int
		var initialized bool
		var cursor symbolCursor
		var local []*grepFnEntry
		var seen map[grepFnKey]*grepFnEntry
		matcher.scanLines(data, func(lineNum int, _ []byte) bool {
			if !initialized {
				initialized = true
				syms := extractSymbolsFromBytesInto(rel, data, symScratch)
				symScratch = syms
				lineCount = bytes.Count(data, newlineByteSlice) + 1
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
			storedSymbol := strings.Clone(fn.Symbol)
			storedReceiver := strings.Clone(fn.Receiver)
			storedSignature := strings.Clone(fn.Signature)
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
	anchor := selectExactAnchor(baseBytes)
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
		firstHit := indexExactAnchored(data, baseBytes, anchor)
		if firstHit < 0 {
			return 0, symScratch
		}
		ext := strings.ToLower(filepath.Ext(rel))
		if ext == ".go" {
			if !mayDeclareGoSymbolAnchored(data, baseBytes, anchor, firstHit) {
				return 0, symScratch
			}
		} else if !mayDeclareNonGoSymbolAnchored(ext, data, baseBytes, anchor, firstHit) {
			return 0, symScratch
		}
		syms := extractSymbolsFromBytesInto(rel, data, symScratch)
		lineCount := 0
		var local []symHit
		for _, sym := range syms {
			if !matchesSymbolQuery(sym, query) {
				continue
			}
			h := symHit{
				File:      rel,
				Name:      strings.Clone(sym.Name),
				Kind:      sym.Kind,
				Receiver:  strings.Clone(sym.Receiver),
				Signature: strings.Clone(sym.Signature),
				Line:      sym.Line,
				EndLine:   sym.EndLine,
			}
			if opts.includeText {
				if lineCount == 0 {
					lineCount = bytes.Count(data, newlineByteSlice) + 1
				}
				fn := buildFnResultMeta(rel, h.Name, lineCount, sym.Line-1, sym.EndLine-1, opts.maxLines, nil)
				h.Text = formatFnResultTextBytes(data, fn.StartLine, fn.EndLine)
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

	perFile := make([][]callerEntry, len(entries))
	perFilePool := make([]*[]callerEntry, len(entries))
	if _, err := sb.scanEntriesParallelWithSymbols(entries, opts.maxCount, func(idx int, rel string, data []byte, symScratch []symbolInfo) (int, []symbolInfo) {
		var lineCount int
		var initialized bool
		var cursor symbolCursor
		var defIdx int
		var localPtr *[]callerEntry
		var local []callerEntry
		var symToLocalPtr *[]int
		var symToLocal []int
		lastSymIdx := -1
		lastSymLocalIdx := -1
		lastTopIdx := -1

		matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			if !initialized {
				initialized = true
				syms := extractSymbolsFromBytesInto(rel, data, symScratch)
				symScratch = syms
				lineCount = bytes.Count(data, newlineByteSlice) + 1
				cursor = newSymbolCursor(syms)
				localPtr = getCallerLocalBuf(min(8, opts.maxCount+1))
				local = *localPtr
			}
			for defIdx < len(cursor.syms) && cursor.syms[defIdx].Line < lineNum {
				defIdx++
			}
			for i := defIdx; i < len(cursor.syms) && cursor.syms[i].Line == lineNum; i++ {
				if cursor.syms[i].Name == baseName {
					return true
				}
			}
			var fn readFnResult
			var bestIdx int
			if opts.includeText {
				fn, bestIdx = cursor.atMetaLineCountWithIdx(rel, lineCount, lineNum, opts.maxLines)
			} else {
				fn, bestIdx = cursor.atExactMetaLineCountWithIdx(rel, lineCount, lineNum)
			}
			var existing *callerEntry
			if bestIdx >= 0 {
				if symToLocal != nil {
					if slot := symToLocal[bestIdx]; slot > 0 {
						existing = &local[slot-1]
					}
				} else if bestIdx == lastSymIdx {
					existing = &local[lastSymLocalIdx]
				}
			} else if lastTopIdx >= 0 {
				cand := &local[lastTopIdx]
				if cand.StartLine == fn.StartLine && cand.EndLine == fn.EndLine {
					existing = cand
				}
			}
			if existing != nil {
				if existing.HitLines != nil {
					existing.HitLines = append(existing.HitLines, lineNum)
				} else if int(existing.hitCount) < len(existing.hitLinesBuf) {
					existing.hitLinesBuf[existing.hitCount] = lineNum
					existing.hitCount++
				} else {
					spilled := make([]int, len(existing.hitLinesBuf)+1, len(existing.hitLinesBuf)*2)
					copy(spilled, existing.hitLinesBuf[:])
					spilled[len(existing.hitLinesBuf)] = lineNum
					existing.HitLines = spilled
				}
				if int(existing.snipCount) < len(existing.snippetsBuf) {
					existing.snippetsBuf[existing.snipCount] = formatCallerSnippetBytes(lineBytes)
					existing.snipCount++
				}
				return true
			}
			if len(local) >= opts.maxCount+1 {
				return false
			}
			callerName := fn.Symbol
			if !fn.Found || callerName == "" {
				callerName = "<top-level>"
			}
			storedCaller := callerName
			if callerName != "<top-level>" {
				storedCaller = strings.Clone(callerName)
			}
			storedReceiver := strings.Clone(fn.Receiver)
			snippet := formatCallerSnippetBytes(lineBytes)
			localIdx := len(local)
			if localIdx == cap(local) {
				nextCap := max(cap(local)*2, 8)
				if limit := opts.maxCount + 1; nextCap > limit {
					nextCap = limit
				}
				grown := make([]callerEntry, localIdx, nextCap)
				copy(grown, local)
				clear(local)
				*localPtr = grown
				local = grown
			}
			local = append(local, callerEntry{
				File:        rel,
				Caller:      storedCaller,
				Receiver:    storedReceiver,
				StartLine:   fn.StartLine,
				EndLine:     fn.EndLine,
				fileIdx:     idx,
				hitLinesBuf: [4]int{lineNum},
				snippetsBuf: [3]string{snippet},
				hitCount:    1,
				snipCount:   1,
			})
			if bestIdx >= 0 {
				if symToLocal != nil {
					symToLocal[bestIdx] = localIdx + 1
				} else if lastSymIdx < 0 {
					lastSymIdx = bestIdx
					lastSymLocalIdx = localIdx
				} else {
					symToLocalPtr = getCallerSymIdxBuf(len(cursor.syms))
					symToLocal = *symToLocalPtr
					symToLocal[lastSymIdx] = lastSymLocalIdx + 1
					symToLocal[bestIdx] = localIdx + 1
				}
			} else {
				lastTopIdx = localIdx
			}
			return true
		})
		if symToLocalPtr != nil {
			putCallerSymIdxBuf(symToLocalPtr)
		}
		if localPtr != nil {
			*localPtr = local
			perFilePool[idx] = localPtr
		}
		perFile[idx] = local
		return len(local), symScratch
	}); err != nil {
		panic(vm.NewGoError(err))
	}

	results, truncated := flattenSearchResults(perFile, opts.maxCount)
	for i := range perFilePool {
		if perFilePool[i] != nil {
			putCallerLocalBuf(perFilePool[i])
			perFilePool[i] = nil
		}
	}
	for i := range results {
		e := &results[i]
		if e.HitLines == nil && e.hitCount > 0 {
			e.HitLines = e.hitLinesBuf[:e.hitCount:e.hitCount]
		}
		if e.Snippets == nil && e.snipCount > 0 {
			e.Snippets = e.snippetsBuf[:e.snipCount:e.snipCount]
		}
	}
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
