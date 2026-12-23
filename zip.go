package main

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dop251/goja"
)

const (
	defaultZipMaxEntries   = 500
	maxZipMaxEntries       = 5000
	defaultZipMaxReadBytes = 4 * 1024 * 1024
	maxZipReadBytesLimit   = 16 * 1024 * 1024
)

type zipEntryInfo struct {
	Name           string `json:"name"`
	Size           uint64 `json:"size"`
	CompressedSize uint64 `json:"compressedSize"`
	IsDir          bool   `json:"isDir"`
}

type zipReadOpts struct {
	startLine    int
	endLine      int
	hasEnd       bool
	hasLineSlice bool
	maxBytes     int
	encoding     string
}

func parseZipReadOpts(vm *goja.Runtime, args []goja.Value, sig string) zipReadOpts {
	opts := zipReadOpts{
		maxBytes: defaultZipMaxReadBytes,
		encoding: "utf8",
	}

	if len(args) >= 3 && !isJSNilOrUndefined(args[2]) {
		arg2 := args[2]
		if obj, ok := arg2.(*goja.Object); ok && obj.ClassName() == "Object" {
			o := jsOpts{obj}
			if n, ok := o.optIntStrict(vm, "startLine", sig); ok {
				opts.startLine = n
				opts.hasLineSlice = true
			}
			if n, ok := o.optIntStrict(vm, "endLine", sig); ok {
				opts.endLine = n
				opts.hasEnd = true
				opts.hasLineSlice = true
			}
			if n, ok := o.optPosInt("maxBytes"); ok {
				opts.maxBytes = n
			}
			if s, ok := o.optString("encoding"); ok {
				enc := strings.ToLower(strings.TrimSpace(s))
				if enc == "base64" || enc == "hex" || enc == "utf8" || enc == "utf-8" {
					opts.encoding = enc
				} else {
					panic(vm.NewTypeError(fmt.Sprintf("%s: unsupported encoding %q (use utf8, base64, or hex)", sig, enc)))
				}
			}
		} else {
			n, ok := parseStrictJSInt(arg2)
			if !ok {
				panic(vm.NewTypeError(fmt.Sprintf("%s: third argument must be a finite integer startLine or an options object", sig)))
			}
			opts.startLine = n
			opts.hasLineSlice = true
		}
	}
	if len(args) >= 4 && !isJSNilOrUndefined(args[3]) {
		opts.endLine = requireJSInt(vm, args[3], sig, "endLine")
		opts.hasEnd = true
		opts.hasLineSlice = true
	}
	opts.maxBytes = min(opts.maxBytes, maxZipReadBytesLimit)
	return opts
}

func buildZipAPI(vm *goja.Runtime, getSB func() *sandbox) *goja.Object {
	return newHostAPIObject(vm,
		hostAPIMethod{"list", func(call goja.FunctionCall) goja.Value {
			return zipList(vm, getSB(), call)
		}},
		hostAPIMethod{"read", func(call goja.FunctionCall) goja.Value {
			return zipRead(vm, getSB(), call)
		}},
		hostAPIMethod{"grep", func(call goja.FunctionCall) goja.Value {
			return zipGrep(vm, getSB(), call)
		}},
	)
}

func zipList(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.list(path, globOrOpts?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires archive path"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}

	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, defaultZipMaxEntries, "maxEntries", "max")
	opts.maxCount = min(opts.maxCount, maxZipMaxEntries)

	za, err := sb.getZipArchive(abs)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.list: failed to open %s: %w", rel, err)))
	}
	zr := za.reader

	includeGlob := compileGlob(opts.globPat)
	ignoreGlobs := compileGlobSet(opts.ignore)
	entries := make([]zipEntryInfo, 0, min(len(zr.File), opts.maxCount))
	truncated := false
	for _, f := range zr.File {
		if sb.ctx.Err() != nil {
			panic(vm.NewGoError(sb.ctx.Err()))
		}
		name := filepath.ToSlash(f.Name)
		matchName := strings.TrimPrefix(name, "./")
		if ignoreGlobs.matchNormalized(matchName) {
			continue
		}
		if !includeGlob.matchNormalized(matchName) {
			continue
		}
		if len(entries) >= opts.maxCount {
			truncated = true
			break
		}
		entries = append(entries, zipEntryInfo{
			Name:           name,
			Size:           f.UncompressedSize64,
			CompressedSize: f.CompressedSize64,
			IsDir:          f.FileInfo().IsDir(),
		})
	}
	return toJSArrayWithProps(vm, entries, map[string]any{
		"truncated":    truncated,
		"totalEntries": len(zr.File),
	})
}

func zipRead(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.read(path, entry, startLineOrOpts?, endLine?)"
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " requires archive path and entry name"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	entryName := strings.TrimSpace(call.Arguments[1].String())
	if entryName == "" {
		panic(vm.NewTypeError(sig + ": entry name cannot be empty"))
	}

	opts := parseZipReadOpts(vm, call.Arguments, sig)

	za, err := sb.getZipArchive(abs)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.read: failed to open %s: %w", rel, err)))
	}

	target := za.findEntry(entryName)
	if target == nil {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q not found in %s", entryName, rel)))
	}
	if target.FileInfo().IsDir() {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is a directory", entryName, rel)))
	}
	if target.UncompressedSize64 > uint64(opts.maxBytes) {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is %d bytes, exceeds limit %d (pass { maxBytes } up to %d)", entryName, rel, target.UncompressedSize64, opts.maxBytes, maxZipReadBytesLimit)))
	}

	if opts.hasLineSlice && (opts.encoding == "utf8" || opts.encoding == "utf-8") {
		startLine := max(opts.startLine, 1)
		if opts.hasEnd && startLine > opts.endLine {
			return vm.ToValue("")
		}
		lines, exceeded, err := readZipLineRange(target, sb.ctx, sb.ledger, opts.maxBytes, startLine, opts.endLine, opts.hasEnd)
		if err != nil {
			if strings.Contains(err.Error(), "file read byte quota exceeded") {
				panic(vm.NewGoError(err))
			}
			panic(vm.NewGoError(fmt.Errorf("zip.read: failed to read %q from %s: %w", entryName, rel, err)))
		}
		if exceeded {
			panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s exceeds %d byte limit (pass { maxBytes } up to %d)", entryName, rel, opts.maxBytes, maxZipReadBytesLimit)))
		}
		return vm.ToValue(strings.Join(lines, "\n"))
	}

	readLimit := opts.maxBytes
	if sb.ledger != nil {
		if rem := sb.ledger.remainingReadBytes(); rem < int64(readLimit) {
			readLimit = int(rem)
		}
	}

	data, bytesRead, exceeded, err := readZipFileLimited(target, readLimit)
	if sb.ledger != nil && bytesRead > 0 {
		if qErr := sb.ledger.recordReadBytes(bytesRead); qErr != nil {
			panic(vm.NewGoError(qErr))
		}
	}
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.read: failed to read %q from %s: %w", entryName, rel, err)))
	}
	if exceeded {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s exceeds %d byte limit (pass { maxBytes } up to %d)", entryName, rel, opts.maxBytes, maxZipReadBytesLimit)))
	}

	switch opts.encoding {
	case "base64":
		return vm.ToValue(base64.StdEncoding.EncodeToString(data))
	case "hex":
		return vm.ToValue(hex.EncodeToString(data))
	}

	return vm.ToValue(string(data))
}

func zipGrep(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.grep(path, pattern, globOrOpts?, optsOrMaxHits?)"
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " requires archive path and regex/string pattern"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	_, re := parseRegexArg(vm, call.Arguments[1], sig)

	// Shift arguments by 1 so parseSearchCallOpts parses globOrOpts and optsOrMaxHits cleanly.
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments[1:], sig, 200, "maxHits", "max")
	includeBinary := false
	for _, argIdx := range []int{2, 3} {
		if len(call.Arguments) > argIdx && !goja.IsUndefined(call.Arguments[argIdx]) && !goja.IsNull(call.Arguments[argIdx]) {
			if obj, ok := call.Arguments[argIdx].(*goja.Object); ok && obj.ClassName() != "RegExp" {
				if b, ok := (jsOpts{obj}).optBool("includeBinary"); ok {
					includeBinary = b
				}
			}
		}
	}

	za, err := sb.getZipArchive(abs)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.grep: failed to open %s: %w", rel, err)))
	}
	zr := za.reader

	includeGlob := compileGlob(opts.globPat)
	ignoreGlobs := compileGlobSet(opts.ignore)
	hits, truncated, skippedLarge, skippedBinary, err := grepZipArchive(sb.ctx, sb.ledger, zr, re, includeGlob, ignoreGlobs, opts.maxCount, includeBinary)
	if err != nil {
		panic(vm.NewGoError(err))
	}

	props := map[string]any{"truncated": truncated}
	if skippedLarge > 0 {
		props["skippedLargeEntries"] = skippedLarge
	}
	if skippedBinary > 0 {
		props["skippedBinaryEntries"] = skippedBinary
	}
	return toJSArrayWithProps(vm, hits, props)
}
