package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/dop251/goja"
)

func formatCallerSnippetBytes(line []byte) string {
	snip := bytes.TrimSpace(line)
	if len(snip) > 160 {
		var buf [163]byte
		copy(buf[:160], snip[:160])
		copy(buf[160:], "...")
		return string(buf[:])
	}
	return string(snip)
}

func flattenSearchResults[T any](perFile [][]T, maxCount int) ([]T, bool) {
	results := make([]T, 0, boundedSliceCap(maxCount))
	for _, batch := range perFile {
		for _, item := range batch {
			if len(results) >= maxCount {
				return results, true
			}
			results = append(results, item)
		}
	}
	return results, false
}

func isNumericQuantifierBody(body string) bool {
	if body == "" {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if (c < '0' || c > '9') && c != ',' {
			return false
		}
	}
	return true
}

func hasBalancedGlobBraces(s string) bool {
	depth := 0
	hasGroup := false
	groupStart := -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			if depth == 0 {
				groupStart = i
			}
			depth++
		case '}':
			if depth == 0 {
				return false
			}
			depth--
			if depth == 0 && groupStart >= 0 {
				body := s[groupStart+1 : i]
				if strings.Contains(body, ",") && !isNumericQuantifierBody(body) {
					hasGroup = true
				}
				groupStart = -1
			}
		}
	}
	return depth == 0 && hasGroup
}

// looksLikeGlobPattern reports whether s looks like a file glob rather than a
// regex-only pattern. It matches '*', '?', or balanced brace alternations
// '{a,b}' while rejecting regex constructs like '.*', '^', '$', '(', ')', '+',
// or '|'.
func looksLikeGlobPattern(s string) bool {
	if s == "" {
		return false
	}
	if strings.Contains(s, ".*") || strings.ContainsAny(s, "^$()+|") {
		return false
	}
	if strings.ContainsAny(s, "*?") {
		return true
	}
	return hasBalancedGlobBraces(s)
}

// checkSwappedGrepArgs catches swapped (filePathOrGlob, patternOrSymbol) arguments in grep and symbol searches instead of silently returning [].
func checkSwappedGrepArgs(vm *goja.Runtime, sb *sandbox, opts searchCallOpts, entries []walkedFile, rawPattern, fnName, sig string) {
	checkSwappedGrepArgsWithKind(vm, sb, opts, entries, rawPattern, true, fnName, sig)
}

func checkSwappedGrepArgsWithKind(vm *goja.Runtime, sb *sandbox, opts searchCallOpts, entries []walkedFile, rawPattern string, fromString bool, fnName, sig string) {
	if !opts.hasGlobArg || len(entries) != 0 || !fromString {
		return
	}
	if abs0, _, rerr := sb.resolvePath(rawPattern); rerr == nil {
		if info, serr := sb.lstatPath(abs0); serr == nil && info.Mode()&os.ModeSymlink == 0 {
			panic(vm.NewTypeError(fmt.Sprintf("%s: globPattern %q matched 0 files, while first arg %q is an existing path — arguments look swapped; signature is %s", fnName, opts.globPat, rawPattern, sig)))
		}
	}
	if looksLikeGlobPattern(rawPattern) {
		if matched, _, werr := sb.walkEntries(rawPattern, 1, opts.ignore); werr == nil && len(matched) > 0 {
			panic(vm.NewTypeError(fmt.Sprintf("%s: globPattern %q matched 0 files, while first arg %q matches workspace files — arguments look swapped; signature is %s", fnName, opts.globPat, rawPattern, sig)))
		}
	}
}

type searchCallOpts struct {
	globPat       string
	hasGlobArg    bool
	paths         []string
	hasPaths      bool
	maxCount      int
	maxLines      int
	includeText   bool
	ignoreCase    bool
	flags         string
	ignore        []string
	includeBinary bool
}

type searchOptSpec struct {
	maxKeys []string
	allowed []string
}

var (
	grepOptSpec       = searchOptSpec{maxKeys: []string{"maxHits", "maxMatches", "maxResults", "limit", "max"}, allowed: []string{"glob", "pattern", "dir", "path", "paths", "maxHits", "maxMatches", "maxResults", "limit", "max", "ignore", "ignoreCase", "caseInsensitive", "flags"}}
	grepManyOptSpec   = searchOptSpec{maxKeys: []string{"maxHitsPerPattern", "maxMatchesPerPattern", "maxPerPattern", "maxHits", "maxMatches", "maxResults", "limit", "max"}, allowed: []string{"glob", "pattern", "dir", "path", "paths", "maxHitsPerPattern", "maxMatchesPerPattern", "maxPerPattern", "maxHits", "maxMatches", "maxResults", "limit", "max", "ignore", "ignoreCase", "caseInsensitive", "flags"}}
	grepFnOptSpec     = searchOptSpec{maxKeys: []string{"maxFns", "maxHits", "maxMatches", "maxResults", "limit", "max"}, allowed: []string{"glob", "pattern", "dir", "path", "paths", "maxFns", "maxHits", "maxMatches", "maxResults", "limit", "max", "maxLines", "ignore", "ignoreCase", "caseInsensitive", "flags"}}
	findSymbolOptSpec = searchOptSpec{maxKeys: []string{"maxResults", "maxHits", "maxMatches", "limit", "max"}, allowed: []string{"glob", "pattern", "dir", "path", "paths", "maxResults", "maxHits", "maxMatches", "limit", "max", "maxLines", "includeText", "ignore"}}
	callersOptSpec    = searchOptSpec{maxKeys: []string{"maxCallers", "maxResults", "maxHits", "maxMatches", "limit", "max"}, allowed: []string{"glob", "pattern", "dir", "path", "paths", "maxCallers", "maxResults", "maxHits", "maxMatches", "limit", "max", "maxLines", "includeText", "ignore"}}
	zipListOptSpec    = searchOptSpec{maxKeys: []string{"maxEntries", "maxFiles", "maxResults", "limit", "max"}, allowed: []string{"glob", "pattern", "maxEntries", "maxFiles", "maxResults", "limit", "max", "ignore"}}
	zipGrepOptSpec    = searchOptSpec{maxKeys: []string{"maxHits", "maxMatches", "maxResults", "limit", "max"}, allowed: []string{"glob", "pattern", "maxHits", "maxMatches", "maxResults", "limit", "max", "ignore", "ignoreCase", "caseInsensitive", "flags", "includeBinary"}}
)

func normalizeSearchPaths(vm *goja.Runtime, raw []string, sig string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			panic(vm.NewTypeError(sig + ": paths option cannot contain empty strings"))
		}
		out = append(out, trimmed)
	}
	return out
}

func (sb *sandbox) walkSearchEntries(opts searchCallOpts, maxFiles int, allowView func(rel string) bool) ([]walkedFile, bool, error) {
	if !opts.hasPaths {
		return sb.walkEntriesFilteredView(sb.expandSearchDirGlob(opts.globPat), maxFiles, opts.ignore, allowView)
	}
	if len(opts.paths) == 0 {
		return nil, false, nil
	}
	var (
		merged    []walkedFile
		truncated bool
		seen      map[string]struct{}
	)
	if len(opts.paths) > 1 {
		seen = make(map[string]struct{}, min(maxFiles, 64))
	}
	for _, raw := range opts.paths {
		if err := sb.ctx.Err(); err != nil {
			return nil, false, err
		}
		remaining := maxFiles - len(merged)
		if remaining <= 0 {
			truncated = true
			break
		}
		pat := sb.expandSearchDirGlob(raw)
		part, partTrunc, err := sb.walkEntriesFilteredView(pat, remaining, opts.ignore, allowView)
		if err != nil {
			return nil, false, err
		}
		if partTrunc {
			truncated = true
		}
		if seen == nil {
			merged = append(merged, part...)
			continue
		}
		for _, e := range part {
			if _, dup := seen[e.rel]; dup {
				continue
			}
			seen[e.rel] = struct{}{}
			merged = append(merged, e)
			if len(merged) >= maxFiles {
				truncated = true
				break
			}
		}
	}
	return merged, truncated, nil
}

func readSearchGlobProp(vm *goja.Runtime, o jsOpts, sig string) (string, bool) {
	s, ok := optJSOptsAlias(o, func(key string, v goja.Value) string {
		if _, isArr := isJSArray(v); isArr {
			panic(vm.NewTypeError(fmt.Sprintf(`%s: %s option must be a glob string, not an array (use brace syntax like "{*.go,*.ts}")`, sig, key)))
		}
		str, ok := asJSString(v)
		if !ok {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s option must be a string", sig, key)))
		}
		return str
	}, "glob", "pattern", "dir", "path")
	if !ok || s == "" {
		return "", false
	}
	return s, true
}

func applySearchOptsObject(vm *goja.Runtime, ctx context.Context, obj *goja.Object, sig string, spec searchOptSpec, res *searchCallOpts) {
	o := jsOpts{obj}
	o.rejectUnknown(vm, sig, spec.allowed...)
	if s, ok := readSearchGlobProp(vm, o, sig); ok {
		res.globPat = s
		res.hasGlobArg = true
	}
	if ps, ok := o.optStringSlice(vm, ctx, "paths", sig); ok {
		if res.hasGlobArg {
			panic(vm.NewTypeError(sig + `: cannot combine "paths" with glob/pattern/dir/path; include globs directly in "paths" (e.g. ["cmd/**/*.go", "internal/**/*.go"])`))
		}
		res.paths = normalizeSearchPaths(vm, ps, sig)
		res.hasPaths = true
	}
	if n, ok := o.optPosIntAlias(vm, sig, spec.maxKeys...); ok {
		res.maxCount = n
	}
	if n, ok := o.optPosInt(vm, "maxLines", sig); ok {
		res.maxLines = n
	}
	if b, ok := o.optBool(vm, "includeText", sig); ok {
		res.includeText = b
	}
	if b, ok := o.optBoolAlias(vm, sig, "ignoreCase", "caseInsensitive"); ok {
		res.ignoreCase = b
	}
	if fl, ok := o.optString(vm, "flags", sig); ok {
		res.flags = fl
	}
	if ig, ok := o.optStringSlice(vm, ctx, "ignore", sig); ok {
		res.ignore = ig
	}
	if b, ok := o.optBool(vm, "includeBinary", sig); ok {
		res.includeBinary = b
	}
}

func applySearchSecondArg(vm *goja.Runtime, ctx context.Context, arg1 goja.Value, sig, argLabel string, spec searchOptSpec, res *searchCallOpts) bool {
	if argLabel == "" {
		argLabel = "second argument"
	}
	if _, isArr := isJSArray(arg1); isArr {
		panic(vm.NewTypeError(sig + ": " + argLabel + ` must be a glob string, options object, or positive integer, not an array (use brace syntax like "{*.go,*.ts}")`))
	}
	if obj, ok := isJSPlainObject(arg1); ok {
		applySearchOptsObject(vm, ctx, obj, sig, spec, res)
		return false
	}
	if s, ok := asJSString(arg1); ok {
		if s != "" {
			res.globPat = s
			res.hasGlobArg = true
		}
		return true
	}
	if n, ok := asJSPositiveInt(arg1); ok {
		res.maxCount = n
		return false
	}
	panic(vm.NewTypeError(sig + ": " + argLabel + " must be a glob string, options object, or positive integer"))
}

func applySearchThirdArg(vm *goja.Runtime, ctx context.Context, arg2 goja.Value, sig, argLabel string, spec searchOptSpec, res *searchCallOpts) {
	if argLabel == "" {
		argLabel = "third argument"
	}
	if obj, ok := isJSPlainObject(arg2); ok {
		applySearchOptsObject(vm, ctx, obj, sig, spec, res)
		return
	}
	if n, ok := asJSPositiveInt(arg2); ok {
		res.maxCount = n
		return
	}
	panic(vm.NewTypeError(sig + ": " + argLabel + " must be an options object or positive integer"))
}

func parseSearchCallOpts(vm *goja.Runtime, ctx context.Context, args []goja.Value, sig string, defaultMax int, spec searchOptSpec) searchCallOpts {
	return parseSearchCallOptsWithLabels(vm, ctx, args, sig, defaultMax, spec, "second argument", "third argument")
}

func parseSearchCallOptsWithLabels(vm *goja.Runtime, ctx context.Context, args []goja.Value, sig string, defaultMax int, spec searchOptSpec, secondLabel, thirdLabel string) searchCallOpts {
	for i := 3; i < len(args); i++ {
		if !goja.IsUndefined(args[i]) && !goja.IsNull(args[i]) {
			panic(vm.NewTypeError(sig + " accepts at most 3 arguments (combine glob, limit, and other options into a single options object)"))
		}
	}
	res := searchCallOpts{
		globPat:  "**/*",
		maxCount: defaultMax,
		maxLines: 200,
	}
	secondAllowsThird := true
	if len(args) >= 2 && !goja.IsUndefined(args[1]) && !goja.IsNull(args[1]) {
		secondAllowsThird = applySearchSecondArg(vm, ctx, args[1], sig, secondLabel, spec, &res)
	}
	if len(args) >= 3 && !goja.IsUndefined(args[2]) && !goja.IsNull(args[2]) {
		if !secondAllowsThird {
			if thirdLabel == "" {
				thirdLabel = "third argument"
			}
			if secondLabel == "" {
				secondLabel = "second argument"
			}
			panic(vm.NewTypeError(sig + ": " + thirdLabel + " cannot be passed after a " + secondLabel + " options object or limit (combine options into one object)"))
		}
		applySearchThirdArg(vm, ctx, args[2], sig, thirdLabel, spec, &res)
	}
	return res
}

// parseSearchRegexAndOptsDeferred parses the pattern and search options while
// deferring regexp.Compile errors for string patterns until after options are
// parsed, so callers can detect swapped glob arguments (such as "*.go" or
// "pkg/**/*.go") before re-throwing the original invalid-regex GoError.
func parseSearchRegexAndOptsDeferred(vm *goja.Runtime, ctx context.Context, args []goja.Value, sig, regexLabel string, defaultMax int, spec searchOptSpec) (string, bool, *regexp.Regexp, error, searchCallOpts) {
	return parseSearchRegexAndOptsDeferredWithLabels(vm, ctx, args, sig, regexLabel, "second argument", "third argument", defaultMax, spec)
}

func parseSearchRegexAndOptsDeferredWithLabels(vm *goja.Runtime, ctx context.Context, args []goja.Value, sig, regexLabel, secondLabel, thirdLabel string, defaultMax int, spec searchOptSpec) (string, bool, *regexp.Regexp, error, searchCallOpts) {
	var arg0 goja.Value
	if len(args) > 0 {
		arg0 = args[0]
	}
	nullLabel, typeLabel := "argument 1", "first argument"
	if regexLabel != "" {
		nullLabel, typeLabel = regexLabel, regexLabel
	}
	if arg0 == nil || goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		panic(vm.NewTypeError(fmt.Sprintf("%s requires a string or RegExp as %s", sig, nullLabel)))
	}
	var rawPattern string
	var isRegExp bool
	if obj, ok := arg0.(*goja.Object); ok {
		if obj.ClassName() != "RegExp" {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string or RegExp", sig, typeLabel)))
		}
		isRegExp = true
		var re *regexp.Regexp
		if regexLabel == "" {
			rawPattern, re = parseRegexArg(vm, arg0, sig)
		} else {
			rawPattern, re = parseRegexArgWithLabel(vm, arg0, sig, regexLabel)
		}
		opts := parseSearchCallOptsWithLabels(vm, ctx, args, sig, defaultMax, spec, secondLabel, thirdLabel)
		_, re = applyRegexOptFlags(vm, rawPattern, re, opts.ignoreCase, opts.flags, sig)
		return rawPattern, true, re, nil, opts
	}
	if _, ok := arg0.Export().(string); !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string or RegExp", sig, typeLabel)))
	}
	rawPattern = arg0.String()
	re, compileErr := regexp.Compile(rawPattern)
	var regexErr error
	if compileErr != nil {
		regexErr = fmt.Errorf("%s invalid regex %q: %w", sig, rawPattern, compileErr)
	}
	opts := parseSearchCallOptsWithLabels(vm, ctx, args, sig, defaultMax, spec, secondLabel, thirdLabel)
	if regexErr == nil {
		_, re = applyRegexOptFlags(vm, rawPattern, re, opts.ignoreCase, opts.flags, sig)
	}
	return rawPattern, isRegExp, re, regexErr, opts
}

func (sb *sandbox) readEntryForScan(entry walkedFile, scratch []byte, skippedLarge *atomic.Int64) ([]byte, []byte, bool, error) {
	abs := entry.abs
	if !entry.verified || abs == "" {
		var err error
		abs, _, err = sb.resolvePath(entry.rel)
		if err != nil {
			return nil, scratch, false, nil
		}
	}
	if stagedData, ok := sb.staged[abs]; ok {
		if int64(len(stagedData)) > maxScanFileBytes {
			skippedLarge.Add(1)
			return nil, scratch, false, nil
		}
		if bytes.IndexByte(stagedData, 0) != -1 {
			return nil, scratch, false, nil
		}
		return stagedData, scratch, true, nil
	}
	data, _, isBinary, err := sb.readDiskFileForScanInto(abs, scratch, maxScanFileBytes)
	scratch = data
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			skippedLarge.Add(1)
		} else if errors.Is(err, errReadQuotaExceeded) {
			return nil, scratch, false, err
		}
		return nil, scratch, false, nil
	}
	if isBinary {
		return nil, scratch, false, nil
	}
	return data, scratch, true, nil
}

func (sb *sandbox) readEntryForDeferredFormat(entry walkedFile, scratch []byte) ([]byte, []byte, bool) {
	abs := entry.abs
	if !entry.verified || abs == "" {
		var err error
		abs, _, err = sb.resolvePath(entry.rel)
		if err != nil {
			return nil, scratch, false
		}
	}
	if stagedData, ok := sb.staged[abs]; ok {
		if int64(len(stagedData)) > maxScanFileBytes || bytes.IndexByte(stagedData, 0) != -1 {
			return nil, scratch, false
		}
		return stagedData, scratch, true
	}
	data, isBinary, err := sb.readDiskFileForDeferredFormatInto(abs, scratch, maxScanFileBytes)
	scratch = data
	if err != nil || isBinary {
		return nil, scratch, false
	}
	return data, scratch, true
}

func (sb *sandbox) scanEntriesParallel(entries []walkedFile, maxCount int, fn func(idx int, rel string, data []byte) int) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	var skippedLarge atomic.Int64
	err := runParallelScan(sb.ctx, len(entries), maxCount, func(idx int, scratch []byte) (int, []byte, error) {
		data, nextScratch, ok, stopErr := sb.readEntryForScan(entries[idx], scratch, &skippedLarge)
		if !ok || stopErr != nil {
			return 0, nextScratch, stopErr
		}
		return fn(idx, entries[idx].rel, data), nextScratch, nil
	})
	return int(skippedLarge.Load()), err
}

func (sb *sandbox) scanEntriesParallelWithSymbols(
	entries []walkedFile,
	maxCount int,
	fn func(idx int, rel string, data []byte, symScratch []symbolInfo) (int, []symbolInfo),
) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	var skippedLarge atomic.Int64
	err := runParallelScanWithSymbols(sb.ctx, len(entries), maxCount, func(idx int, scratch []byte, symScratch []symbolInfo) (int, []byte, []symbolInfo, error) {
		data, nextScratch, ok, stopErr := sb.readEntryForScan(entries[idx], scratch, &skippedLarge)
		if !ok || stopErr != nil {
			return 0, nextScratch, symScratch, stopErr
		}
		count, nextSymScratch := fn(idx, entries[idx].rel, data, symScratch)
		return count, nextScratch, nextSymScratch, nil
	})
	return int(skippedLarge.Load()), err
}

func (sb *sandbox) scanEntriesParallelUntil(entries []walkedFile, fn func(idx int, rel string, data []byte), onWaveComplete func(start, end int) bool) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	var skippedLarge atomic.Int64
	err := runParallelScanUntil(sb.ctx, len(entries), func(idx int, scratch []byte) ([]byte, error) {
		data, nextScratch, ok, stopErr := sb.readEntryForScan(entries[idx], scratch, &skippedLarge)
		if !ok || stopErr != nil {
			return nextScratch, stopErr
		}
		fn(idx, entries[idx].rel, data)
		return nextScratch, nil
	}, onWaveComplete)
	return int(skippedLarge.Load()), err
}

func extractBaseSymbolName(query string) string {
	s := strings.TrimSpace(query)
	if strings.HasPrefix(s, "(") {
		if idx := strings.LastIndex(s, ")."); idx >= 0 && idx+2 < len(s) {
			return strings.TrimSpace(s[idx+2:])
		}
	}
	prefix := s
	if p := strings.IndexByte(prefix, '('); p >= 0 {
		prefix = prefix[:p]
	}
	if idx := strings.LastIndexByte(prefix, '.'); idx >= 0 && idx+1 < len(s) {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}
