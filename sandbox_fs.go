package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dop251/goja"
)

var fsReadOnlyDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"glob", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsGlob(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"list", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsList(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"exists", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsExists(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"stat", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsStat(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"read", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return readFileRange(vm, getSB(), call, "fs.read(path, startLine?, endLine?)", false)
	}},
	hostAPIMethodEntry{"readLines", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return readFileRange(vm, getSB(), call, "fs.readLines(path, startLine?, endLine?)", true)
	}},
	hostAPIMethodEntry{"json", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsJSON(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"readSmart", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsReadSmart(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"symbols", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsSymbols(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"readFn", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsReadFn(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"readFnAt", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsReadFnAt(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"readMany", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsReadMany(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"grep", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsGrep(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"grepMany", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsGrepMany(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"grepFn", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsGrepFn(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"findSymbol", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsFindSymbol(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"callers", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsCallers(vm, getSB(), call)
	}},
)

var fsReadWriteDescriptor = extendHostAPIDescriptor(fsReadOnlyDescriptor,
	hostAPIMethodEntry{"edit", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsEdit(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"replaceAll", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsReplaceAll(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"editLines", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsEditLines(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"write", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsWrite(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"append", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsAppend(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"commit", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsCommit(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"revert", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return fsRevert(vm, getSB(), call)
	}},
)

var fsWriteOnlyMethods = diffHostAPIDescriptorMethods(fsReadWriteDescriptor, fsReadOnlyDescriptor)

func diffHostAPIDescriptorMethods(full, base *hostAPIDescriptor) map[string]bool {
	out := make(map[string]bool)
	for _, name := range full.names {
		if _, ok := base.methods[name]; !ok {
			out[name] = true
		}
	}
	return out
}

func buildFSAPI(vm *goja.Runtime, getSB func() *sandbox, readOnly bool) *goja.Object {
	if readOnly {
		return newLazyHostAPI(vm, getSB, fsReadOnlyDescriptor)
	}
	return newLazyHostAPI(vm, getSB, fsReadWriteDescriptor)
}

func fsGlob(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.glob(pattern?, optsOrMaxFiles?)"
	pat := "**/*"
	if len(call.Arguments) > 0 && !isJSNullish(call.Arguments[0]) {
		arg0 := call.Arguments[0]
		if _, isArr := isJSArray(arg0); isArr {
			panic(vm.NewTypeError(sig + `: first argument must be a glob string, not an array (use brace syntax like "{*.go,*.ts}")`))
		}
		s, ok := asJSString(arg0)
		if !ok {
			panic(vm.NewTypeError(sig + ": first argument must be a glob string"))
		}
		pat = s
	}
	maxFiles := 2000
	maxDepth := 0
	var ignore []string
	if len(call.Arguments) > 1 && !isJSNullish(call.Arguments[1]) {
		arg1 := call.Arguments[1]
		if obj, ok := isJSPlainObject(arg1); ok {
			o := jsOpts{obj}
			o.rejectUnknown(vm, sig, "maxFiles", "max", "limit", "maxResults", "maxDepth", "depth", "ignore")
			if n, ok := o.optPosIntAlias(vm, sig, "maxFiles", "max", "limit", "maxResults"); ok {
				maxFiles = n
			}
			if n, ok := o.optPosIntAlias(vm, sig, "maxDepth", "depth"); ok {
				maxDepth = n
			}
			ignore, _ = o.optStringSlice(vm, sb.ctx, "ignore", sig)
		} else if n, ok := asJSPositiveInt(arg1); ok {
			maxFiles = n
		} else {
			panic(vm.NewTypeError(sig + ": second argument must be an options object or positive integer"))
		}
	}
	pat = sb.expandSearchDirGlob(pat)
	files, truncated, err := sb.walkFilesWithDepth(pat, maxFiles, ignore, maxDepth)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return toJSArrayWithProps(vm, files, map[string]any{"truncated": truncated})
}

func fsList(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.list(dir?, optsOrMaxFiles?)"
	dirArg := "."
	if len(call.Arguments) > 0 && !isJSNullish(call.Arguments[0]) {
		arg0 := call.Arguments[0]
		if _, isArr := isJSArray(arg0); isArr {
			panic(vm.NewTypeError(sig + ": first argument must be a directory path string"))
		}
		s, ok := asJSString(arg0)
		if !ok {
			panic(vm.NewTypeError(sig + ": first argument must be a directory path string"))
		}
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			dirArg = trimmed
		}
	}
	maxFiles := 2000
	recursive := false
	hasRecursive := false
	maxDepth := 0
	var ignore []string
	if len(call.Arguments) > 1 && !isJSNullish(call.Arguments[1]) {
		arg1 := call.Arguments[1]
		if obj, ok := isJSPlainObject(arg1); ok {
			o := jsOpts{obj}
			o.rejectUnknown(vm, sig, "recursive", "maxFiles", "max", "limit", "maxResults", "maxDepth", "depth", "ignore")
			if b, ok := o.optBool(vm, "recursive", sig); ok {
				recursive = b
				hasRecursive = true
			}
			if n, ok := o.optPosIntAlias(vm, sig, "maxFiles", "max", "limit", "maxResults"); ok {
				maxFiles = n
			}
			if n, ok := o.optPosIntAlias(vm, sig, "maxDepth", "depth"); ok {
				maxDepth = n
			}
			ignore, _ = o.optStringSlice(vm, sb.ctx, "ignore", sig)
		} else if n, ok := asJSPositiveInt(arg1); ok {
			maxFiles = n
		} else {
			panic(vm.NewTypeError(sig + ": second argument must be an options object or positive integer"))
		}
	}
	if maxDepth > 1 && !hasRecursive {
		recursive = true
	}
	abs, rel, err := sb.resolvePath(dirArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if recursive && maxDepth != 1 {
		pat := "**/*"
		absDepth := maxDepth
		if rel != "." && rel != "" {
			pat = rel + "/**/*"
			if absDepth > 0 {
				absDepth += strings.Count(rel, "/") + 1
			}
		}
		files, truncated, err := sb.walkFilesWithDepth(pat, maxFiles, ignore, absDepth)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return toJSArrayWithProps(vm, files, map[string]any{"truncated": truncated})
	}
	f, err := sb.openDirReadOnly(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	defer f.Close()
	dirEntries, err := f.ReadDir(-1)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	ignoreGlobs := compileGlobSet(ignore)
	seen := make(map[string]struct{}, len(dirEntries))
	out := make([]string, 0, min(len(dirEntries), maxFiles))
	addEntry := func(name string, isDir bool) {
		entryRel := name
		if rel != "." && rel != "" {
			entryRel = rel + "/" + name
		}
		if ignoreGlobs.MatchNormalized(entryRel) || (isDir && ignoreGlobs.ShouldSkipDirNormalized(entryRel)) || (entryRel != name && ignoreGlobs.MatchNormalized(name)) {
			return
		}
		display := entryRel
		if isDir {
			display += "/"
		}
		if _, dup := seen[display]; dup {
			return
		}
		seen[display] = struct{}{}
		out = append(out, display)
	}
	for i, de := range dirEntries {
		checkJSLoopCtx(vm, sb.ctx, i)
		name := de.Name()
		typ := de.Type()
		if typ&os.ModeSymlink != 0 {
			continue
		}
		var isDir, isReg bool
		if typ == 0 {
			info, lerr := sb.lstatPath(joinAbsChild(abs, name))
			if lerr != nil || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			isDir = info.IsDir()
			isReg = info.Mode().IsRegular()
		} else {
			isDir = de.IsDir()
			isReg = typ.IsRegular()
		}
		if !isDir && !isReg {
			continue
		}
		addEntry(name, isDir)
	}
	for stagedAbs := range sb.staged {
		relFromDir, rerr := filepath.Rel(abs, stagedAbs)
		if rerr != nil || relFromDir == "." || strings.HasPrefix(relFromDir, "..") {
			continue
		}
		relFromDir = filepath.ToSlash(relFromDir)
		if first, _, hasSlash := strings.Cut(relFromDir, "/"); hasSlash {
			if first != "" && first != "." && first != ".." {
				addEntry(first, true)
			}
		} else {
			addEntry(relFromDir, false)
		}
	}
	slices.Sort(out)
	truncated := false
	if len(out) > maxFiles {
		out = out[:maxFiles]
		truncated = true
	}
	return toJSArrayWithProps(vm, out, map[string]any{"truncated": truncated})
}

func fsExists(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	pathArg := requireJSTrimmedStringArg(vm, call, 0, "fs.exists(path)", "path")
	abs, _, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if _, ok := sb.staged[abs]; ok {
		return vm.ToValue(true)
	}
	info, err := sb.lstatPath(abs)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return vm.ToValue(false)
	}
	return vm.ToValue(true)
}

func fsStat(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	pathArg := requireJSTrimmedStringArg(vm, call, 0, "fs.stat(path)", "path")
	abs, rel, err := sb.resolvePath(pathArg)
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
	info, err := sb.lstatPath(abs)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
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
	pathArg := requireJSTrimmedStringArg(vm, call, 0, "fs.json(path)", "path")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	scratchPtr := getScanScratch()
	defer putScanScratch(scratchPtr)
	data, scratch, err := sb.readFileBytesInto(abs, *scratchPtr)
	*scratchPtr = scratch
	if err != nil {
		panic(vm.NewGoError(err))
	}
	val, err := decodeJSONToJSValue(vm, data)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("fs.json: invalid JSON in %s: %w", rel, err)))
	}
	return val
}

func fsSymbols(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	pathArg := requireJSTrimmedStringArg(vm, call, 0, "fs.symbols(path)", "path")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	scratchPtr := getScanScratch()
	defer putScanScratch(scratchPtr)
	data, scratch, err := sb.readFileBytesInto(abs, *scratchPtr)
	*scratchPtr = scratch
	if err != nil {
		panic(vm.NewGoError(err))
	}
	symPtr := getSymbolScratch()
	defer putSymbolScratch(symPtr)
	syms := extractSymbolsFromBytesInto(rel, data, *symPtr)
	*symPtr = syms
	out := packSymbolInfos(syms)
	return toJSArrayWithProps(vm, out, nil)
}

func packSymbolInfos(syms []symbolInfo) []symbolInfo {
	if len(syms) == 0 {
		return make([]symbolInfo, 0)
	}
	totalLen := 0
	lastRec := ""
	var seenRec map[string]string
	for i := range syms {
		totalLen += len(syms[i].Name) + len(syms[i].Signature)
		r := syms[i].Receiver
		if r != "" && r != lastRec {
			if lastRec == "" {
				lastRec = r
				totalLen += len(r)
			} else {
				if seenRec == nil {
					seenRec = map[string]string{lastRec: ""}
				}
				if _, ok := seenRec[r]; !ok {
					seenRec[r] = ""
					totalLen += len(r)
				}
				lastRec = r
			}
		}
	}
	var b strings.Builder
	b.Grow(totalLen)
	type symOffsets struct {
		nameStart, nameEnd int
		recStart, recEnd   int
		sigStart, sigEnd   int
	}
	offs := make([]symOffsets, len(syms))
	lastRec = ""
	lastRecStart, lastRecEnd := 0, 0
	var recSpan map[string][2]int
	for i := range syms {
		s := &syms[i]
		ns := b.Len()
		b.WriteString(s.Name)
		ne := b.Len()
		rs, re := 0, 0
		if s.Receiver != "" {
			if s.Receiver == lastRec {
				rs, re = lastRecStart, lastRecEnd
			} else if span, ok := recSpan[s.Receiver]; ok {
				rs, re = span[0], span[1]
				lastRec, lastRecStart, lastRecEnd = s.Receiver, rs, re
			} else {
				rs = b.Len()
				b.WriteString(s.Receiver)
				re = b.Len()
				if lastRec != "" {
					if recSpan == nil {
						recSpan = map[string][2]int{lastRec: {lastRecStart, lastRecEnd}}
					}
					recSpan[s.Receiver] = [2]int{rs, re}
				}
				lastRec, lastRecStart, lastRecEnd = s.Receiver, rs, re
			}
		}
		ss := b.Len()
		b.WriteString(s.Signature)
		se := b.Len()
		offs[i] = symOffsets{ns, ne, rs, re, ss, se}
	}
	arena := b.String()
	out := make([]symbolInfo, len(syms))
	for i := range syms {
		o := offs[i]
		out[i] = symbolInfo{
			Name:      arena[o.nameStart:o.nameEnd],
			Kind:      syms[i].Kind,
			Receiver:  arena[o.recStart:o.recEnd],
			Signature: arena[o.sigStart:o.sigEnd],
			Line:      syms[i].Line,
			EndLine:   syms[i].EndLine,
		}
	}
	return out
}

func fsReadFnAt(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.readFnAt(path, line, maxLines?)"
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " requires path and 1-based line number"))
	}
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	lineNum := requireJSPosInt(vm, call.Arguments[1], sig, "line")
	maxLines := 200
	if len(call.Arguments) >= 3 {
		if n, ok := optJSPosInt(vm, call.Arguments[2], sig, "maxLines"); ok {
			maxLines = n
		}
	}
	scratchPtr := getScanScratch()
	defer putScanScratch(scratchPtr)
	data, scratch, err := sb.readFileBytesInto(abs, *scratchPtr)
	*scratchPtr = scratch
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return jsReadFnResultVal(vm, extractFunctionAtBytes(rel, data, lineNum, maxLines))
}

func fsReadSmart(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.readSmart(pathOrPaths, opts?)"
	if len(call.Arguments) < 1 || isJSNullish(call.Arguments[0]) {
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
		p := requireJSTrimmedStringVal(vm, arg0, sig, "path")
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
	var optsVal goja.Value
	if len(call.Arguments) >= 2 {
		optsVal = call.Arguments[1]
	}
	if o := optJSPlainObject(vm, optsVal, sig, "opts"); o.obj != nil {
		o.rejectUnknown(vm, sig, "maxLines", "maxBytes", "headLines", "tailLines", "symbols", "optional")
		if n, ok := o.optPosInt(vm, "maxLines", sig); ok {
			opts.MaxLines = n
		}
		if n, ok := o.optPosInt(vm, "maxBytes", sig); ok {
			opts.MaxBytes = n
		}
		if n, ok := o.optPosInt(vm, "headLines", sig); ok {
			opts.HeadLines = n
		}
		if n, ok := o.optPosInt(vm, "tailLines", sig); ok {
			opts.TailLines = n
		}
		if b, ok := o.optBool(vm, "symbols", sig); ok {
			opts.Symbols = b
		}
		if b, ok := o.optBool(vm, "optional", sig); ok {
			opts.Optional = b
		}
	}

	out, err := sb.readSmartFiles(paths, opts)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return vm.ToValue(out)
}

func fsReadFn(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.readFn(path, symbolOrArray, maxLines?)"
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	if len(call.Arguments) < 2 || isJSNullish(call.Arguments[1]) {
		panic(vm.NewTypeError(sig + " requires path and symbol(s)"))
	}
	var symbol string
	var symNames []string
	isArray := false
	arg1 := call.Arguments[1]
	if obj, ok := arg1.(*goja.Object); ok && obj.ClassName() == "Array" {
		isArray = true
		symNames = extractJSStringArray(vm, sb.ctx, obj, "fs.readFn", jsArrayKeepEmpty)
	} else {
		symbol = requireJSTrimmedStringVal(vm, arg1, sig, "symbol")
	}
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	maxLines := 200
	if len(call.Arguments) >= 3 {
		if n, ok := optJSPosInt(vm, call.Arguments[2], sig, "maxLines"); ok {
			maxLines = n
		}
	}
	scratchPtr := getScanScratch()
	defer putScanScratch(scratchPtr)
	data, scratch, err := sb.readFileBytesInto(abs, *scratchPtr)
	*scratchPtr = scratch
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if isArray {
		return toJSArrayWithProps(vm, extractFunctionsBatchBytes(rel, data, symNames, maxLines), nil)
	}
	return jsReadFnResultVal(vm, extractFunctionBytes(rel, data, symbol, maxLines))
}
