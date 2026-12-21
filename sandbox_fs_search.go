package main

import (
	"bytes"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/dop251/goja"
)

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
	if _, isDir := narrowWalkRoot(realRoot, clean, compiledGlobSet{}); isDir {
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
	matcher := newGrepMatcher(re)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 200, "maxHits", "max")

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

func fsGrepFn(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
	}
	rawPattern, re := parseRegexArg(vm, call.Arguments[0], sig)
	matcher := newGrepMatcher(re)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 8, "maxFns", "max")
	opts.maxCount = min(opts.maxCount, 30)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntries(opts.globPat, 2000, opts.ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	checkSwappedGrepArgs(vm, sb, opts, entries, rawPattern, "fs.grepFn", sig)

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
	}
	perFile := make([][]*grepFnEntry, len(entries))
	if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		var lines []string
		var cursor symbolCursor
		var local []*grepFnEntry
		var seen map[string]*grepFnEntry
		matcher.scanLines(data, func(lineNum int, _ []byte) bool {
			if lines == nil {
				text := string(data)
				lines = strings.Split(text, "\n")
				cursor = newSymbolCursor(extractSymbolsWithText(rel, text, lines))
				local = make([]*grepFnEntry, 0, 4)
				seen = make(map[string]*grepFnEntry)
			}
			fn := cursor.atMeta(rel, lines, lineNum, opts.maxLines)
			key := fmt.Sprintf("%s:%d:%d", rel, fn.StartLine, fn.EndLine)
			if existing, ok := seen[key]; ok {
				existing.HitLines = append(existing.HitLines, lineNum)
				return true
			}
			if len(local) >= opts.maxCount+1 {
				return false
			}
			entry := &grepFnEntry{
				Found:     fn.Found,
				File:      fn.File,
				Symbol:    fn.Symbol,
				Receiver:  fn.Receiver,
				Signature: fn.Signature,
				StartLine: fn.StartLine,
				EndLine:   fn.EndLine,
				HitLines:  []int{lineNum},
				Truncated: fn.Truncated,
				Text:      formatFnResultText(lines, fn.StartLine, fn.EndLine),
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
	return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
}

func fsFindSymbol(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.findSymbol(name, globOrOpts?, opts?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a symbol name as argument 1"))
	}
	query := strings.TrimSpace(call.Arguments[0].String())
	if query == "" {
		panic(vm.NewTypeError(sig + ": symbol name cannot be empty"))
	}
	baseName := extractBaseSymbolName(query)
	baseBytes := []byte(baseName)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 20, "maxResults", "max")
	opts.maxCount = min(opts.maxCount, 100)

	opts.globPat = sb.expandSearchDirGlob(opts.globPat)
	entries, _, err := sb.walkEntriesFiltered(opts.globPat, 2000, opts.ignore, supportsSymbolExtraction)
	if err != nil {
		panic(vm.NewGoError(err))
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
	perFile := make([][]symHit, len(entries))
	if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		if !bytes.Contains(data, baseBytes) {
			return 0
		}
		if strings.EqualFold(filepath.Ext(rel), ".go") && !mayDeclareGoSymbol(data, baseBytes) {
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
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a symbol name as argument 1"))
	}
	rawSym := strings.TrimSpace(call.Arguments[0].String())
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

	type callerEntry struct {
		File      string   `json:"file"`
		Caller    string   `json:"caller"`
		Receiver  string   `json:"receiver,omitempty"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
		Text      string   `json:"text,omitempty"`
	}
	perFile := make([][]*callerEntry, len(entries))
	if _, err := sb.scanEntriesParallel(entries, opts.maxCount, func(idx int, rel string, data []byte) int {
		var lines []string
		var cursor symbolCursor
		var defLines map[int]bool
		var local []*callerEntry
		var seen map[string]*callerEntry

		matcher.scanLines(data, func(lineNum int, _ []byte) bool {
			if lines == nil {
				text := string(data)
				lines = strings.Split(text, "\n")
				syms := extractSymbolsWithText(rel, text, lines)
				cursor = newSymbolCursor(syms)
				defLines = make(map[int]bool)
				for _, s := range syms {
					if s.Name == baseName {
						defLines[s.Line] = true
					}
				}
				local = make([]*callerEntry, 0, 4)
				seen = make(map[string]*callerEntry)
			}
			if defLines[lineNum] {
				return true
			}
			fn := cursor.atMeta(rel, lines, lineNum, opts.maxLines)
			callerName := fn.Symbol
			if !fn.Found || callerName == "" {
				callerName = "<top-level>"
			}
			key := fmt.Sprintf("%s:%s:%d:%d", rel, callerName, fn.StartLine, fn.EndLine)
			if existing, ok := seen[key]; ok {
				existing.HitLines = append(existing.HitLines, lineNum)
				if len(existing.Snippets) < 3 {
					existing.Snippets = append(existing.Snippets, formatCallerSnippet(lines[lineNum-1]))
				}
				return true
			}
			if len(local) >= opts.maxCount+1 {
				return false
			}
			entry := &callerEntry{
				File:      rel,
				Caller:    callerName,
				Receiver:  fn.Receiver,
				StartLine: fn.StartLine,
				EndLine:   fn.EndLine,
				HitLines:  []int{lineNum},
				Snippets:  []string{formatCallerSnippet(lines[lineNum-1])},
			}
			if opts.includeText {
				entry.Text = formatFnResultText(lines, fn.StartLine, fn.EndLine)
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
	return toJSArrayWithProps(vm, results, map[string]any{"truncated": truncated})
}
