package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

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

func intDigits(n int) int {
	if n < 0 {
		n = -n
	}
	d := 1
	for n >= 10 {
		n /= 10
		d++
	}
	return d
}

func trimUTF8PrefixBytes(b []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return b[:0]
	}
	if len(b) <= maxBytes {
		return b
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return b[:cut]
}

func countLinesBytes(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func formatCompactNumberedBytes(data []byte, startLine int) (string, int) {
	if len(data) == 0 {
		return "", 0
	}
	lineCount := countLinesBytes(data)
	prefixEst := intDigits(startLine+lineCount-1) + 1
	var b strings.Builder
	b.Grow(len(data) + lineCount*prefixEst)
	var numBuf [20]byte
	lineNo := startLine
	rem := data
	for len(rem) > 0 {
		if lineNo > startLine {
			b.WriteByte('\n')
		}
		idx := bytes.IndexByte(rem, '\n')
		var line []byte
		if idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
		} else {
			line = rem
			rem = nil
		}
		b.Write(strconv.AppendInt(numBuf[:0], int64(lineNo), 10))
		b.WriteByte(':')
		b.Write(line)
		lineNo++
	}
	return b.String(), lineNo - startLine
}

func formatCompactNumberedLines(lines []string, startLine int) string {
	if len(lines) == 0 {
		return ""
	}
	total := len(lines) - 1
	prefixEst := intDigits(startLine+len(lines)-1) + 1
	for _, ln := range lines {
		total += len(ln) + prefixEst
	}
	var b strings.Builder
	b.Grow(total)
	var numBuf [20]byte
	for i, ln := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.Write(strconv.AppendInt(numBuf[:0], int64(startLine+i), 10))
		b.WriteByte(':')
		b.WriteString(ln)
	}
	return b.String()
}

func readFileWithCap(sb *sandbox, abs string, maxBytes int64) ([]byte, int64, bool, bool, error) {
	maxBytes = max(maxBytes, 0)
	if data, ok := sb.staged[abs]; ok {
		size := int64(len(data))
		if size > maxBytes {
			if bytes.IndexByte(data[:maxBytes], 0) != -1 {
				return nil, size, false, true, nil
			}
			return trimUTF8PrefixBytes(data, int(maxBytes)), size, true, false, nil
		}
		if bytes.IndexByte(data, 0) != -1 {
			return nil, size, false, true, nil
		}
		return data, size, false, false, nil
	}
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, 0, false, false, err
	}
	defer f.Close()
	if info.IsDir() {
		return nil, 0, false, false, errors.New("path is a directory")
	}
	size := info.Size()
	if maxBytes == 0 {
		return nil, size, size > 0, false, nil
	}
	remaining := sb.remainingReadQuota()
	want := min(size, maxBytes)
	if remaining < want {
		return nil, size, false, false, readQuotaExceededError()
	}
	buf, bytesRead, isBinary, exceeded, err := readRegularForScanInto(f, nil, maxBytes, size, true)
	charge := min(bytesRead, maxBytes)
	if qErr := sb.chargeReadQuota(charge); qErr != nil {
		return nil, size, false, false, qErr
	}
	if err != nil {
		return nil, size, false, false, err
	}
	if isBinary {
		return nil, size, false, true, nil
	}
	if exceeded {
		return trimUTF8PrefixBytes(buf, int(maxBytes)), size, true, false, nil
	}
	return buf, size, false, false, nil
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
		item := arrObj.Get(strconv.Itoa(i))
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
	data, size, truncated, isBinary, err := readFileWithCap(sb, abs, maxBytes)
	if err != nil {
		return readManyResult{Path: rel, Exists: false, Error: err.Error()}, err
	}
	if isBinary {
		return readManyResult{Path: rel, Exists: true, Size: size, Error: "binary file"}, nil
	}
	lineCount := 0
	text := ""
	if len(data) > 0 {
		if spec.numbered {
			text, lineCount = formatCompactNumberedBytes(data, 1)
		} else {
			lineCount = countLinesBytes(data)
			text = string(data)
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
		item := arrObj.Get(strconv.Itoa(i))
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
	for pIdx := range grp {
		perPatternPerFile[pIdx] = make([][]grepManyHit, len(entries))
	}
	hitCounts := make([]int, len(grp))
	saturated := make([]bool, len(grp))
	saturatedCount := 0
	skippedLarge, err := sb.scanEntriesParallelUntil(entries, func(fileIdx int, rel string, data []byte) {
		for pIdx, spec := range grp {
			if saturated[pIdx] {
				continue
			}
			capLimit := spec.maxHits + 1
			var local []grepManyHit
			spec.matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
				trimmed := strings.TrimSpace(string(lineBytes))
				if len(trimmed) > 200 {
					trimmed = trimmed[:200] + "..."
				}
				local = append(local, grepManyHit{File: rel, Line: lineNum, Text: trimmed})
				return len(local) < capLimit
			})
			if len(local) > 0 {
				perPatternPerFile[pIdx][fileIdx] = local
			}
		}
	}, func(start, end int) bool {
		for pIdx, spec := range grp {
			if saturated[pIdx] {
				continue
			}
			capLimit := spec.maxHits + 1
			for fileIdx := start; fileIdx < end; fileIdx++ {
				hitCounts[pIdx] += len(perPatternPerFile[pIdx][fileIdx])
			}
			if hitCounts[pIdx] >= capLimit {
				saturated[pIdx] = true
				saturatedCount++
			}
		}
		return saturatedCount >= len(grp)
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
