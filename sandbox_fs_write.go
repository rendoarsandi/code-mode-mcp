package main

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dop251/goja"

	"code-mode-mcp/internal/safepath"
)

func fsWrite(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.write(path, content)"
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.write is disabled in read-only mode (code_read)")))
	}
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	content := requireJSStringArg(vm, call, 1, sig, "content")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}
	if int64(len(content)) > sb.ledger.remainingWriteBytes() {
		panic(vm.NewGoError(writeQuotaExceededError()))
	}
	if err := sb.stageWriteResolved(abs, rel, []byte(content), nil, false); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.write(%q)", rel))
	return vm.ToValue(map[string]any{"written": !sb.dryRun, "dryRun": sb.dryRun, "file": rel, "bytes": len(content)})
}

func fsAppend(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.append(path, content)"
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.append is disabled in read-only mode (code_read)")))
	}
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	content := requireJSStringArg(vm, call, 1, sig, "content")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}
	_, wasStaged := sb.staged[abs]
	existing, err := sb.readFileBytes(abs)
	existed := true
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			panic(vm.NewGoError(err))
		}
		existed = false
		existing = nil
	}
	if len(content) == 0 && existed {
		return vm.ToValue(map[string]any{"ok": true, "changed": false, "written": false, "dryRun": sb.dryRun, "file": rel, "bytes": len(existing), "appended": 0})
	}
	existLen := int64(len(existing))
	addLen := int64(len(content))
	if addLen > math.MaxInt64-existLen {
		panic(vm.NewGoError(writeQuotaExceededError()))
	}
	outLen := existLen + addLen
	if outLen > sb.ledger.remainingWriteBytes() || outLen > int64(math.MaxInt) {
		panic(vm.NewGoError(writeQuotaExceededError()))
	}
	newBytes := make([]byte, int(outLen))
	n := copy(newBytes, existing)
	copy(newBytes[n:], content)
	hasOrig := !wasStaged && existed
	var orig []byte
	if hasOrig {
		orig = existing
	}
	if err := sb.stageWriteResolved(abs, rel, newBytes, orig, hasOrig); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.ledger.recordStep(fmt.Sprintf("fs.append(%q)", rel))
	return vm.ToValue(map[string]any{"ok": true, "changed": true, "written": !sb.dryRun, "dryRun": sb.dryRun, "file": rel, "bytes": len(newBytes), "appended": len(content)})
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

const fsEditRegExpHint = "use fs.grep to locate exact text or fs.editLines for line ranges"

func parseFSEditOpts(vm *goja.Runtime, v goja.Value, def fsEditOpts, sig string) fsEditOpts {
	return parseFSEditOptsWithSpec(vm, v, def, sig, false)
}

func parseFSEditOptsWithSpec(vm *goja.Runtime, v goja.Value, def fsEditOpts, sig string, allowSpecKeys bool) fsEditOpts {
	out := def
	o := optJSPlainObject(vm, v, sig, "opts")
	if o.obj == nil {
		return out
	}
	if allowSpecKeys {
		o.rejectUnknown(vm, sig, "target", "old", "find", "replacement", "new", "replace", "optional", "soft", "replaceAll", "all", "wholeWord", "expectCount", "maxReplacements")
	} else {
		o.rejectUnknown(vm, sig, "optional", "soft", "replaceAll", "all", "wholeWord", "expectCount", "maxReplacements")
	}
	if b, ok := o.optBool(vm, "optional", sig); ok {
		out.optional = b
	}
	if b, ok := o.optBool(vm, "soft", sig); ok {
		out.soft = b
	}
	if b, ok := o.optBoolAlias(vm, sig, "replaceAll", "all"); ok {
		out.replaceAll = b
	}
	if b, ok := o.optBool(vm, "wholeWord", sig); ok {
		out.wholeWord = b
	}
	if n, ok := o.optPosInt(vm, "expectCount", sig); ok {
		out.expectCount = n
	}
	if n, ok := o.optPosInt(vm, "maxReplacements", sig); ok {
		out.maxReplacements = n
	}
	return out
}

func parseFSEditSpecs(vm *goja.Runtime, sb *sandbox, rel string, call goja.FunctionCall, baseOpts fsEditOpts, fnName string) ([]fsEditSpec, bool) {
	arg1 := call.Arguments[1]
	if arg1 != nil && !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
		if obj, ok := arg1.(*goja.Object); ok {
			if obj.ClassName() == "Array" {
				var topOpts goja.Value
				if len(call.Arguments) >= 3 {
					topOpts = call.Arguments[2]
				}
				return parseFSMultiEditSpecs(vm, sb, obj, topOpts, baseOpts, fnName), true
			}
			if obj.ClassName() == "Object" {
				var topOpts goja.Value
				if len(call.Arguments) >= 3 {
					topOpts = call.Arguments[2]
				}
				def := parseFSEditOpts(vm, topOpts, baseOpts, fnName)
				return []fsEditSpec{parseSingleFSEditSpecObject(vm, arg1, def, fmt.Sprintf("%s(%q)", fnName, rel))}, false
			}
		}
	}

	if len(call.Arguments) < 3 {
		panic(vm.NewTypeError(fmt.Sprintf("%s(%q): expected %s(path, target, replacement, opts?) or %s(path, {target, replacement} | [{target, replacement}], opts?)", fnName, rel, fnName, fnName)))
	}
	if isJSNullish(call.Arguments[1]) || isJSNullish(call.Arguments[2]) {
		panic(vm.NewTypeError(fmt.Sprintf("%s(path, target, replacement, opts?) requires target and replacement", fnName)))
	}
	rejectJSRegExp(vm, call.Arguments[1], fnName, "target", fsEditRegExpHint)
	target := requireJSStringVal(vm, call.Arguments[1], fnName, "target")
	replacement := requireJSStringVal(vm, call.Arguments[2], fnName, "replacement")
	if target == "" {
		panic(vm.NewTypeError(fnName + " target cannot be empty"))
	}
	var optsVal goja.Value
	if len(call.Arguments) >= 4 {
		optsVal = call.Arguments[3]
	}
	return []fsEditSpec{{target: target, replacement: replacement, opts: parseFSEditOpts(vm, optsVal, baseOpts, fnName)}}, false
}

func parseSingleFSEditSpecObject(vm *goja.Runtime, itemVal goja.Value, def fsEditOpts, label string) fsEditSpec {
	itemObj, ok := isJSPlainObject(itemVal)
	if !ok {
		panic(vm.NewTypeError(label + " must be a plain object"))
	}
	o := jsOpts{itemObj}
	target, hasTarget := optJSOptsAlias(o, func(_ string, v goja.Value) string {
		rejectJSRegExp(vm, v, label, "target", fsEditRegExpHint)
		s := requireJSStringVal(vm, v, label, "target")
		if s == "" {
			panic(vm.NewTypeError(fmt.Sprintf("%s target cannot be empty", label)))
		}
		return s
	}, "target", "old", "find")
	replacement, hasReplacement := optJSOptsAlias(o, func(_ string, v goja.Value) string {
		return requireJSStringVal(vm, v, label, "replacement")
	}, "replacement", "new", "replace")
	if !hasTarget || !hasReplacement {
		panic(vm.NewTypeError(fmt.Sprintf("%s requires target and replacement", label)))
	}
	return fsEditSpec{
		target:      target,
		replacement: replacement,
		opts:        parseFSEditOptsWithSpec(vm, itemVal, def, label, true),
	}
}

func parseFSMultiEditSpecs(vm *goja.Runtime, sb *sandbox, obj *goja.Object, topOpts goja.Value, baseOpts fsEditOpts, fnName string) []fsEditSpec {
	def := parseFSEditOpts(vm, topOpts, baseOpts, fnName)
	n := jsArrayLength(vm, obj, maxJSArrayLen, fnName)
	if n == 0 {
		panic(vm.NewTypeError(fnName + " multi-edit array cannot be empty"))
	}
	specs := make([]fsEditSpec, 0, boundedSliceCap(n))
	for i := range n {
		checkJSLoopCtx(vm, sb.ctx, i)
		itemVal := obj.Get(strconv.Itoa(i))
		if _, ok := isJSPlainObject(itemVal); !ok {
			panic(vm.NewTypeError(fmt.Sprintf("%s edit[%d] must be a plain object", fnName, i)))
		}
		specs = append(specs, parseSingleFSEditSpecObject(vm, itemVal, def, fmt.Sprintf("%s edit[%d]", fnName, i)))
	}
	return specs
}

func previewFSEditTarget(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == '\n' || (r == '\r' && len(s) > 1 && s[1] == '\n') || !unicode.IsSpace(r) {
			break
		}
		s = s[size:]
	}
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r == '\n' || !unicode.IsSpace(r) {
			break
		}
		s = s[:len(s)-size]
	}
	if s == "" {
		return ""
	}

	const maxRunes = 40
	var b strings.Builder
	b.Grow(min(len(s)*2+3, maxRunes*utf8.UTFMax+3))
	runes := 0
	for i := 0; i < len(s); {
		if s[i] == '\n' || (s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n') {
			step := 1
			if s[i] == '\r' {
				step = 2
			}
			if runes == maxRunes {
				b.WriteString("...")
				return b.String()
			}
			b.WriteByte('\\')
			runes++
			if runes == maxRunes {
				b.WriteString("...")
				return b.String()
			}
			b.WriteByte('n')
			runes++
			i += step
			continue
		}
		if runes == maxRunes {
			b.WriteString("...")
			return b.String()
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		runes++
		i += size
	}
	return b.String()
}

func fsEditErrorPrefix(fnName string, isMulti bool, idx int) string {
	if fnName == "" {
		fnName = "fs.edit"
	}
	if isMulti {
		return fmt.Sprintf("%s: edit[%d] ", fnName, idx)
	}
	return fnName + ": "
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
	err  error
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

func applyFSEditSpec(curBytes []byte, rel string, idx int, sp fsEditSpec, isMulti bool, fnName string) ([]byte, int, bool, *fsEditFailure) {
	return applyFSEditSpecBounded(curBytes, rel, idx, sp, isMulti, fnName, maxWriteBytesPerExec)
}

func applyFSEditSpecBounded(curBytes []byte, rel string, idx int, sp fsEditSpec, isMulti bool, fnName string, maxBytes int64) ([]byte, int, bool, *fsEditFailure) {
	out, occ, _, applied, fail := applyFSEditSpecBoundedWithSpans(curBytes, rel, idx, sp, isMulti, fnName, maxBytes)
	return out, occ, applied, fail
}

func applyFSEditSpecBoundedWithSpans(curBytes []byte, rel string, idx int, sp fsEditSpec, isMulti bool, fnName string, maxBytes int64) ([]byte, int, [][2]int, bool, *fsEditFailure) {
	spans := findLiteralMatchesBytes(curBytes, []byte(sp.target), sp.opts.wholeWord)
	count := len(spans)
	if sp.opts.expectCount > 0 && count != sp.opts.expectCount {
		hint := ""
		if count == 0 {
			hint = findClosestLineHint(string(curBytes), sp.target)
		} else if count > 1 {
			hint = matchLineNumbersHint(curBytes, spans)
		}
		return curBytes, 0, nil, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  count,
			msg:  fmt.Sprintf("%starget %q expected %d occurrences in %s, found %d%s", fsEditErrorPrefix(fnName, isMulti, idx), previewFSEditTarget(sp.target), sp.opts.expectCount, rel, count, hint),
		}
	}
	if count == 0 {
		if sp.opts.optional {
			return curBytes, 0, nil, false, nil
		}
		hint := findClosestLineHint(string(curBytes), sp.target)
		return curBytes, 0, nil, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  0,
			msg:  fmt.Sprintf("%starget %q not found in %s%s (pass { optional: true } to ignore)", fsEditErrorPrefix(fnName, isMulti, idx), previewFSEditTarget(sp.target), rel, hint),
		}
	}
	if sp.opts.maxReplacements > 0 && count > sp.opts.maxReplacements {
		return curBytes, 0, nil, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  count,
			msg:  fmt.Sprintf("%starget %q matched %d times in %s%s, exceeds maxReplacements=%d", fsEditErrorPrefix(fnName, isMulti, idx), previewFSEditTarget(sp.target), count, rel, matchLineNumbersHint(curBytes, spans), sp.opts.maxReplacements),
		}
	}
	if count > 1 && !sp.opts.replaceAll && sp.opts.expectCount == 0 {
		return curBytes, 0, nil, false, &fsEditFailure{
			soft: sp.opts.soft,
			occ:  count,
			msg:  fmt.Sprintf("%starget %q matched %d times in %s%s (use fs.replaceAll(...), pass { replaceAll: true }, add surrounding context, or use fs.editLines)", fsEditErrorPrefix(fnName, isMulti, idx), previewFSEditTarget(sp.target), count, rel, matchLineNumbersHint(curBytes, spans)),
		}
	}
	var (
		out       []byte
		err       error
		occ       int
		usedSpans [][2]int
	)
	if sp.opts.replaceAll || sp.opts.expectCount > 0 {
		usedSpans = spans
		out, err = applySpanReplacementsBytes(curBytes, usedSpans, []byte(sp.replacement), maxBytes)
		occ = count
	} else {
		usedSpans = spans[:1]
		out, err = applySpanReplacementsBytes(curBytes, usedSpans, []byte(sp.replacement), maxBytes)
		occ = 1
	}
	if err != nil {
		return curBytes, 0, nil, false, &fsEditFailure{
			soft: false,
			msg:  err.Error(),
			err:  err,
		}
	}
	return out, occ, usedSpans, true, nil
}

func isIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$'
}

func findLiteralMatchesBytes(data, target []byte, wholeWord bool) [][2]int {
	if len(target) == 0 {
		return nil
	}
	var spans [][2]int
	pos := 0
	for pos <= len(data)-len(target) {
		idx := bytes.Index(data[pos:], target)
		if idx < 0 {
			break
		}
		start := pos + idx
		end := start + len(target)
		if wholeWord {
			if start > 0 {
				prevR, _ := utf8.DecodeLastRune(data[:start])
				if isIdentRune(prevR) {
					pos = start + 1
					continue
				}
			}
			if end < len(data) {
				nextR, _ := utf8.DecodeRune(data[end:])
				if isIdentRune(nextR) {
					pos = start + 1
					continue
				}
			}
		}
		spans = append(spans, [2]int{start, end})
		pos = end
	}
	return spans
}

func applySpanReplacementsBytes(data []byte, spans [][2]int, replacement []byte, maxBytes int64) ([]byte, error) {
	outLen := int64(len(data))
	repLen := int64(len(replacement))
	for _, sp := range spans {
		delta := repLen - int64(sp[1]-sp[0])
		if delta > 0 && outLen > math.MaxInt64-delta {
			return nil, writeQuotaExceededError()
		}
		if delta < 0 && outLen < math.MinInt64-delta {
			return nil, writeQuotaExceededError()
		}
		outLen += delta
	}
	if outLen < 0 || outLen > maxBytes || outLen > int64(math.MaxInt) {
		return nil, writeQuotaExceededError()
	}
	out := make([]byte, 0, int(outLen))
	last := 0
	for _, sp := range spans {
		out = append(out, data[last:sp[0]]...)
		out = append(out, replacement...)
		last = sp[1]
	}
	out = append(out, data[last:]...)
	return out, nil
}

func fsEdit(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	return fsEditWithDefaults(vm, sb, call, fsEditOpts{}, "fs.edit")
}

func fsReplaceAll(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) >= 1 && !isJSNullish(call.Arguments[0]) {
		if _, isArr := isJSArray(call.Arguments[0]); isArr {
			return fsReplaceAllMany(vm, sb, call)
		}
	}
	return fsEditWithDefaults(vm, sb, call, fsEditOpts{replaceAll: true}, "fs.replaceAll")
}

func fsReplaceAllMany(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const fnName = "fs.replaceAll"
	const sig = fnName + "(paths, target, replacement, opts?)"
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.replaceAll is disabled in read-only mode (code_read)")))
	}
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " or fs.replaceAll(paths, [{target, replacement}], opts?)"))
	}
	arrObj := requireJSArray(vm, call.Arguments[0], sig)
	n := jsArrayLength(vm, arrObj, maxJSArrayLen, sig)
	paths := make([]string, 0, n)
	seen := make(map[string]struct{}, n)
	for i := range n {
		checkJSLoopCtx(vm, sb.ctx, i)
		v := arrObj.Get(strconv.Itoa(i))
		p, ok := asJSString(v)
		if !ok || strings.TrimSpace(p) == "" {
			panic(vm.NewTypeError(fmt.Sprintf("%s: paths[%d] must be a non-empty string", sig, i)))
		}
		p = strings.TrimSpace(p)
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}

	specs, isMulti := parseFSEditSpecs(vm, sb, "<batch>", call, fsEditOpts{replaceAll: true, optional: true}, fnName)
	canFastSkip := true
	allOptional := true
	missingSoft := true
	for _, sp := range specs {
		if !sp.opts.optional || sp.opts.expectCount > 0 {
			canFastSkip = false
		}
		if !sp.opts.optional {
			allOptional = false
			if !sp.opts.soft {
				missingSoft = false
			}
		}
	}

	var targetBytes [][]byte
	if canFastSkip {
		targetBytes = make([][]byte, len(specs))
		for i, sp := range specs {
			targetBytes[i] = []byte(sp.target)
		}
	}

	type replaceAllCandidate struct {
		rawPath string
		abs     string
		rel     string
	}
	useOpenFirst := sb.canUseOpenFirst()
	candidates := make([]replaceAllCandidate, 0, len(paths))
	seenAbs := make(map[string]struct{}, len(paths))
	if useOpenFirst {
		// Pre-flight policy gate: validate lexical containment, deduplicate
		// lexical paths, and verify write permissions sequentially on the
		// coordinator goroutine before any worker opens files via openat2.
		for i, rawPath := range paths {
			checkJSLoopCtx(vm, sb.ctx, i)
			abs, rel, err := sb.resolveLexicalPath(rawPath)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if _, dup := seenAbs[abs]; dup {
				continue
			}
			seenAbs[abs] = struct{}{}
			if err := sb.checkWriteAllowed(abs, rel); err != nil {
				panic(vm.NewGoError(err))
			}
			candidates = append(candidates, replaceAllCandidate{rawPath: rawPath, abs: abs, rel: rel})
		}
	} else {
		type resolvedReplaceAllPath struct {
			abs string
			rel string
			err error
		}
		resolved := make([]resolvedReplaceAllPath, len(paths))
		runParallelWaves(sb.ctx, len(paths), 0, func(_, idx int) int {
			abs, rel, err := sb.resolvePath(paths[idx])
			resolved[idx] = resolvedReplaceAllPath{abs: abs, rel: rel, err: err}
			return 0
		})
		checkJSLoopCtx(vm, sb.ctx, 0)

		// Pre-flight policy gate: check first resolution error, deduplicate canonical
		// paths, and verify write permissions sequentially on the main goroutine
		// before any worker reads from disk.
		for i, r := range resolved {
			checkJSLoopCtx(vm, sb.ctx, i)
			if r.err != nil {
				panic(vm.NewGoError(r.err))
			}
			if _, dup := seenAbs[r.abs]; dup {
				continue
			}
			seenAbs[r.abs] = struct{}{}
			if err := sb.checkWriteAllowed(r.abs, r.rel); err != nil {
				panic(vm.NewGoError(err))
			}
			candidates = append(candidates, replaceAllCandidate{rawPath: paths[i], abs: r.abs, rel: r.rel})
		}
	}

	type replaceAllScanResult struct {
		changed       bool
		needsFallback bool
		verifiedOpen  bool
		curBytes      []byte
		origData      []byte
		hasOrig       bool
		fileOcc       int
		softErr       map[string]any
		fatalErr      error
	}
	initialBudget := sb.ledger.remainingWriteBytes()
	results := make([]replaceAllScanResult, len(candidates))
	var minFatalIdx atomic.Int64
	minFatalIdx.Store(math.MaxInt64)
	var hasFallback atomic.Bool
	recordFatal := func(idx int, err error) {
		results[idx].fatalErr = err
		for {
			cur := minFatalIdx.Load()
			if int64(idx) >= cur || minFatalIdx.CompareAndSwap(cur, int64(idx)) {
				break
			}
		}
	}
	applyCandidate := func(rel string, data []byte, wasStaged bool) replaceAllScanResult {
		if canFastSkip {
			anyMatch := false
			for _, tb := range targetBytes {
				if bytes.Contains(data, tb) {
					anyMatch = true
					break
				}
			}
			if !anyMatch {
				return replaceAllScanResult{}
			}
		}

		curBytes := data
		fileOcc := 0
		editsApplied := 0
		var fileFail *fsEditFailure
		for specIdx, sp := range specs {
			var occ int
			var applied bool
			curBytes, occ, applied, fileFail = applyFSEditSpecBounded(curBytes, rel, specIdx, sp, isMulti, fnName, initialBudget)
			if fileFail != nil {
				break
			}
			if applied {
				fileOcc += occ
				editsApplied++
			}
		}
		if fileFail != nil {
			if fileFail.err != nil {
				return replaceAllScanResult{fatalErr: fileFail.err}
			}
			if fileFail.soft {
				return replaceAllScanResult{softErr: map[string]any{"file": rel, "occurrences": fileFail.occ, "error": fileFail.msg}}
			}
			return replaceAllScanResult{fatalErr: errors.New(fileFail.msg)}
		}
		if editsApplied == 0 || bytes.Equal(curBytes, data) {
			return replaceAllScanResult{}
		}
		origData := data
		if !wasStaged {
			origData = make([]byte, len(data))
			copy(origData, data)
		}
		return replaceAllScanResult{
			changed:  true,
			curBytes: curBytes,
			origData: origData,
			hasOrig:  !wasStaged,
			fileOcc:  fileOcc,
		}
	}

	// Phase 1: scan approved candidates in parallel with per-worker pooled
	// buffers, stopping early once an earlier index records a fatal error and
	// cloning origData only for files that actually change.
	_ = runParallelScan(sb.ctx, len(candidates), 0, func(idx int, scratch []byte) (int, []byte, error) {
		if int64(idx) >= minFatalIdx.Load() {
			return 0, scratch, nil
		}
		cand := candidates[idx]
		stagedData, wasStaged := sb.staged[cand.abs]
		var data []byte
		nextScratch := scratch
		if wasStaged {
			data = stagedData
		} else {
			var err error
			nextScratch, err = sb.readDiskFileRawBoundedInto(cand.abs, scratch, 0)
			if err != nil {
				if useOpenFirst && safepath.IsOpenFirstFallbackErr(err) {
					results[idx].needsFallback = true
					hasFallback.Store(true)
					return 0, nextScratch, nil
				}
				if errors.Is(err, os.ErrNotExist) {
					if allOptional {
						return 0, nextScratch, nil
					}
					msg := fmt.Sprintf("%s: file not found: %s", fnName, cand.rel)
					if missingSoft {
						results[idx].softErr = map[string]any{"file": cand.rel, "occurrences": 0, "error": msg}
						return 0, nextScratch, nil
					}
					recordFatal(idx, errors.New(msg))
					return 0, nextScratch, nil
				}
				recordFatal(idx, err)
				return 0, nextScratch, nil
			}
			data = nextScratch
		}
		if int64(idx) >= minFatalIdx.Load() {
			return 0, nextScratch, nil
		}
		res := applyCandidate(cand.rel, data, wasStaged)
		res.verifiedOpen = true
		if res.fatalErr != nil {
			results[idx].verifiedOpen = true
			recordFatal(idx, res.fatalErr)
			return 0, nextScratch, nil
		}
		results[idx] = res
		if res.changed {
			return 1, nextScratch, nil
		}
		return 0, nextScratch, nil
	})
	checkJSLoopCtx(vm, sb.ctx, 0)

	// On the error path only, preserve exact pre-flight resolution and write-policy
	// error precedence over Phase 1 disk-read/edit errors (for example, an escaping
	// symlink or blocked Git metadata symlink later in the batch must still be
	// reported ahead of an earlier file's read-quota or target-not-found error).
	if useOpenFirst && minFatalIdx.Load() < math.MaxInt64 {
		for i := range candidates {
			if results[i].verifiedOpen {
				continue
			}
			canonAbs, canonRel, resolveErr := sb.resolvePath(candidates[i].rawPath)
			if resolveErr != nil {
				panic(vm.NewGoError(resolveErr))
			}
			if policyErr := sb.checkWriteAllowed(canonAbs, canonRel); policyErr != nil {
				panic(vm.NewGoError(policyErr))
			}
		}
	}

	type preparedReplaceAllEdit struct {
		abs      string
		rel      string
		curBytes []byte
		origData []byte
		hasOrig  bool
		fileOcc  int
	}
	prepared := make([]preparedReplaceAllEdit, 0, min(len(candidates), 16))
	var softErrs []map[string]any
	batchBudget := initialBudget
	var seenCanonical map[string]struct{}
	var fallbackScratch []byte
	if hasFallback.Load() {
		seenCanonical = make(map[string]struct{}, len(candidates))
	}

	// Merge scan results sequentially in input order on the main goroutine.
	for i := range results {
		cand := candidates[i]
		res := &results[i]
		effAbs, effRel := cand.abs, cand.rel
		if res.needsFallback {
			canonAbs, canonRel, resolveErr := sb.resolvePath(cand.rawPath)
			if resolveErr != nil {
				panic(vm.NewGoError(resolveErr))
			}
			if _, dup := seenCanonical[canonAbs]; dup {
				continue
			}
			if policyErr := sb.checkWriteAllowed(canonAbs, canonRel); policyErr != nil {
				panic(vm.NewGoError(policyErr))
			}
			seenCanonical[canonAbs] = struct{}{}
			effAbs, effRel = canonAbs, canonRel

			stagedData, wasStaged := sb.staged[canonAbs]
			var data []byte
			if wasStaged {
				data = stagedData
			} else {
				var err error
				fallbackScratch, err = sb.readDiskFileRawBoundedInto(canonAbs, fallbackScratch, 0)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						if allOptional {
							continue
						}
						msg := fmt.Sprintf("%s: file not found: %s", fnName, canonRel)
						if missingSoft {
							softErrs = append(softErrs, map[string]any{"file": canonRel, "occurrences": 0, "error": msg})
							continue
						}
						panic(vm.NewGoError(errors.New(msg)))
					}
					panic(vm.NewGoError(err))
				}
				data = fallbackScratch
			}
			*res = applyCandidate(canonRel, data, wasStaged)
		} else if seenCanonical != nil {
			if _, dup := seenCanonical[effAbs]; dup {
				continue
			}
			seenCanonical[effAbs] = struct{}{}
		}
		if res.fatalErr != nil {
			panic(vm.NewGoError(res.fatalErr))
		}
		if res.softErr != nil {
			softErrs = append(softErrs, res.softErr)
			continue
		}
		if !res.changed {
			continue
		}
		if int64(len(res.curBytes)) > batchBudget {
			panic(vm.NewGoError(writeQuotaExceededError()))
		}
		batchBudget -= int64(len(res.curBytes))
		prepared = append(prepared, preparedReplaceAllEdit{
			abs:      effAbs,
			rel:      effRel,
			curBytes: res.curBytes,
			origData: res.origData,
			hasOrig:  res.hasOrig,
			fileOcc:  res.fileOcc,
		})
	}

	// Phase 2: stage all validated edits.
	changedFiles := make([]map[string]any, 0, len(prepared))
	totalOcc := 0
	for _, edit := range prepared {
		if err := sb.stageWriteResolved(edit.abs, edit.rel, edit.curBytes, edit.origData, edit.hasOrig); err != nil {
			panic(vm.NewGoError(err))
		}
		totalOcc += edit.fileOcc
		changedFiles = append(changedFiles, map[string]any{
			"file":        edit.rel,
			"occurrences": edit.fileOcc,
		})
	}

	if len(changedFiles) > 0 {
		sb.ledger.recordStep(fmt.Sprintf("fs.replaceAll(%d files)", len(changedFiles)))
	}
	filesScanned := len(seenAbs)
	if seenCanonical != nil {
		filesScanned = len(seenCanonical)
	}
	out := map[string]any{
		"ok":               len(softErrs) == 0,
		"changed":          len(changedFiles) > 0,
		"dryRun":           sb.dryRun,
		"filesScanned":     filesScanned,
		"filesChanged":     len(changedFiles),
		"totalOccurrences": totalOcc,
		"files":            changedFiles,
	}
	if len(softErrs) > 0 {
		out["errors"] = softErrs
	}
	return vm.ToValue(out)
}

func fsEditWithDefaults(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall, baseOpts fsEditOpts, fnName string) goja.Value {
	sig := fnName + "(path, target, replacement, opts?)"
	if sb.readOnly {
		panic(vm.NewGoError(fmt.Errorf("%s is disabled in read-only mode (code_read)", fnName)))
	}
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(fmt.Sprintf("%s(path, target, replacement, opts?) or %s(path, [{target, replacement}], opts?)", fnName, fnName)))
	}
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}

	specs, isMulti := parseFSEditSpecs(vm, sb, rel, call, baseOpts, fnName)

	_, wasStaged := sb.staged[abs]
	data, err := sb.readFileBytes(abs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	curBytes := data
	totalOcc := 0
	editsApplied := 0

	remainingBudget := sb.ledger.remainingWriteBytes()
	for idx, sp := range specs {
		var occ int
		var applied bool
		var fail *fsEditFailure
		curBytes, occ, applied, fail = applyFSEditSpecBounded(curBytes, rel, idx, sp, isMulti, fnName, remainingBudget)
		if fail != nil {
			if fail.err != nil {
				panic(vm.NewGoError(fail.err))
			}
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
	sb.ledger.recordStep(fmt.Sprintf("%s(%q)", fnName, rel))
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
	const sig = "fs.editLines(path, startLine, endLine, replacement, opts?)"
	if sb.readOnly {
		panic(vm.NewGoError(errors.New("fs.editLines is disabled in read-only mode (code_read)")))
	}
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	if len(call.Arguments) < 4 {
		panic(vm.NewTypeError(sig + " requires 4 arguments"))
	}
	replacement := requireJSStringArg(vm, call, 3, sig, "replacement")
	abs, rel, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.checkWriteAllowed(abs, rel); err != nil {
		panic(vm.NewGoError(err))
	}
	startLine := requireJSPosInt(vm, call.Arguments[1], sig, "startLine")
	endLine := requireJSPosInt(vm, call.Arguments[2], sig, "endLine")
	if startLine > endLine {
		panic(vm.NewTypeError(fmt.Sprintf("%s: startLine (%d) cannot be greater than endLine (%d)", sig, startLine, endLine)))
	}

	expectStart := ""
	expectEnd := ""
	soft := false
	var optsVal goja.Value
	if len(call.Arguments) >= 5 {
		optsVal = call.Arguments[4]
	}
	if o := optJSPlainObject(vm, optsVal, sig, "opts"); o.obj != nil {
		o.rejectUnknown(vm, sig, "expectStart", "expectEnd", "soft", "optional")
		if s, ok := o.optString(vm, "expectStart", sig); ok {
			expectStart = s
		}
		if s, ok := o.optString(vm, "expectEnd", sig); ok {
			expectEnd = s
		}
		if b, ok := o.optBoolAlias(vm, sig, "soft", "optional"); ok {
			soft = b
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
	prefixSuffixLen := int64(spliceStart) + int64(len(data)-spliceEnd)
	repLen := int64(len(replacement))
	if repLen > math.MaxInt64-prefixSuffixLen {
		panic(vm.NewGoError(writeQuotaExceededError()))
	}
	outLen := prefixSuffixLen + repLen
	if outLen > sb.ledger.remainingWriteBytes() || outLen > int64(math.MaxInt) {
		panic(vm.NewGoError(writeQuotaExceededError()))
	}
	newBytes := make([]byte, int(outLen))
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

type appliedLineRange struct {
	origStart int
	origEnd   int
	delta     int
	editIdx   int
}

// mapCurrentLineToOrig maps a 1-based line number in pre-edit staged data back
// to its 1-based [origStart, origEnd] interval in original-file coordinates.
// ranges must be sorted by origStart and non-overlapping.
func mapCurrentLineToOrig(ranges []appliedLineRange, curLine int) (int, int) {
	cumDelta := 0
	for _, r := range ranges {
		curStart := r.origStart + cumDelta
		curEnd := r.origEnd + cumDelta + r.delta
		if curLine < curStart {
			orig := curLine - cumDelta
			return orig, orig
		}
		if curEnd >= curStart && curLine <= curEnd {
			return r.origStart, r.origEnd
		}
		cumDelta += r.delta
	}
	orig := curLine - cumDelta
	return orig, orig
}

// mergeAppliedLineRanges sorts ranges by origStart and merges overlapping entries
// by extending origEnd, summing delta values, and retaining the earliest editIdx.
func mergeAppliedLineRanges(ranges []appliedLineRange) []appliedLineRange {
	if len(ranges) <= 1 {
		return ranges
	}
	slices.SortFunc(ranges, func(a, b appliedLineRange) int {
		if a.origStart != b.origStart {
			if a.origStart < b.origStart {
				return -1
			}
			return 1
		}
		if a.origEnd != b.origEnd {
			if a.origEnd < b.origEnd {
				return -1
			}
			return 1
		}
		if a.editIdx < b.editIdx {
			return -1
		}
		if a.editIdx > b.editIdx {
			return 1
		}
		return 0
	})
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.origStart <= last.origEnd {
			if r.origEnd > last.origEnd {
				last.origEnd = r.origEnd
			}
			last.delta += r.delta
			if r.editIdx < last.editIdx {
				last.editIdx = r.editIdx
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

func stageRequestEdits(sb *sandbox, req ExecRequest, cfg execConfig, start time.Time) *ExecResult {
	if len(req.Edits) == 0 {
		return nil
	}
	fail := func(idx int, errMsg string) *ExecResult {
		rolledBack := sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0
		res := ExecResult{
			DryRun:               sb.dryRun,
			RolledBack:           rolledBack,
			CompletedBeforeError: sb.ledger.snapshotSteps(),
			SessionId:            cfg.sessionID,
			DurationMs:           time.Since(start).Milliseconds(),
			Error:                fmt.Sprintf("edits[%d]: %s", idx, errMsg),
			maxOut:               cfg.maxOut,
			resolvedCwd:          sb.root,
		}
		attachCommittedDiffs(sb, &res)
		return &res
	}

	var appliedRanges map[string][]appliedLineRange

	type preloadedEditFile struct {
		abs      string
		rel      string
		data     []byte
		err      error
		fallback bool
	}
	var (
		preloadByRaw map[string]*preloadedEditFile
	)
	if len(req.Edits) > 4 && sb.resolveHook == nil {
		type preloadTarget struct {
			abs string
			rel string
		}
		useOpenFirst := sb.canUseOpenFirst()
		rawToTargetIdx := make(map[string]int, len(req.Edits))
		absToTargetIdx := make(map[string]int, len(req.Edits))
		targets := make([]preloadTarget, 0, len(req.Edits))

		if useOpenFirst {
			seenRaw := make(map[string]struct{}, len(req.Edits))
			for _, ed := range req.Edits {
				if _, seen := seenRaw[ed.Path]; seen {
					continue
				}
				seenRaw[ed.Path] = struct{}{}
				abs, rel, err := sb.resolveLexicalPath(ed.Path)
				if err != nil {
					continue
				}
				if _, staged := sb.staged[abs]; staged {
					continue
				}
				if idx, ok := absToTargetIdx[abs]; ok {
					rawToTargetIdx[ed.Path] = idx
					continue
				}
				if err := sb.checkWriteAllowed(abs, rel); err != nil {
					continue
				}
				idx := len(targets)
				targets = append(targets, preloadTarget{abs: abs, rel: rel})
				absToTargetIdx[abs] = idx
				rawToTargetIdx[ed.Path] = idx
			}
		} else {
			uniqueRaws := make([]string, 0, len(req.Edits))
			seenRaw := make(map[string]struct{}, len(req.Edits))
			for _, ed := range req.Edits {
				if _, seen := seenRaw[ed.Path]; seen {
					continue
				}
				seenRaw[ed.Path] = struct{}{}
				uniqueRaws = append(uniqueRaws, ed.Path)
			}
			type resolvedEditPath struct {
				abs string
				rel string
				err error
			}
			resolvedPaths := make([]resolvedEditPath, len(uniqueRaws))
			runParallelWaves(sb.ctx, len(uniqueRaws), 0, func(_, idx int) int {
				abs, rel, err := sb.resolvePath(uniqueRaws[idx])
				resolvedPaths[idx] = resolvedEditPath{abs: abs, rel: rel, err: err}
				return 0
			})
			for i, r := range resolvedPaths {
				if r.err != nil {
					continue
				}
				if _, staged := sb.staged[r.abs]; staged {
					continue
				}
				if idx, ok := absToTargetIdx[r.abs]; ok {
					rawToTargetIdx[uniqueRaws[i]] = idx
					continue
				}
				if err := sb.checkWriteAllowed(r.abs, r.rel); err != nil {
					continue
				}
				idx := len(targets)
				targets = append(targets, preloadTarget{abs: r.abs, rel: r.rel})
				absToTargetIdx[r.abs] = idx
				rawToTargetIdx[uniqueRaws[i]] = idx
			}
		}

		if len(targets) > 0 {
			loaded := make([]preloadedEditFile, len(targets))
			_ = runParallelScan(sb.ctx, len(targets), 0, func(idx int, scratch []byte) (int, []byte, error) {
				t := targets[idx]
				data, err := sb.readDiskFileBounded(t.abs)
				if err != nil && useOpenFirst && safepath.IsOpenFirstFallbackErr(err) {
					loaded[idx] = preloadedEditFile{fallback: true}
					return 0, scratch, nil
				}
				loaded[idx] = preloadedEditFile{abs: t.abs, rel: t.rel, data: data, err: err}
				return 1, scratch, nil
			})
			preloadByRaw = make(map[string]*preloadedEditFile, len(rawToTargetIdx))
			for rawPath, idx := range rawToTargetIdx {
				if !loaded[idx].fallback {
					preloadByRaw[rawPath] = &loaded[idx]
				}
			}
		}
	}

	for i, ed := range req.Edits {
		if sb.ctx != nil && sb.ctx.Err() != nil {
			return fail(i, sb.ctx.Err().Error())
		}
		var (
			abs, rel  string
			err       error
			wasStaged bool
			data      []byte
		)
		if pre := preloadByRaw[ed.Path]; pre != nil {
			abs, rel = pre.abs, pre.rel
			if stagedData, ok := sb.staged[abs]; ok {
				wasStaged = true
				data = stagedData
			} else {
				data, err = pre.data, pre.err
			}
		} else {
			abs, rel, err = sb.resolvePath(ed.Path)
			if err != nil {
				return fail(i, err.Error())
			}
			if err := sb.checkWriteAllowed(abs, rel); err != nil {
				return fail(i, err.Error())
			}
			_, wasStaged = sb.staged[abs]
			data, err = sb.readFileBytes(abs)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && ed.Optional {
				continue
			}
			if ed.Soft {
				sb.ledger.recordStep(fmt.Sprintf("edits[%d] skipped(%q)", i, rel))
				continue
			}
			return fail(i, err.Error())
		}
		if ed.StartLine > 0 {
			softLineRange := ed.Soft || (ed.Optional && !ed.hasSoft)
			shift := 0
			var overlap *appliedLineRange
			for j := range appliedRanges[abs] {
				r := &appliedRanges[abs][j]
				if ed.StartLine <= r.origEnd && ed.EndLine >= r.origStart {
					overlap = r
					break
				}
				if r.origEnd < ed.StartLine {
					shift += r.delta
				}
			}
			if overlap != nil {
				msg := fmt.Sprintf("line range %d..%d for %s overlaps earlier edits[%d] (%d..%d)", ed.StartLine, ed.EndLine, rel, overlap.editIdx, overlap.origStart, overlap.origEnd)
				if softLineRange {
					sb.ledger.recordStep(fmt.Sprintf("edits[%d] skipped(%q)", i, rel))
					continue
				}
				return fail(i, msg)
			}
			effStart := ed.StartLine + shift
			effEnd := ed.EndLine + shift
			startOff, startEnd, endOff, endEnd, ok := findLineRangeBounds(data, effStart, effEnd)
			if !ok {
				totalLines := bytes.Count(data, []byte{'\n'}) + 1
				msg := fmt.Sprintf("invalid line range %d..%d for %s (%d lines)", ed.StartLine, ed.EndLine, rel, totalLines)
				if softLineRange {
					sb.ledger.recordStep(fmt.Sprintf("edits[%d] skipped(%q)", i, rel))
					continue
				}
				return fail(i, msg)
			}
			if ed.ExpectStart != "" && !bytes.Contains(data[startOff:startEnd], []byte(ed.ExpectStart)) {
				msg := fmt.Sprintf("line %d in %s does not contain expectStart %q (got %q)", ed.StartLine, rel, ed.ExpectStart, string(bytes.TrimSpace(data[startOff:startEnd])))
				if softLineRange {
					sb.ledger.recordStep(fmt.Sprintf("edits[%d] skipped(%q)", i, rel))
					continue
				}
				return fail(i, msg)
			}
			if ed.ExpectEnd != "" && !bytes.Contains(data[endOff:endEnd], []byte(ed.ExpectEnd)) {
				msg := fmt.Sprintf("line %d in %s does not contain expectEnd %q (got %q)", ed.EndLine, rel, ed.ExpectEnd, string(bytes.TrimSpace(data[endOff:endEnd])))
				if softLineRange {
					sb.ledger.recordStep(fmt.Sprintf("edits[%d] skipped(%q)", i, rel))
					continue
				}
				return fail(i, msg)
			}
			spliceStart, spliceEnd := startOff, endEnd
			if ed.Replacement == "" {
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
			if len(ed.Replacement) == spliceEnd-spliceStart && string(data[spliceStart:spliceEnd]) == ed.Replacement {
				continue
			}
			prefixSuffixLen := int64(spliceStart) + int64(len(data)-spliceEnd)
			repLen := int64(len(ed.Replacement))
			if repLen > math.MaxInt64-prefixSuffixLen {
				return fail(i, writeQuotaExceededError().Error())
			}
			outLen := prefixSuffixLen + repLen
			if outLen > sb.ledger.remainingWriteBytes() || outLen > int64(math.MaxInt) {
				return fail(i, writeQuotaExceededError().Error())
			}
			newBytes := make([]byte, int(outLen))
			n := copy(newBytes, data[:spliceStart])
			n += copy(newBytes[n:], ed.Replacement)
			copy(newBytes[n:], data[spliceEnd:])
			if err := sb.stageWriteResolved(abs, rel, newBytes, data, !wasStaged); err != nil {
				return fail(i, err.Error())
			}
			if appliedRanges == nil {
				appliedRanges = make(map[string][]appliedLineRange)
			}
			delta := strings.Count(ed.Replacement, "\n") - bytes.Count(data[spliceStart:spliceEnd], []byte{'\n'})
			appliedRanges[abs] = mergeAppliedLineRanges(append(appliedRanges[abs], appliedLineRange{
				origStart: ed.StartLine,
				origEnd:   ed.EndLine,
				delta:     delta,
				editIdx:   i,
			}))
			sb.ledger.recordStep(fmt.Sprintf("edits[%d](%q)", i, rel))
			continue
		}

		spec := fsEditSpec{
			target:      ed.Target,
			replacement: ed.Replacement,
			opts: fsEditOpts{
				optional:        ed.Optional,
				soft:            ed.Soft,
				replaceAll:      ed.ReplaceAll,
				wholeWord:       ed.WholeWord,
				expectCount:     ed.ExpectCount,
				maxReplacements: ed.MaxReplacements,
			},
		}
		newBytes, _, replacedSpans, applied, editFail := applyFSEditSpecBoundedWithSpans(data, rel, i, spec, true, "edits", sb.ledger.remainingWriteBytes())
		if editFail != nil {
			if editFail.err != nil {
				return fail(i, editFail.err.Error())
			}
			if editFail.soft {
				sb.ledger.recordStep(fmt.Sprintf("edits[%d] skipped(%q)", i, rel))
				continue
			}
			return fail(i, editFail.msg)
		}
		if !applied {
			continue
		}
		if err := sb.stageWriteResolved(abs, rel, newBytes, data, !wasStaged); err != nil {
			return fail(i, err.Error())
		}
		spanDelta := strings.Count(ed.Replacement, "\n") - strings.Count(ed.Target, "\n")
		if len(replacedSpans) > 0 {
			if appliedRanges == nil {
				appliedRanges = make(map[string][]appliedLineRange)
			}
			preRanges := appliedRanges[abs]
			additions := make([]appliedLineRange, 0, len(replacedSpans))
			prevByte := 0
			prevLine := 1
			repEndsWithNL := strings.HasSuffix(ed.Replacement, "\n")
			for _, sp := range replacedSpans {
				s, e := sp[0], sp[1]
				prevLine += bytes.Count(data[prevByte:s], []byte{'\n'})
				curStartLine := prevLine
				endByte := e
				if e > s && data[e-1] == '\n' && (repEndsWithNL || (ed.Replacement == "" && (s == 0 || data[s-1] == '\n'))) {
					endByte = e - 1
				}
				prevLine += bytes.Count(data[s:endByte], []byte{'\n'})
				curEndLine := prevLine
				prevByte = endByte

				origStart, _ := mapCurrentLineToOrig(preRanges, curStartLine)
				_, origEnd := mapCurrentLineToOrig(preRanges, curEndLine)
				additions = append(additions, appliedLineRange{
					origStart: origStart,
					origEnd:   origEnd,
					delta:     spanDelta,
					editIdx:   i,
				})
			}
			appliedRanges[abs] = mergeAppliedLineRanges(append(preRanges, additions...))
		}
		sb.ledger.recordStep(fmt.Sprintf("edits[%d](%q)", i, rel))
	}
	return nil
}
