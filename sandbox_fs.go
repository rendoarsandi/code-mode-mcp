package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

func buildFSAPI(vm *goja.Runtime, getSB func() *sandbox, readOnly bool) map[string]any {
	fsObj := map[string]any{
		"glob": func(call goja.FunctionCall) goja.Value {
			return fsGlob(vm, getSB(), call)
		},
		"stat": func(call goja.FunctionCall) goja.Value {
			return fsStat(vm, getSB(), call)
		},
		"read": func(call goja.FunctionCall) goja.Value {
			return readFileRange(vm, getSB(), call, "fs.read(path, startLine?, endLine?)", false)
		},
		"readLines": func(call goja.FunctionCall) goja.Value {
			return readFileRange(vm, getSB(), call, "fs.readLines(path, startLine?, endLine?)", true)
		},
		"json": func(call goja.FunctionCall) goja.Value {
			return fsJSON(vm, getSB(), call)
		},
		"readSmart": func(call goja.FunctionCall) goja.Value {
			return fsReadSmart(vm, getSB(), call)
		},
		"symbols": func(call goja.FunctionCall) goja.Value {
			return fsSymbols(vm, getSB(), call)
		},
		"readFn": func(call goja.FunctionCall) goja.Value {
			return fsReadFn(vm, getSB(), call)
		},
		"readFnAt": func(call goja.FunctionCall) goja.Value {
			return fsReadFnAt(vm, getSB(), call)
		},
		"readMany": func(call goja.FunctionCall) goja.Value {
			return fsReadMany(vm, getSB(), call)
		},
		"grep": func(call goja.FunctionCall) goja.Value {
			return fsGrep(vm, getSB(), call)
		},
		"grepMany": func(call goja.FunctionCall) goja.Value {
			return fsGrepMany(vm, getSB(), call)
		},
		"grepFn": func(call goja.FunctionCall) goja.Value {
			return fsGrepFn(vm, getSB(), call)
		},
		"findSymbol": func(call goja.FunctionCall) goja.Value {
			return fsFindSymbol(vm, getSB(), call)
		},
		"callers": func(call goja.FunctionCall) goja.Value {
			return fsCallers(vm, getSB(), call)
		},
		"edit": func(call goja.FunctionCall) goja.Value {
			return fsEdit(vm, getSB(), call)
		},
		"editLines": func(call goja.FunctionCall) goja.Value {
			return fsEditLines(vm, getSB(), call)
		},
		"write": func(call goja.FunctionCall) goja.Value {
			return fsWrite(vm, getSB(), call)
		},
		"commit": func(call goja.FunctionCall) goja.Value {
			return fsCommit(vm, getSB(), call)
		},
		"revert": func(call goja.FunctionCall) goja.Value {
			return fsRevert(vm, getSB(), call)
		},
	}
	if readOnly {
		delete(fsObj, "edit")
		delete(fsObj, "editLines")
		delete(fsObj, "write")
		delete(fsObj, "commit")
		delete(fsObj, "revert")
	}
	return fsObj
}

func fsGlob(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	pat := "**/*"
	if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
		pat = call.Arguments[0].String()
	}
	maxFiles := 2000
	var ignore []string
	if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
		arg1 := call.Arguments[1]
		if obj, ok := arg1.(*goja.Object); ok {
			o := jsOpts{obj}
			if n, ok := o.optPosInt("maxFiles"); ok {
				maxFiles = n
			}
			ignore, _ = o.optStringSlice(vm, sb.ctx, "ignore", "fs.glob")
		} else if n := int(arg1.ToInteger()); n > 0 {
			maxFiles = n
		}
	}
	files, truncated, err := sb.walkFiles(pat, maxFiles, ignore)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return toJSArrayWithProps(vm, files, map[string]any{"truncated": truncated})
}

func fsStat(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError("fs.stat(path) requires path"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if stagedData, ok := sb.staged[abs]; ok {
		return vm.ToValue(map[string]any{
			"exists": true,
			"path":   rel,
			"isDir":  false,
			"size":   int64(len(stagedData)),
			"lines":  bytes.Count(stagedData, []byte("\n")) + 1,
		})
	}
	info, err := os.Stat(abs)
	if err != nil {
		return vm.ToValue(map[string]any{"exists": false, "path": rel})
	}
	res := map[string]any{
		"exists": true,
		"path":   rel,
		"isDir":  info.IsDir(),
		"size":   info.Size(),
	}
	if info.Mode().IsRegular() && info.Size() <= maxStatLineCountBytes && info.Size() <= sb.ledger.remainingStatScanBytes() {
		if lines, ok := sb.countFileLinesForStat(abs, maxStatLineCountBytes); ok {
			res["lines"] = lines
		}
	}
	return vm.ToValue(res)
}

func fsJSON(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 1 || call.Arguments[0] == nil || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
		panic(vm.NewTypeError("fs.json(path) requires path"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		panic(vm.NewGoError(fmt.Errorf("fs.json: invalid JSON in %s: %w", rel, err)))
	}
	if parsed == nil {
		return goja.Null()
	}
	return vm.ToValue(parsed)
}

func fsSymbols(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError("fs.symbols(path) requires path"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	syms := extractSymbols(rel, string(data))
	out := make([]map[string]any, len(syms))
	for i, sym := range syms {
		entry := map[string]any{
			"name":    sym.Name,
			"kind":    sym.Kind,
			"line":    sym.Line,
			"endLine": sym.EndLine,
		}
		if sym.Receiver != "" {
			entry["receiver"] = sym.Receiver
		}
		if sym.Signature != "" {
			entry["signature"] = sym.Signature
		}
		out[i] = entry
	}
	return vm.ToValue(out)
}

func fsReadFnAt(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError("fs.readFnAt(path, line, maxLines?) requires path and 1-based line number"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	lineNum := int(call.Arguments[1].ToInteger())
	if lineNum < 1 {
		panic(vm.NewTypeError("fs.readFnAt line must be a positive 1-based line number"))
	}
	maxLines := 200
	if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) {
		if n := int(call.Arguments[2].ToInteger()); n > 0 {
			maxLines = n
		}
	}
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return vm.ToValue(extractFunctionAt(rel, string(data), lineNum, maxLines))
}

func fsWrite(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.write is disabled in read-only mode (code_read)")))
	}
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError("fs.write(path, content) requires 2 arguments"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}
	content := call.Arguments[1].String()
	if err := sb.stageWriteResolved(abs, rel, []byte(content), nil, false); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.write(%q)", rel))
	return vm.ToValue(map[string]any{"written": !sb.dryRun, "dryRun": sb.dryRun, "file": rel, "bytes": len(content)})
}

func fsCommit(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.commit is disabled in read-only mode (code_read)")))
	}
	count := len(sb.stagedOrder)
	if err := sb.commitStaged(); err != nil {
		panic(vm.NewGoError(err))
	}
	if count > 0 {
		sb.ledger.recordStep(fmt.Sprintf("fs.commit(%d)", count))
	}
	return vm.ToValue(map[string]any{"committed": count, "dryRun": sb.dryRun})
}

func fsRevert(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.revert is disabled in read-only mode (code_read)")))
	}
	count, err := sb.revertAll()
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if count > 0 {
		sb.ledger.recordStep(fmt.Sprintf("fs.revert(%d)", count))
	}
	return vm.ToValue(map[string]any{"reverted": count, "dryRun": sb.dryRun})
}

func fsReadSmart(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.readSmart(pathOrPaths, opts?)"
	if len(call.Arguments) < 1 || call.Arguments[0] == nil || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
		panic(vm.NewTypeError(sig + " requires path or string[]"))
	}
	var paths []string
	isArray := false
	arg0 := call.Arguments[0]
	if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() == "Array" {
		isArray = true
		paths = extractJSStringArray(vm, sb.ctx, obj, sig, jsArrayTrimSkipBlank)
		if len(paths) == 0 {
			return vm.ToValue("")
		}
	} else {
		p := strings.TrimSpace(arg0.String())
		if p == "" {
			panic(vm.NewTypeError(sig + " path cannot be empty"))
		}
		paths = []string{p}
	}

	defaultBytes := 8200
	if sb.out != nil && sb.out.limit > 0 {
		upper := sb.out.limit - 200
		if upper < 1000 {
			upper = sb.out.limit
		}
		avail := min(max(sb.out.limit-sb.out.TotalBytes()-400, 1000), upper)
		defaultBytes = avail
	}
	opts := readSmartOptions{
		MaxLines:  250,
		MaxBytes:  defaultBytes,
		HeadLines: 30,
		TailLines: 15,
		Symbols:   true,
		Optional:  isArray,
	}
	if len(call.Arguments) >= 2 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
		if optObj := call.Arguments[1].ToObject(vm); optObj != nil {
			o := jsOpts{optObj}
			if n, ok := o.optPosInt("maxLines"); ok {
				opts.MaxLines = n
			}
			if n, ok := o.optPosInt("maxBytes"); ok {
				opts.MaxBytes = n
			}
			if n, ok := o.optPosInt("headLines"); ok {
				opts.HeadLines = n
			}
			if n, ok := o.optPosInt("tailLines"); ok {
				opts.TailLines = n
			}
			if b, ok := o.optBool("symbols"); ok {
				opts.Symbols = b
			}
			if b, ok := o.optBool("optional"); ok {
				opts.Optional = b
			}
		}
	}

	out, err := sb.readSmartFiles(paths, opts)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return vm.ToValue(out)
}

func fsReadFn(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError("fs.readFn(path, symbolOrArray, maxLines?) requires path and symbol(s)"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	maxLines := 200
	if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) && !goja.IsNull(call.Arguments[2]) {
		if n := int(call.Arguments[2].ToInteger()); n > 0 {
			maxLines = n
		}
	}
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	arg1 := call.Arguments[1]
	if arg1 != nil && !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
		if obj, ok := arg1.(*goja.Object); ok && obj.ClassName() == "Array" {
			names := extractJSStringArray(vm, sb.ctx, obj, "fs.readFn", jsArrayKeepEmpty)
			return toJSArrayWithProps(vm, extractFunctionsBatch(rel, string(data), names, maxLines), nil)
		}
	}
	symbol := strings.TrimSpace(arg1.String())
	if symbol == "" {
		panic(vm.NewTypeError("fs.readFn symbol cannot be empty"))
	}
	return vm.ToValue(extractFunction(rel, string(data), symbol, maxLines))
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

type fsEditOpts struct {
	optional        bool
	soft            bool
	replaceAll      bool
	wholeWord       bool
	expectCount     int
	maxReplacements int
}

type fsEditSpec struct {
	target      string
	replacement string
	opts        fsEditOpts
}

func parseFSEditOpts(vm *goja.Runtime, v goja.Value, def fsEditOpts) fsEditOpts {
	out := def
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return out
	}
	obj := v.ToObject(vm)
	if obj == nil {
		return out
	}
	o := jsOpts{obj}
	if b, ok := o.optBoolDefined("optional"); ok {
		out.optional = b
	}
	if b, ok := o.optBoolDefined("soft"); ok {
		out.soft = b
	}
	if b, ok := o.optBoolDefined("replaceAll"); ok {
		out.replaceAll = b
	}
	if b, ok := o.optBoolDefined("wholeWord"); ok {
		out.wholeWord = b
	}
	if n, ok := o.optPosInt("expectCount"); ok {
		out.expectCount = n
	}
	if n, ok := o.optPosInt("maxReplacements"); ok {
		out.maxReplacements = n
	}
	return out
}

func parseFSEditSpecs(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) ([]fsEditSpec, bool) {
	arg1 := call.Arguments[1]
	if arg1 != nil && !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
		if obj, ok := arg1.(*goja.Object); ok && obj.ClassName() == "Array" {
			var topOpts goja.Value
			if len(call.Arguments) >= 3 {
				topOpts = call.Arguments[2]
			}
			return parseFSMultiEditSpecs(vm, sb, obj, topOpts), true
		}
	}

	if len(call.Arguments) < 3 {
		panic(vm.NewTypeError("fs.edit(path, target, replacement, opts?) requires at least 3 arguments"))
	}
	if call.Arguments[1] == nil || goja.IsUndefined(call.Arguments[1]) || goja.IsNull(call.Arguments[1]) ||
		call.Arguments[2] == nil || goja.IsUndefined(call.Arguments[2]) || goja.IsNull(call.Arguments[2]) {
		panic(vm.NewTypeError("fs.edit(path, target, replacement, opts?) requires target and replacement"))
	}
	target := call.Arguments[1].String()
	replacement := call.Arguments[2].String()
	if target == "" {
		panic(vm.NewTypeError("fs.edit target cannot be empty"))
	}
	var optsVal goja.Value
	if len(call.Arguments) >= 4 {
		optsVal = call.Arguments[3]
	}
	return []fsEditSpec{{target: target, replacement: replacement, opts: parseFSEditOpts(vm, optsVal, fsEditOpts{})}}, false
}

func parseFSMultiEditSpecs(vm *goja.Runtime, sb *sandbox, obj *goja.Object, topOpts goja.Value) []fsEditSpec {
	def := parseFSEditOpts(vm, topOpts, fsEditOpts{})
	n := jsArrayLength(vm, obj, maxJSArrayLen, "fs.edit")
	if n == 0 {
		panic(vm.NewTypeError("fs.edit multi-edit array cannot be empty"))
	}
	specs := make([]fsEditSpec, 0, boundedSliceCap(n))
	for i := range n {
		checkJSLoopCtx(vm, sb.ctx, i)
		itemVal := obj.Get(strconv.Itoa(i))
		if itemVal == nil || goja.IsUndefined(itemVal) || goja.IsNull(itemVal) {
			panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] must be an object", i)))
		}
		itemObj := itemVal.ToObject(vm)
		missing := func(v goja.Value) bool { return v == nil || goja.IsUndefined(v) || goja.IsNull(v) }
		tVal := itemObj.Get("target")
		if missing(tVal) {
			tVal = itemObj.Get("old")
		}
		if missing(tVal) {
			tVal = itemObj.Get("find")
		}
		rVal := itemObj.Get("replacement")
		if missing(rVal) {
			rVal = itemObj.Get("new")
		}
		if missing(rVal) {
			rVal = itemObj.Get("replace")
		}
		if missing(tVal) || missing(rVal) {
			panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] requires target and replacement", i)))
		}
		target := tVal.String()
		if target == "" {
			panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] target cannot be empty", i)))
		}
		specs = append(specs, fsEditSpec{
			target:      target,
			replacement: rVal.String(),
			opts:        parseFSEditOpts(vm, itemVal, def),
		})
	}
	return specs
}

func previewFSEditTarget(s string) string {
	clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\\n"))
	r := []rune(clean)
	if len(r) > 40 {
		return string(r[:40]) + "..."
	}
	return clean
}

func fsEditErrorPrefix(isMulti bool, idx int) string {
	if isMulti {
		return fmt.Sprintf("fs.edit: edit[%d] ", idx)
	}
	return "fs.edit: "
}

func failFSEdit(vm *goja.Runtime, sb *sandbox, rel string, isMulti, soft bool, occ int, msg string) goja.Value {
	if soft {
		out := map[string]any{
			"ok":          false,
			"changed":     false,
			"occurrences": occ,
			"file":        rel,
			"dryRun":      sb.dryRun,
			"error":       msg,
		}
		if isMulti {
			out["editsApplied"] = 0
		}
		return vm.ToValue(out)
	}
	panic(vm.NewGoError(errors.New(msg)))
}

type fsEditFailure struct {
	soft bool
	occ  int
	msg  string
}

func matchLineNumbersHint(data []byte, spans [][2]int) string {
	if len(spans) == 0 {
		return ""
	}
	const maxShown = 12
	limit := min(len(spans), maxShown)
	lines := make([]string, 0, limit+1)
	lineNo := 1
	pos := 0
	for i := range limit {
		off := min(spans[i][0], len(data))
		if off > pos {
			lineNo += bytes.Count(data[pos:off], []byte{'\n'})
			pos = off
		}
		lines = append(lines, strconv.Itoa(lineNo))
	}
	suffix := ""
	if len(spans) > maxShown {
		suffix = fmt.Sprintf(", +%d more", len(spans)-maxShown)
	}
	return " at lines " + strings.Join(lines, ", ") + suffix
}

func applyFSEditSpec(curBytes []byte, rel string, idx int, sp fsEditSpec, isMulti bool) ([]byte, int, bool, *fsEditFailure) {
	spans := findLiteralMatchesBytes(curBytes, []byte(sp.target), sp.opts.wholeWord)
	count := len(spans)
	prev := previewFSEditTarget(sp.target)
	if sp.opts.expectCount > 0 && count != sp.opts.expectCount {
		hint := ""
		if count == 0 {
			hint = findClosestLineHint(string(curBytes), sp.target)
		} else if count > 1 {
			hint = matchLineNumbersHint(curBytes, spans)
		}
		return curBytes, 0, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  count,
			msg:  fmt.Sprintf("%starget %q expected %d occurrences in %s, found %d%s", fsEditErrorPrefix(isMulti, idx), prev, sp.opts.expectCount, rel, count, hint),
		}
	}
	if count == 0 {
		if sp.opts.optional {
			return curBytes, 0, false, nil
		}
		hint := findClosestLineHint(string(curBytes), sp.target)
		return curBytes, 0, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  0,
			msg:  fmt.Sprintf("%starget %q not found in %s%s (pass { optional: true } to ignore)", fsEditErrorPrefix(isMulti, idx), prev, rel, hint),
		}
	}
	if sp.opts.maxReplacements > 0 && count > sp.opts.maxReplacements {
		return curBytes, 0, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  count,
			msg:  fmt.Sprintf("%starget %q matched %d times in %s%s, exceeds maxReplacements=%d", fsEditErrorPrefix(isMulti, idx), prev, count, rel, matchLineNumbersHint(curBytes, spans), sp.opts.maxReplacements),
		}
	}
	if count > 1 && !sp.opts.replaceAll && sp.opts.expectCount == 0 {
		return curBytes, 0, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  count,
			msg:  fmt.Sprintf("%starget %q matched %d times in %s%s (pass { replaceAll: true }, add surrounding context, or use fs.editLines)", fsEditErrorPrefix(isMulti, idx), prev, count, rel, matchLineNumbersHint(curBytes, spans)),
		}
	}
	if sp.opts.replaceAll || sp.opts.expectCount > 0 {
		return applySpanReplacementsBytes(curBytes, spans, []byte(sp.replacement)), count, true, nil
	}
	return applySpanReplacementsBytes(curBytes, spans[:1], []byte(sp.replacement)), 1, true, nil
}

func fsEdit(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.edit is disabled in read-only mode (code_read)")))
	}
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError("fs.edit(path, target, replacement, opts?) or fs.edit(path, [{target, replacement}], opts?)"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}

	specs, isMulti := parseFSEditSpecs(vm, sb, call)

	_, wasStaged := sb.staged[abs]
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	curBytes := data
	totalOcc := 0
	editsApplied := 0

	for idx, sp := range specs {
		var occ int
		var applied bool
		var fail *fsEditFailure
		curBytes, occ, applied, fail = applyFSEditSpec(curBytes, rel, idx, sp, isMulti)
		if fail != nil {
			return failFSEdit(vm, sb, rel, isMulti, fail.soft, fail.occ, fail.msg)
		}
		if applied {
			totalOcc += occ
			editsApplied++
		}
	}

	if editsApplied == 0 || bytes.Equal(curBytes, data) {
		out := map[string]any{"ok": true, "changed": false, "occurrences": 0, "file": rel, "dryRun": sb.dryRun}
		if isMulti {
			out["editsApplied"] = 0
		}
		return vm.ToValue(out)
	}

	if err := sb.stageWriteResolved(abs, rel, curBytes, data, !wasStaged); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.edit(%q)", rel))
	return vm.NewDynamicObject(&lazyEditResult{
		vm:           vm,
		sb:           sb,
		abs:          abs,
		rel:          rel,
		oldBytes:     data,
		newBytes:     curBytes,
		occurrences:  totalOcc,
		editsApplied: editsApplied,
		isMulti:      isMulti,
		dryRun:       sb.dryRun,
		hasDiff:      sb.diffMode != "none",
	})
}

func fsEditLines(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.editLines is disabled in read-only mode (code_read)")))
	}
	if len(call.Arguments) < 4 {
		panic(vm.NewTypeError("fs.editLines(path, startLine, endLine, replacement, opts?) requires 4 arguments"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}
	startLine := int(call.Arguments[1].ToInteger())
	endLine := int(call.Arguments[2].ToInteger())
	replacement := call.Arguments[3].String()

	expectStart := ""
	expectEnd := ""
	soft := false
	if len(call.Arguments) >= 5 && !goja.IsUndefined(call.Arguments[4]) && !goja.IsNull(call.Arguments[4]) {
		if obj := call.Arguments[4].ToObject(vm); obj != nil {
			o := jsOpts{obj}
			if s, ok := o.optString("expectStart"); ok {
				expectStart = s
			}
			if s, ok := o.optString("expectEnd"); ok {
				expectEnd = s
			}
			if b, ok := o.optBoolDefined("soft"); ok {
				soft = b
			}
		}
	}

	failEditLines := func(msg string) goja.Value {
		if soft {
			return vm.ToValue(map[string]any{
				"ok":      false,
				"changed": false,
				"file":    rel,
				"dryRun":  sb.dryRun,
				"error":   msg,
			})
		}
		panic(vm.NewGoError(errors.New(msg)))
	}

	_, wasStaged := sb.staged[abs]
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	startOff, startEnd, endOff, endEnd, ok := findLineRangeBounds(data, startLine, endLine)
	if !ok {
		totalLines := bytes.Count(data, []byte{'\n'}) + 1
		return failEditLines(fmt.Sprintf("fs.editLines: invalid line range %d..%d for %s (%d lines)", startLine, endLine, rel, totalLines))
	}
	if expectStart != "" && !bytes.Contains(data[startOff:startEnd], []byte(expectStart)) {
		return failEditLines(fmt.Sprintf("fs.editLines: line %d in %s does not contain expectStart %q (got %q)", startLine, rel, expectStart, string(bytes.TrimSpace(data[startOff:startEnd]))))
	}
	if expectEnd != "" && !bytes.Contains(data[endOff:endEnd], []byte(expectEnd)) {
		return failEditLines(fmt.Sprintf("fs.editLines: line %d in %s does not contain expectEnd %q (got %q)", endLine, rel, expectEnd, string(bytes.TrimSpace(data[endOff:endEnd]))))
	}

	spliceStart, spliceEnd := startOff, endEnd
	if replacement == "" {
		switch {
		case endEnd < len(data):
			spliceEnd = endEnd + 1
		case startOff > 0:
			spliceStart = startOff - 1
		default:
			spliceStart = 0
			spliceEnd = len(data)
		}
	}

	if len(replacement) == spliceEnd-spliceStart && string(data[spliceStart:spliceEnd]) == replacement {
		return vm.ToValue(map[string]any{"ok": true, "changed": false, "file": rel, "dryRun": sb.dryRun})
	}
	newBytes := make([]byte, spliceStart+len(replacement)+(len(data)-spliceEnd))
	n := copy(newBytes, data[:spliceStart])
	n += copy(newBytes[n:], replacement)
	copy(newBytes[n:], data[spliceEnd:])
	if err := sb.stageWriteResolved(abs, rel, newBytes, data, !wasStaged); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.editLines(%q)", rel))
	return vm.NewDynamicObject(&lazyEditResult{
		vm:        vm,
		sb:        sb,
		abs:       abs,
		rel:       rel,
		oldBytes:  data,
		newBytes:  newBytes,
		startLine: startLine,
		endLine:   endLine,
		isLines:   true,
		dryRun:    sb.dryRun,
		hasDiff:   sb.diffMode != "none",
	})
}

// findLineRangeBounds locates the byte offsets [startOff, startEnd) of 1-based startLine
// and [endOff, endEnd) of 1-based endLine in data, splitting only on '\n' to match
// strings.Split(string(data), "\n"). It stops scanning as soon as endLine ends.
func findLineRangeBounds(data []byte, startLine, endLine int) (startOff, startEnd, endOff, endEnd int, ok bool) {
	if startLine < 1 || endLine < startLine {
		return 0, 0, 0, 0, false
	}
	line := 1
	pos := 0
	for {
		idx := bytes.IndexByte(data[pos:], '\n')
		var lineEnd int
		if idx < 0 {
			lineEnd = len(data)
		} else {
			lineEnd = pos + idx
		}
		if line == startLine {
			startOff = pos
			startEnd = lineEnd
		}
		if line == endLine {
			return startOff, startEnd, pos, lineEnd, true
		}
		if idx < 0 {
			return 0, 0, 0, 0, false
		}
		pos = lineEnd + 1
		line++
	}
}
