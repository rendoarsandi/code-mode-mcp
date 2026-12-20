package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

var (
	asyncAwaitSyntaxRe = regexp.MustCompile(`(?m)(^|[^\w$])(async\s+(function\b|\(|[A-Za-z_$][\w$]*\s*=>)|await\s+[^\s;])`)
	promiseComboRe     = regexp.MustCompile(`\bPromise\.(all|allSettled|race|any)\b`)
)

var hostReservedGlobals = map[string]bool{
	"fs":      true,
	"zip":     true,
	"git":     true,
	"sh":      true,
	"net":     true,
	"console": true,
	"out":     true,
	"session": true,
	"vars":    true,
	"files":   true,
	"print":   true,
	"log":     true,
	"preview": true,
	"$":       true,
}

var (
	baselineGlobalsOnce sync.Once
	baselineGlobalsMap  map[string]bool
)

func getBaselineJSGlobals() map[string]bool {
	baselineGlobalsOnce.Do(func() {
		vm := goja.New()
		keys := vm.GlobalObject().Keys()
		baselineGlobalsMap = make(map[string]bool, len(keys))
		for _, k := range keys {
			baselineGlobalsMap[k] = true
		}
	})
	return baselineGlobalsMap
}

func appendJSModeHint(code, errText string, readOnly, persistent bool) string {
	if persistent && strings.Contains(errText, "has already been declared") {
		errText += "\n[hint: persistent session keeps top-level let/const bindings across turns; use var for reusable names or pass resetSession: true]"
	}
	if strings.Contains(errText, "SyntaxError") {
		if asyncAwaitSyntaxRe.MatchString(code) || promiseComboRe.MatchString(code) {
			if readOnly {
				errText += "\n[hint: Goja runs synchronous ES6 (async/await inside async functions & Promise.all settle synchronously; no top-level await or timers). Wrap in (async function(){ ... })(), or use parallel fs.readMany(paths) / fs.grepMany(patterns, globOrDir).]"
			} else {
				errText += "\n[hint: Goja runs synchronous ES6 (async/await inside async functions & Promise.all settle synchronously; no top-level await or timers). Wrap in (async function(){ ... })(), or use parallel fs.readMany(paths), fs.grepMany(patterns, globOrDir), sh.parallel(cmds), or sh.checkAll(cmds).]"
			}
		} else if readOnly {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid top-level await, import/export, and check backtick/template escaping]"
		} else {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid top-level await, import/export, and check backtick/template escaping (or pass raw text via vars/files)]"
		}
	}
	return errText
}

func unwrapGojaPromiseResult(val goja.Value, readOnly bool) (unwrapped any, errText string, hasValue bool) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, "", false
	}
	p, ok := val.Export().(*goja.Promise)
	if !ok {
		return val.Export(), "", true
	}
	switch p.State() {
	case goja.PromiseStateFulfilled:
		resVal := p.Result()
		if resVal == nil || goja.IsUndefined(resVal) || goja.IsNull(resVal) {
			return nil, "", false
		}
		return resVal.Export(), "", true
	case goja.PromiseStateRejected:
		reason := formatJSVal(p.Result())
		if reason == "" {
			reason = "rejected Promise"
		}
		return nil, "Promise rejected: " + reason, false
	default:
		if readOnly {
			return "[pending Promise: Goja has no async event loop — use sync fs.readMany(paths) or fs.grepMany(patterns, globOrDir) instead]", "", true
		}
		return "[pending Promise: Goja has no async event loop — use sync fs.readMany(paths), fs.grepMany(patterns, globOrDir), sh.parallel(cmds), or sh.checkAll(cmds) instead]", "", true
	}
}

func collectSessionVars(vm *goja.Runtime) []map[string]any {
	base := getBaselineJSGlobals()
	globalObj := vm.GlobalObject()
	keys := globalObj.Keys()
	vars := []map[string]any{}
	for _, k := range keys {
		if base[k] || hostReservedGlobals[k] {
			continue
		}
		v := globalObj.Get(k)
		if v == nil || goja.IsUndefined(v) {
			continue
		}
		info := map[string]any{"name": k}
		if goja.IsNull(v) {
			info["type"] = "null"
			vars = append(vars, info)
			continue
		}
		if obj, ok := v.(*goja.Object); ok {
			switch obj.ClassName() {
			case "Array":
				info["type"] = "array"
				info["isArray"] = true
				if lv := obj.Get("length"); lv != nil && !goja.IsUndefined(lv) && !goja.IsNull(lv) {
					info["length"] = int(lv.ToInteger())
				}
			case "Function":
				info["type"] = "function"
			case "RegExp":
				info["type"] = "regexp"
			default:
				info["type"] = "object"
			}
		} else {
			switch v.Export().(type) {
			case string:
				info["type"] = "string"
				info["length"] = len(v.String())
			case bool:
				info["type"] = "boolean"
			case int64, int, float64:
				info["type"] = "number"
			default:
				info["type"] = "value"
			}
		}
		vars = append(vars, info)
	}
	slices.SortFunc(vars, func(a, b map[string]any) int {
		return strings.Compare(a["name"].(string), b["name"].(string))
	})
	return vars
}

func bindSessionAPIs(vm *goja.Runtime, getSB func() *sandbox) {
	_ = vm.Set("session", map[string]any{
		"id": func() string {
			return getSB().sessionID
		},
		"persistent": func() bool {
			return getSB().session != nil
		},
		"evalCount": func() int {
			if s := getSB().session; s != nil {
				return s.evalCount
			}
			return 0
		},
		"vars": func() goja.Value {
			return toJSArrayWithProps(vm, collectSessionVars(vm), nil)
		},
		"info": func() map[string]any {
			sb := getSB()
			evalCount := 0
			if sb.session != nil {
				evalCount = sb.session.evalCount
			}
			return map[string]any{
				"id":         sb.sessionID,
				"persistent": sb.session != nil,
				"evalCount":  evalCount,
				"cwd":        sb.root,
				"vars":       toJSArrayWithProps(vm, collectSessionVars(vm), nil),
			}
		},
	})
}

type readManySpec struct {
	path      string
	startLine int
	endLine   int
	hasStart  bool
	hasEnd    bool
	numbered  bool
}

type readManyResult struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	IsDir     bool   `json:"isDir,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Lines     int    `json:"lines,omitempty"`
	StartLine int    `json:"startLine,omitempty"`
	EndLine   int    `json:"endLine,omitempty"`
	Text      string `json:"text,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Error     string `json:"error,omitempty"`
}

func formatCompactNumberedLines(lines []string, startLine int) string {
	var b strings.Builder
	for i, ln := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d:%s", startLine+i, ln)
	}
	return b.String()
}

func readFileWithCap(sb *sandbox, abs string, maxBytes int64) ([]byte, int64, bool, error) {
	if data, ok := sb.staged[abs]; ok {
		size := int64(len(data))
		if size > maxBytes {
			return append([]byte(nil), trimUTF8Prefix(string(data), int(maxBytes))...), size, true, nil
		}
		return data, size, false, nil
	}
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, 0, false, err
	}
	defer f.Close()
	if info.IsDir() {
		return nil, 0, false, errors.New("path is a directory")
	}
	size := info.Size()
	want := min(size, maxBytes)
	if err := sb.chargeReadQuota(want); err != nil {
		return nil, size, false, err
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, size, false, err
	}
	truncated := int64(len(buf)) > maxBytes
	if truncated {
		buf = []byte(trimUTF8Prefix(string(buf[:maxBytes]), int(maxBytes)))
	}
	return buf, size, truncated, nil
}

type readManyOpts struct {
	defaultNumbered bool
	defaultStart    int
	defaultEnd      int
	defaultHasStart bool
	defaultHasEnd   bool
	optional        bool
	maxBytes        int64
}

func parseReadManyOpts(vm *goja.Runtime, args []goja.Value, sig string) readManyOpts {
	opts := readManyOpts{
		optional: true,
		maxBytes: int64(maxScanFileBytes),
	}
	if len(args) < 2 || goja.IsUndefined(args[1]) || goja.IsNull(args[1]) {
		return opts
	}
	optsObj, ok := args[1].(*goja.Object)
	if !ok {
		panic(vm.NewTypeError(sig + ": opts must be an object"))
	}
	o := jsOpts{optsObj}
	if b, ok := o.optBool("numbered"); ok {
		opts.defaultNumbered = b
	}
	if b, ok := o.optBool("optional"); ok {
		opts.optional = b
	}
	if v, ok := o.optPosInt("startLine"); ok {
		opts.defaultStart = v
		opts.defaultHasStart = true
	}
	if v, ok := o.optPosInt("endLine"); ok {
		opts.defaultEnd = v
		opts.defaultHasEnd = true
	}
	if v, ok := o.optPosInt("maxBytesPerFile"); ok {
		opts.maxBytes = min(int64(v), int64(maxScanFileBytes))
	}
	return opts
}

func parseReadManySpecs(vm *goja.Runtime, ctx context.Context, arrObj *goja.Object, n int, opts readManyOpts, sig string) []readManySpec {
	specs := make([]readManySpec, 0, n)
	for i := range n {
		checkJSLoopCtx(vm, ctx, i)
		item := arrObj.Get(fmt.Sprintf("%d", i))
		if item == nil || goja.IsUndefined(item) || goja.IsNull(item) {
			continue
		}
		spec := readManySpec{
			startLine: opts.defaultStart,
			endLine:   opts.defaultEnd,
			hasStart:  opts.defaultHasStart,
			hasEnd:    opts.defaultHasEnd,
			numbered:  opts.defaultNumbered,
		}
		if obj, ok := item.(*goja.Object); ok {
			o := jsOpts{obj}
			p, ok := o.optString("path")
			if !ok || strings.TrimSpace(p) == "" {
				panic(vm.NewTypeError(fmt.Sprintf("%s: item %d missing non-empty path", sig, i)))
			}
			spec.path = p
			if v, ok := o.optPosInt("startLine"); ok {
				spec.startLine = v
				spec.hasStart = true
			}
			if v, ok := o.optPosInt("endLine"); ok {
				spec.endLine = v
				spec.hasEnd = true
			}
			if b, ok := o.optBool("numbered"); ok {
				spec.numbered = b
			}
		} else {
			p := strings.TrimSpace(item.String())
			if p == "" {
				continue
			}
			spec.path = p
		}
		specs = append(specs, spec)
	}
	return specs
}

func readManyLineRange(sb *sandbox, abs, rel string, spec readManySpec) (readManyResult, error) {
	startLine := max(spec.startLine, 1)
	lines, err := sb.readFileLineRange(abs, startLine, spec.endLine, spec.hasEnd)
	if err != nil {
		return readManyResult{Path: rel, Exists: false, Error: err.Error()}, err
	}
	text := ""
	if len(lines) > 0 {
		if spec.numbered {
			text = formatCompactNumberedLines(lines, startLine)
		} else {
			text = strings.Join(lines, "\n")
		}
	}
	endLine := startLine + len(lines) - 1
	if len(lines) == 0 {
		endLine = startLine - 1
	}
	return readManyResult{
		Path:      rel,
		Exists:    true,
		Lines:     len(lines),
		StartLine: startLine,
		EndLine:   endLine,
		Text:      text,
	}, nil
}

func readManyFullFile(sb *sandbox, abs, rel string, spec readManySpec, maxBytes int64) (readManyResult, error) {
	data, size, truncated, err := readFileWithCap(sb, abs, maxBytes)
	if err != nil {
		return readManyResult{Path: rel, Exists: false, Error: err.Error()}, err
	}
	if bytes.IndexByte(data, 0) != -1 {
		return readManyResult{Path: rel, Exists: true, Size: size, Error: "binary file"}, nil
	}
	rawStr := string(data)
	lineCount := 0
	text := rawStr
	if rawStr != "" {
		lines := strings.Split(strings.ReplaceAll(rawStr, "\r\n", "\n"), "\n")
		if strings.HasSuffix(rawStr, "\n") && len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		lineCount = len(lines)
		if spec.numbered {
			text = formatCompactNumberedLines(lines, 1)
		}
	}
	return readManyResult{
		Path:      rel,
		Exists:    true,
		Size:      size,
		Lines:     lineCount,
		StartLine: 1,
		EndLine:   lineCount,
		Text:      text,
		Truncated: truncated,
	}, nil
}

func executeReadManySpec(sb *sandbox, spec readManySpec, opts readManyOpts) (res readManyResult, fatal error, ok bool) {
	abs, rel, err := sb.resolvePath(spec.path)
	if err != nil {
		res = readManyResult{Path: spec.path, Exists: false, Error: err.Error()}
		if !opts.optional {
			fatal = err
		}
		return res, fatal, false
	}
	if spec.hasStart || spec.hasEnd {
		res, err = readManyLineRange(sb, abs, rel, spec)
	} else {
		res, err = readManyFullFile(sb, abs, rel, spec, opts.maxBytes)
	}
	if err != nil {
		if errors.Is(err, errReadQuotaExceeded) || !opts.optional {
			fatal = err
		}
		return res, fatal, false
	}
	return res, nil, true
}

func fsReadMany(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.readMany(paths, opts?)"
	if len(call.Arguments) < 1 || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
		panic(vm.NewTypeError(sig + " requires an array of paths or {path, startLine?, endLine?, numbered?} objects"))
	}
	arrObj, ok := call.Arguments[0].(*goja.Object)
	if !ok {
		panic(vm.NewTypeError(sig + ": first argument must be an array"))
	}
	n := jsArrayLength(vm, arrObj, maxJSArrayLen, sig)
	opts := parseReadManyOpts(vm, call.Arguments, sig)
	specs := parseReadManySpecs(vm, sb.ctx, arrObj, n, opts, sig)

	if len(specs) == 0 {
		return toJSArrayWithProps(vm, []readManyResult{}, nil)
	}

	results := make([]readManyResult, len(specs))
	var fatalErr atomic.Value
	ctx, cancel := context.WithCancel(sb.ctx)
	defer cancel()

	runParallelWaves(ctx, len(specs), 0, func(_, idx int) int {
		if ctx.Err() != nil {
			return 0
		}
		res, err, ok := executeReadManySpec(sb, specs[idx], opts)
		results[idx] = res
		if err != nil {
			fatalErr.CompareAndSwap(nil, err)
			cancel()
		}
		if !ok {
			return 0
		}
		return 1
	})

	if v := fatalErr.Load(); v != nil {
		panic(vm.NewGoError(v.(error)))
	}
	return toJSArrayWithProps(vm, results, nil)
}

type grepManyHit struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type grepManyResult struct {
	Pattern           string        `json:"pattern"`
	Name              string        `json:"name,omitempty"`
	Count             int           `json:"count"`
	Truncated         bool          `json:"truncated,omitempty"`
	SkippedLargeFiles int           `json:"skippedLargeFiles,omitempty"`
	Hits              []grepManyHit `json:"hits"`
}

type grepManySpec struct {
	origIdx    int
	rawPattern string
	name       string
	matcher    grepMatcher
	globPat    string
	ignore     []string
	maxHits    int
}

func parseGrepManySpecs(vm *goja.Runtime, sb *sandbox, arrObj *goja.Object, n int, baseGlob string, baseOpts searchCallOpts, sig string) []grepManySpec {
	specs := make([]grepManySpec, 0, n)
	for i := range n {
		checkJSLoopCtx(vm, sb.ctx, i)
		item := arrObj.Get(fmt.Sprintf("%d", i))
		if item == nil || goja.IsUndefined(item) || goja.IsNull(item) {
			continue
		}
		spec := grepManySpec{
			origIdx: len(specs),
			globPat: baseGlob,
			ignore:  baseOpts.ignore,
			maxHits: baseOpts.maxCount,
		}
		if obj, ok := item.(*goja.Object); ok && obj.ClassName() != "RegExp" {
			o := jsOpts{obj}
			patVal, hasPat := o.get("pattern")
			if !hasPat || goja.IsUndefined(patVal) || goja.IsNull(patVal) {
				panic(vm.NewTypeError(fmt.Sprintf("%s: item %d missing pattern", sig, i)))
			}
			raw, re := parseRegexArg(vm, patVal, sig)
			spec.rawPattern = raw
			spec.matcher = newGrepMatcher(re)
			if name, ok := o.optString("name"); ok {
				spec.name = name
			}
			if g, ok := o.optString("glob"); ok && g != "" {
				spec.globPat = sb.expandSearchDirGlob(g)
			}
			if ig, ok := o.optStringSlice(vm, sb.ctx, "ignore", sig); ok {
				spec.ignore = ig
			}
			if mh, ok := o.optPosInt("maxHits"); ok {
				spec.maxHits = mh
			}
		} else {
			raw, re := parseRegexArg(vm, item, sig)
			spec.rawPattern = raw
			spec.matcher = newGrepMatcher(re)
		}
		specs = append(specs, spec)
	}
	return specs
}

// groupGrepManySpecs partitions specs sharing exact (globPat, ignore) so every
// file is walked and read once per group, preserving first-seen group order.
func groupGrepManySpecs(specs []grepManySpec) [][]grepManySpec {
	type groupKey struct {
		globPat string
		ignore  string
	}
	groupIdx := make(map[groupKey]int)
	groups := make([][]grepManySpec, 0)
	for _, spec := range specs {
		igSorted := slices.Clone(spec.ignore)
		slices.Sort(igSorted)
		gk := groupKey{globPat: spec.globPat, ignore: strings.Join(igSorted, "\x00")}
		idx, exists := groupIdx[gk]
		if !exists {
			idx = len(groups)
			groupIdx[gk] = idx
			groups = append(groups, nil)
		}
		groups[idx] = append(groups[idx], spec)
	}
	return groups
}

func runGrepManyGroup(sb *sandbox, grp []grepManySpec, results []grepManyResult) (totalHits int, anyTruncated bool, err error) {
	entries, _, err := sb.walkEntries(grp[0].globPat, 2000, grp[0].ignore)
	if err != nil {
		return 0, false, err
	}
	perPatternPerFile := make([][][]grepManyHit, len(grp))
	hitCounts := make([]atomic.Int64, len(grp))
	var fullPatterns atomic.Int64
	for pIdx := range grp {
		perPatternPerFile[pIdx] = make([][]grepManyHit, len(entries))
	}
	skippedLarge, err := sb.scanEntriesParallel(entries, 0, func(fileIdx int, rel string, data []byte) int {
		if int(fullPatterns.Load()) >= len(grp) {
			return 0
		}
		for pIdx, spec := range grp {
			capLimit := int64(spec.maxHits + 1)
			if hitCounts[pIdx].Load() >= capLimit {
				continue
			}
			var local []grepManyHit
			spec.matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
				trimmed := strings.TrimSpace(string(lineBytes))
				if len(trimmed) > 200 {
					trimmed = trimmed[:200] + "..."
				}
				local = append(local, grepManyHit{File: rel, Line: lineNum, Text: trimmed})
				return int64(len(local)) < capLimit
			})
			if len(local) > 0 {
				perPatternPerFile[pIdx][fileIdx] = local
				prev := hitCounts[pIdx].Add(int64(len(local)))
				if prev-int64(len(local)) < capLimit && prev >= capLimit {
					fullPatterns.Add(1)
				}
			}
		}
		return 1
	})
	if err != nil {
		return 0, false, err
	}
	for pIdx, spec := range grp {
		hits, trunc := flattenSearchResults(perPatternPerFile[pIdx], spec.maxHits)
		if hits == nil {
			hits = []grepManyHit{}
		}
		results[spec.origIdx] = grepManyResult{
			Pattern:           spec.rawPattern,
			Name:              spec.name,
			Count:             len(hits),
			Truncated:         trunc,
			SkippedLargeFiles: skippedLarge,
			Hits:              hits,
		}
		totalHits += len(hits)
		if trunc {
			anyTruncated = true
		}
	}
	return totalHits, anyTruncated, nil
}

func fsGrepMany(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grepMany(patterns, globOrDir?, opts?)"
	if len(call.Arguments) < 1 || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
		panic(vm.NewTypeError(sig + " requires an array of patterns"))
	}
	arrObj, ok := call.Arguments[0].(*goja.Object)
	if !ok {
		panic(vm.NewTypeError(sig + ": first argument must be an array"))
	}
	n := jsArrayLength(vm, arrObj, maxJSArrayLen, sig)
	if n == 0 {
		return toJSArrayWithProps(vm, []grepManyResult{}, map[string]any{"totalHits": 0, "truncated": false})
	}

	baseOpts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, 50, "maxHitsPerPattern", "maxHits", "max")
	baseGlob := sb.expandSearchDirGlob(baseOpts.globPat)
	specs := parseGrepManySpecs(vm, sb, arrObj, n, baseGlob, baseOpts, sig)

	if len(specs) == 0 {
		return toJSArrayWithProps(vm, []grepManyResult{}, map[string]any{"totalHits": 0, "truncated": false})
	}

	results := make([]grepManyResult, len(specs))
	totalHits := 0
	anyTruncated := false

	for _, grp := range groupGrepManySpecs(specs) {
		hits, trunc, err := runGrepManyGroup(sb, grp, results)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		totalHits += hits
		if trunc {
			anyTruncated = true
		}
	}

	return toJSArrayWithProps(vm, results, map[string]any{
		"totalHits": totalHits,
		"truncated": anyTruncated,
	})
}
