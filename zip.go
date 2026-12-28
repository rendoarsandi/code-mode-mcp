package main

import (
	"archive/zip"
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

	if len(args) >= 3 && !isJSNullish(args[2]) {
		arg2 := args[2]
		if obj, ok := isJSPlainObject(arg2); ok {
			if len(args) >= 4 && !isJSNullish(args[3]) {
				panic(vm.NewTypeError(sig + ": cannot pass a fourth argument when third argument is an options object"))
			}
			o := jsOpts{obj}
			o.rejectUnknown(vm, sig, "startLine", "start", "endLine", "end", "maxBytes", "encoding")
			startLineVal, hasStartLine := o.optIntStrict(vm, "startLine", sig)
			startVal, hasStart := o.optIntStrict(vm, "start", sig)
			if hasStartLine {
				opts.startLine = startLineVal
				opts.hasLineSlice = true
			} else if hasStart {
				opts.startLine = startVal
				opts.hasLineSlice = true
			}
			endLineVal, hasEndLine := o.optIntStrict(vm, "endLine", sig)
			endVal, hasEnd := o.optIntStrict(vm, "end", sig)
			if hasEndLine {
				opts.endLine = endLineVal
				opts.hasEnd = true
				opts.hasLineSlice = true
			} else if hasEnd {
				opts.endLine = endVal
				opts.hasEnd = true
				opts.hasLineSlice = true
			}
			if n, ok := o.optPosInt(vm, "maxBytes", sig); ok {
				opts.maxBytes = n
			}
			if s, ok := o.optString(vm, "encoding", sig); ok {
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
			if len(args) >= 4 && !isJSNullish(args[3]) {
				opts.endLine = requireJSInt(vm, args[3], sig, "endLine")
				opts.hasEnd = true
				opts.hasLineSlice = true
			}
		}
	} else if len(args) >= 4 && !isJSNullish(args[3]) {
		opts.endLine = requireJSInt(vm, args[3], sig, "endLine")
		opts.hasEnd = true
		opts.hasLineSlice = true
	}
	if opts.hasLineSlice && (opts.encoding == "base64" || opts.encoding == "hex") {
		panic(vm.NewTypeError(fmt.Sprintf("%s: line slicing (startLine/endLine) is not supported with %q encoding", sig, opts.encoding)))
	}
	opts.maxBytes = min(opts.maxBytes, maxZipReadBytesLimit)
	return opts
}

var zipDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"list", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return zipList(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"read", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return zipRead(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"grep", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return zipGrep(vm, getSB(), call)
	}},
)

func buildZipAPI(vm *goja.Runtime, getSB func() *sandbox) *goja.Object {
	return newLazyHostAPI(vm, getSB, zipDescriptor)
}

func zipList(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.list(path, globOrOpts?)"
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "archive path")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}

	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, defaultZipMaxEntries, zipListOptSpec)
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
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "archive path")
	entryName := requireJSTrimmedStringArg(vm, call, 1, sig, "entry name")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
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

func checkSwappedZipGrepArgs(vm *goja.Runtime, sb *sandbox, zr *zip.Reader, opts searchCallOpts, ignoreGlobs compiledGlobSet, rawPattern string, fromString bool, sig string) {
	if !opts.hasGlobArg || !fromString {
		return
	}
	candPath := normalizeGlobPath(rawPattern)
	if candPath != "" && !strings.ContainsAny(candPath, "*?{}") {
		exactGlob := compiledGlob{globMatcher: globMatcher{kind: globKindExact, a: candPath}}
		if matched, err := zipArchiveHasMatchingEntry(sb.ctx, zr, exactGlob, ignoreGlobs); err == nil && matched {
			panic(vm.NewTypeError(fmt.Sprintf("zip.grep: globPattern %q matched 0 entries, while pattern %q is an existing archive entry — arguments look swapped; signature is %s", opts.globPat, rawPattern, sig)))
		}
		return
	}
	if looksLikeGlobPattern(rawPattern) {
		if matched, err := zipArchiveHasMatchingEntry(sb.ctx, zr, compileGlob(rawPattern), ignoreGlobs); err == nil && matched {
			panic(vm.NewTypeError(fmt.Sprintf("zip.grep: globPattern %q matched 0 entries, while pattern %q matches archive entries — arguments look swapped; signature is %s", opts.globPat, rawPattern, sig)))
		}
	}
}

func zipGrep(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.grep(path, pattern, globOrOpts?, optsOrMaxHits?)"
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "archive path")
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " requires archive path and regex/string pattern"))
	}
	// Shift arguments by 1 so parseSearchRegexAndOptsDeferred parses pattern, globOrOpts, and optsOrMaxHits cleanly.
	rawPattern, isRegExp, re, regexErr, opts := parseSearchRegexAndOptsDeferred(vm, sb.ctx, call.Arguments[1:], sig, "pattern", 200, zipGrepOptSpec)
	if regexErr != nil && (isRegExp || !opts.hasGlobArg) {
		panic(vm.NewGoError(regexErr))
	}
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		if regexErr != nil {
			panic(vm.NewGoError(regexErr))
		}
		panic(vm.NewGoError(err))
	}
	includeBinary := opts.includeBinary

	za, err := sb.getZipArchive(abs)
	if err != nil {
		if regexErr != nil {
			panic(vm.NewGoError(regexErr))
		}
		panic(vm.NewGoError(fmt.Errorf("zip.grep: failed to open %s: %w", rel, err)))
	}
	zr := za.reader

	includeGlob := compileGlob(opts.globPat)
	ignoreGlobs := compileGlobSet(opts.ignore)
	if regexErr != nil {
		if hasMatch, err := zipArchiveHasMatchingEntry(sb.ctx, zr, includeGlob, ignoreGlobs); err == nil && !hasMatch {
			checkSwappedZipGrepArgs(vm, sb, zr, opts, ignoreGlobs, rawPattern, true, sig)
		}
		panic(vm.NewGoError(regexErr))
	}

	hits, truncated, skippedLarge, skippedBinary, err := grepZipArchiveWithCache(sb.ctx, sb.ledger, zr, za, re, includeGlob, ignoreGlobs, opts.maxCount, includeBinary)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if opts.hasGlobArg && !isRegExp && len(hits) == 0 && skippedLarge == 0 && skippedBinary == 0 && !truncated {
		if hasMatch, err := zipArchiveHasMatchingEntry(sb.ctx, zr, includeGlob, ignoreGlobs); err == nil && !hasMatch {
			checkSwappedZipGrepArgs(vm, sb, zr, opts, ignoreGlobs, rawPattern, true, sig)
		}
	}

	props := map[string]any{"truncated": truncated}
	if skippedLarge > 0 {
		props["skippedLargeEntries"] = skippedLarge
	}
	if skippedBinary > 0 {
		props["skippedBinaryEntries"] = skippedBinary
	}
	return toJSGrepArray(vm, hits, props)
}
