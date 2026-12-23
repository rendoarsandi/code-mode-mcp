package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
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
	var ignore []string
	if len(call.Arguments) > 1 && !isJSNullish(call.Arguments[1]) {
		arg1 := call.Arguments[1]
		if obj, ok := isJSPlainObject(arg1); ok {
			o := jsOpts{obj}
			if n, ok := o.optPosInt("maxFiles"); ok {
				maxFiles = n
			}
			ignore, _ = o.optStringSlice(vm, sb.ctx, "ignore", "fs.glob")
		} else if n, ok := asJSPositiveInt(arg1); ok {
			maxFiles = n
		} else {
			panic(vm.NewTypeError(sig + ": second argument must be an options object or positive integer"))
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
