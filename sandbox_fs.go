package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

func buildFSAPI(vm *goja.Runtime, getSB func() *sandbox, readOnly bool) map[string]any {
	fsObj := map[string]any{
		"glob": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			pat := "**/*"
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				pat = call.Arguments[0].String()
			}
			maxFiles := 2000
			var ignore []string
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				arg1 := call.Arguments[1]
				if obj, ok := arg1.(*goja.Object); ok {
					if mv := obj.Get("maxFiles"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
						if n := int(mv.ToInteger()); n > 0 {
							maxFiles = n
						}
					}
					ignore = extractStringSlice(vm, sb.ctx, obj.Get("ignore"), "fs.glob")
				} else if n := int(arg1.ToInteger()); n > 0 {
					maxFiles = n
				}
			}
			files, truncated, err := sb.walkFiles(pat, maxFiles, ignore)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return toJSArrayWithProps(vm, files, map[string]any{"truncated": truncated})
		},
		"stat": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		},
		"read": func(call goja.FunctionCall) goja.Value {
			return readFileRange(vm, getSB(), call, "fs.read(path, startLine?, endLine?)", false)
		},
		"readLines": func(call goja.FunctionCall) goja.Value {
			return readFileRange(vm, getSB(), call, "fs.readLines(path, startLine?, endLine?)", true)
		},
		"json": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		},
		"readSmart": func(call goja.FunctionCall) goja.Value {
			return fsReadSmart(vm, getSB(), call)
		},
		"symbols": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		},
		"readFn": func(call goja.FunctionCall) goja.Value {
			return fsReadFn(vm, getSB(), call)
		},
		"readFnAt": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		},
		"grep": func(call goja.FunctionCall) goja.Value {
			return fsGrep(vm, getSB(), call)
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
			sb := getSB()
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
		},
		"commit": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		},
		"revert": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		n := jsArrayLength(vm, obj, maxJSArrayLen, sig)
		paths = make([]string, 0, boundedSliceCap(n))
		for i := range n {
			checkJSLoopCtx(vm, sb.ctx, i)
			item := obj.Get(strconv.Itoa(i))
			if item != nil && !goja.IsUndefined(item) && !goja.IsNull(item) {
				if s := strings.TrimSpace(item.String()); s != "" {
					paths = append(paths, s)
				}
			}
		}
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
			if v := optObj.Get("maxLines"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				if n := int(v.ToInteger()); n > 0 {
					opts.MaxLines = n
				}
			}
			if v := optObj.Get("maxBytes"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				if n := int(v.ToInteger()); n > 0 {
					opts.MaxBytes = n
				}
			}
			if v := optObj.Get("headLines"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				if n := int(v.ToInteger()); n > 0 {
					opts.HeadLines = n
				}
			}
			if v := optObj.Get("tailLines"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				if n := int(v.ToInteger()); n > 0 {
					opts.TailLines = n
				}
			}
			if v := optObj.Get("symbols"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				opts.Symbols = v.ToBoolean()
			}
			if v := optObj.Get("optional"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				opts.Optional = v.ToBoolean()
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
			n := jsArrayLength(vm, obj, maxJSArrayLen, "fs.readFn")
			names := make([]string, 0, boundedSliceCap(n))
			for i := range n {
				checkJSLoopCtx(vm, sb.ctx, i)
				item := obj.Get(strconv.Itoa(i))
				if item != nil && !goja.IsUndefined(item) && !goja.IsNull(item) {
					names = append(names, item.String())
				} else {
					names = append(names, "")
				}
			}
			return toJSArrayWithProps(vm, extractFunctionsBatch(rel, string(data), names, maxLines), nil)
		}
	}
	symbol := strings.TrimSpace(arg1.String())
	if symbol == "" {
		panic(vm.NewTypeError("fs.readFn symbol cannot be empty"))
	}
	return vm.ToValue(extractFunction(rel, string(data), symbol, maxLines))
}

func fsGrep(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grep(regex, globOrOpts?, optsOrMaxHits?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires a string or RegExp as argument 1"))
	}
	rawPattern, re := parseRegexArg(vm, call.Arguments[0], sig)
	matcher := newGrepMatcher(re)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 200, "maxHits", "max")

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
	if opts.maxCount > 30 {
		opts.maxCount = 30
	}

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
	if opts.maxCount > 100 {
		opts.maxCount = 100
	}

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
	wordRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(baseName) + `\b`)
	matcher := newGrepMatcher(wordRe)
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 30, "maxCallers", "max")
	if opts.maxCount > 100 {
		opts.maxCount = 100
	}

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

		matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			trimmedBytes := bytes.TrimSpace(lineBytes)
			if len(trimmedBytes) == 0 ||
				trimmedBytes[0] == '#' ||
				trimmedBytes[0] == '*' ||
				(len(trimmedBytes) >= 2 && trimmedBytes[0] == '/' && (trimmedBytes[1] == '/' || trimmedBytes[1] == '*')) {
				return true
			}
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
	if ov := obj.Get("optional"); ov != nil && !goja.IsUndefined(ov) {
		out.optional = ov.ToBoolean()
	}
	if sv := obj.Get("soft"); sv != nil && !goja.IsUndefined(sv) {
		out.soft = sv.ToBoolean()
	}
	if rv := obj.Get("replaceAll"); rv != nil && !goja.IsUndefined(rv) {
		out.replaceAll = rv.ToBoolean()
	}
	if wv := obj.Get("wholeWord"); wv != nil && !goja.IsUndefined(wv) {
		out.wholeWord = wv.ToBoolean()
	}
	if ev := obj.Get("expectCount"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
		if n := int(ev.ToInteger()); n > 0 {
			out.expectCount = n
		}
	}
	if mv := obj.Get("maxReplacements"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
		if n := int(mv.ToInteger()); n > 0 {
			out.maxReplacements = n
		}
	}
	return out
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

	isMulti := false
	var specs []fsEditSpec

	arg1 := call.Arguments[1]
	if arg1 != nil && !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
		if obj, ok := arg1.(*goja.Object); ok && obj.ClassName() == "Array" {
			isMulti = true
			var topOpts goja.Value
			if len(call.Arguments) >= 3 {
				topOpts = call.Arguments[2]
			}
			def := parseFSEditOpts(vm, topOpts, fsEditOpts{})
			n := jsArrayLength(vm, obj, maxJSArrayLen, "fs.edit")
			if n == 0 {
				panic(vm.NewTypeError("fs.edit multi-edit array cannot be empty"))
			}
			specs = make([]fsEditSpec, 0, boundedSliceCap(n))
			for i := range n {
				checkJSLoopCtx(vm, sb.ctx, i)
				itemVal := obj.Get(strconv.Itoa(i))
				if itemVal == nil || goja.IsUndefined(itemVal) || goja.IsNull(itemVal) {
					panic(vm.NewTypeError(fmt.Sprintf("fs.edit edit[%d] must be an object", i)))
				}
				itemObj := itemVal.ToObject(vm)
				tVal := itemObj.Get("target")
				if tVal == nil || goja.IsUndefined(tVal) {
					tVal = itemObj.Get("old")
				}
				rVal := itemObj.Get("replacement")
				if rVal == nil || goja.IsUndefined(rVal) {
					rVal = itemObj.Get("new")
				}
				if tVal == nil || goja.IsUndefined(tVal) || rVal == nil || goja.IsUndefined(rVal) {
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
		}
	}

	if !isMulti {
		if len(call.Arguments) < 3 {
			panic(vm.NewTypeError("fs.edit(path, target, replacement, opts?) requires at least 3 arguments"))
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
		specs = []fsEditSpec{{target: target, replacement: replacement, opts: parseFSEditOpts(vm, optsVal, fsEditOpts{})}}
	}

	_, wasStaged := sb.staged[abs]
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	oldText := string(data)
	curText := oldText
	totalOcc := 0
	editsApplied := 0

	previewTarget := func(s string) string {
		clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\\n"))
		r := []rune(clean)
		if len(r) > 40 {
			return string(r[:40]) + "..."
		}
		return clean
	}

	errPrefix := func(idx int) string {
		if isMulti {
			return fmt.Sprintf("fs.edit: edit[%d] ", idx)
		}
		return "fs.edit: "
	}

	failEdit := func(soft bool, occ int, msg string) goja.Value {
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

	for idx, sp := range specs {
		spans := findLiteralMatches(curText, sp.target, sp.opts.wholeWord)
		count := len(spans)
		prev := previewTarget(sp.target)
		if sp.opts.expectCount > 0 && count != sp.opts.expectCount {
			hint := ""
			if count == 0 {
				hint = findClosestLineHint(curText, sp.target)
			}
			return failEdit(sp.opts.soft, count, fmt.Sprintf("%starget %q expected %d occurrences in %s, found %d%s", errPrefix(idx), prev, sp.opts.expectCount, rel, count, hint))
		}
		if count == 0 {
			if sp.opts.optional {
				continue
			}
			hint := findClosestLineHint(curText, sp.target)
			return failEdit(sp.opts.soft, 0, fmt.Sprintf("%starget %q not found in %s%s (pass { optional: true } to ignore)", errPrefix(idx), prev, rel, hint))
		}
		if sp.opts.maxReplacements > 0 && count > sp.opts.maxReplacements {
			return failEdit(sp.opts.soft, count, fmt.Sprintf("%starget %q matched %d times in %s, exceeds maxReplacements=%d", errPrefix(idx), prev, count, rel, sp.opts.maxReplacements))
		}
		if count > 1 && !sp.opts.replaceAll && sp.opts.expectCount == 0 {
			return failEdit(sp.opts.soft, count, fmt.Sprintf("%starget %q matched %d times in %s (pass { replaceAll: true } or add surrounding context)", errPrefix(idx), prev, count, rel))
		}
		if sp.opts.replaceAll || sp.opts.expectCount > 0 {
			curText = applySpanReplacements(curText, spans, sp.replacement)
			totalOcc += count
		} else {
			curText = applySpanReplacements(curText, spans[:1], sp.replacement)
			totalOcc += 1
		}
		editsApplied++
	}

	if curText == oldText {
		out := map[string]any{"ok": true, "changed": false, "occurrences": 0, "file": rel, "dryRun": sb.dryRun}
		if isMulti {
			out["editsApplied"] = 0
		}
		return vm.ToValue(out)
	}

	newBytes := []byte(curText)
	if err := sb.stageWriteResolved(abs, rel, newBytes, data, !wasStaged); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.edit(%q)", rel))
	diff := sb.formatDiffForEdit(abs, rel, data, oldText, newBytes, curText)
	out := map[string]any{"ok": true, "changed": true, "occurrences": totalOcc, "file": rel, "dryRun": sb.dryRun}
	if isMulti {
		out["editsApplied"] = editsApplied
	}
	if diff != "" {
		out["diff"] = diff
	}
	return vm.ToValue(out)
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
			if ev := obj.Get("expectStart"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
				expectStart = ev.String()
			}
			if ev := obj.Get("expectEnd"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
				expectEnd = ev.String()
			}
			if sv := obj.Get("soft"); sv != nil && !goja.IsUndefined(sv) {
				soft = sv.ToBoolean()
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
	oldText := string(data)
	lines := strings.Split(oldText, "\n")
	if startLine < 1 || endLine < startLine || endLine > len(lines) {
		return failEditLines(fmt.Sprintf("fs.editLines: invalid line range %d..%d for %s (%d lines)", startLine, endLine, rel, len(lines)))
	}
	if expectStart != "" && !strings.Contains(lines[startLine-1], expectStart) {
		return failEditLines(fmt.Sprintf("fs.editLines: line %d in %s does not contain expectStart %q (got %q)", startLine, rel, expectStart, strings.TrimSpace(lines[startLine-1])))
	}
	if expectEnd != "" && !strings.Contains(lines[endLine-1], expectEnd) {
		return failEditLines(fmt.Sprintf("fs.editLines: line %d in %s does not contain expectEnd %q (got %q)", endLine, rel, expectEnd, strings.TrimSpace(lines[endLine-1])))
	}

	var repLines []string
	if replacement != "" {
		repLines = strings.Split(replacement, "\n")
	}
	newLines := make([]string, 0, len(lines)-(endLine-startLine+1)+len(repLines))
	newLines = append(newLines, lines[:startLine-1]...)
	newLines = append(newLines, repLines...)
	newLines = append(newLines, lines[endLine:]...)
	newText := strings.Join(newLines, "\n")

	if newText == oldText {
		return vm.ToValue(map[string]any{"ok": true, "changed": false, "file": rel, "dryRun": sb.dryRun})
	}
	newBytes := []byte(newText)
	if err := sb.stageWriteResolved(abs, rel, newBytes, data, !wasStaged); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.editLines(%q)", rel))
	diff := sb.formatDiffForEdit(abs, rel, data, oldText, newBytes, newText)
	out := map[string]any{"ok": true, "changed": true, "file": rel, "startLine": startLine, "endLine": endLine, "dryRun": sb.dryRun}
	if diff != "" {
		out["diff"] = diff
	}
	return vm.ToValue(out)
}
