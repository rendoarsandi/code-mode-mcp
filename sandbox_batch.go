package main

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/dop251/goja"

	"code-mode-mcp/internal/safepath"
)

var (
	asyncAwaitSyntaxRe       = regexp.MustCompile(`(?m)(^|[^\w$])(async\s+(function\b|\(|[A-Za-z_$][\w$]*\s*=>)|await\s+[^\s;])`)
	promiseComboRe           = regexp.MustCompile(`\bPromise\.(all|allSettled|race|any)\b`)
	missingMemberTypeErrRe   = regexp.MustCompile(`TypeError: Object has no member '([^']+)'`)
	readPropOfUndefTypeErrRe = regexp.MustCompile(`TypeError: Cannot read property '([^']+)' of undefined`)
	dollarInvokeRe           = regexp.MustCompile("(^|[^\\w$.])\\$\\s*(\\(|`)")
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

func isJSModeIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func skipASCIIWhitespace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

// codeReferencesMember checks whether JS source code contains a member access
// on a standalone identifier obj (e.g. fs.write, fs?.write, fs["write"], sh.$).
func codeReferencesMember(code, obj, member string) bool {
	if obj == "" || member == "" {
		return false
	}
	for start := 0; start < len(code); {
		idx := strings.Index(code[start:], obj)
		if idx < 0 {
			return false
		}
		pos := start + idx
		start = pos + 1
		if pos > 0 && (isJSModeIdentByte(code[pos-1]) || code[pos-1] == '.') {
			continue
		}
		i := skipASCIIWhitespace(code, pos+len(obj))
		if i >= len(code) {
			return false
		}
		if code[i] == '.' || (code[i] == '?' && i+1 < len(code) && code[i+1] == '.') {
			if code[i] == '?' {
				i += 2
			} else {
				i++
			}
			i = skipASCIIWhitespace(code, i)
			if strings.HasPrefix(code[i:], member) {
				end := i + len(member)
				if end == len(code) || !isJSModeIdentByte(code[end]) {
					return true
				}
			}
			continue
		}
		if code[i] == '[' {
			i = skipASCIIWhitespace(code, i+1)
			if i >= len(code) || (code[i] != '\'' && code[i] != '"') {
				continue
			}
			quote := code[i]
			i++
			if !strings.HasPrefix(code[i:], member) {
				continue
			}
			i += len(member)
			if i >= len(code) || code[i] != quote {
				continue
			}
			i = skipASCIIWhitespace(code, i+1)
			if i < len(code) && code[i] == ']' {
				return true
			}
		}
	}
	return false
}

type jsModeHintContext struct {
	readOnly   bool
	allowShell bool
	dryRun     bool
	persistent bool
	netEnabled bool
}

var readLinesArrayMethods = map[string]bool{
	"join":    true,
	"map":     true,
	"filter":  true,
	"forEach": true,
	"flatMap": true,
	"reduce":  true,
	"find":    true,
	"some":    true,
	"every":   true,
	"reverse": true,
	"pop":     true,
	"push":    true,
	"shift":   true,
	"unshift": true,
	"splice":  true,
}

func appendJSModeHint(code, errText string, ctx jsModeHintContext) string {
	if strings.Contains(errText, "has already been declared") {
		return errText
	} else if strings.Contains(errText, "SyntaxError") {
		if asyncAwaitSyntaxRe.MatchString(code) || promiseComboRe.MatchString(code) {
			if ctx.readOnly {
				errText += "\n[hint: Goja runs synchronous ES6 (async/await inside async functions & Promise.all settle synchronously; no top-level await or timers). Wrap in (async function(){ ... })(), or use parallel fs.readMany(paths) / fs.grepMany(patterns, globOrDir).]"
			} else {
				errText += "\n[hint: Goja runs synchronous ES6 (async/await inside async functions & Promise.all settle synchronously; no top-level await or timers). Wrap in (async function(){ ... })(), or use parallel fs.readMany(paths), fs.grepMany(patterns, globOrDir), sh.parallel(cmds), or sh.checkAll(cmds).]"
			}
		} else if ctx.readOnly {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid top-level await, import/export, and check backtick/template escaping]"
		} else {
			errText += "\n[hint: Goja runs synchronous ES6 — avoid top-level await/import/export and JS template literals for Go/backtick text; pass raw text via files: [{path,content}] or vars + fs.write]"
		}
	}
	if strings.Contains(errText, "TypeError") {
		if !ctx.netEnabled {
			if m := readPropOfUndefTypeErrRe.FindStringSubmatch(errText); len(m) == 2 && m[1] == "fetch" && codeReferencesMember(code, "net", "fetch") {
				errText += "\n[hint: net.fetch is disabled; start server with -allow-fetch and -fetch-allow-hosts (or CODE_MODE_ALLOW_FETCH=1 and CODE_MODE_FETCH_ALLOW_HOSTS)]"
				return errText
			}
		}
		if ctx.readOnly {
			if m := missingMemberTypeErrRe.FindStringSubmatch(errText); len(m) == 2 && fsWriteOnlyMethods[m[1]] && codeReferencesMember(code, "fs", m[1]) {
				errText += fmt.Sprintf("\n[hint: fs.%s is unavailable in read-only code_read; use code_exec for file edits/writes]", m[1])
			} else if m := readPropOfUndefTypeErrRe.FindStringSubmatch(errText); len(m) == 2 {
				if _, ok := shDescriptor.methods[m[1]]; ok && codeReferencesMember(code, "sh", m[1]) {
					errText += "\n[hint: code_read omits sh and $ (read-only); use code_exec with allowShell: true for shell commands]"
				}
			} else if strings.Contains(errText, "TypeError: Value is not an object: undefined") && dollarInvokeRe.MatchString(code) {
				errText += "\n[hint: code_read omits sh and $ (read-only); use code_exec with allowShell: true for shell commands]"
			}
		} else if ctx.dryRun {
			if strings.Contains(errText, "TypeError: Value is not an object: undefined") && dollarInvokeRe.MatchString(code) {
				errText += "\n[hint: $ is disabled in dry-run mode (dryRun: true); pass dryRun: false with allowShell: true to run shell commands]"
			}
		} else if !ctx.allowShell {
			if strings.Contains(errText, "TypeError: Value is not an object: undefined") && dollarInvokeRe.MatchString(code) {
				errText += "\n[hint: $ is unavailable when allowShell is false; pass allowShell: true to code_exec]"
			}
		}
		if !strings.Contains(errText, "[hint:") {
			if m := missingMemberTypeErrRe.FindStringSubmatch(errText); len(m) == 2 && readLinesArrayMethods[m[1]] && codeReferencesMember(code, "fs", "readLines") {
				errText += "\n[hint: fs.readLines returns a numbered string, not an array; use .split(\"\\n\") for line arrays]"
			}
		}
	}
	return errText
}

func unwrapGojaPromiseResult(val goja.Value, readOnly bool) (unwrapped any, errText string, hasValue bool) {
	return unwrapGojaPromiseResultWithVM(nil, val, readOnly)
}

func unwrapGojaPromiseResultWithVM(vm *goja.Runtime, val goja.Value, readOnly bool) (unwrapped any, errText string, hasValue bool) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, "", false
	}
	if err := tryGoja(vm, func() {
		exported := val.Export()
		p, ok := exported.(*goja.Promise)
		if !ok {
			unwrapped = exported
			hasValue = true
			return
		}
		switch p.State() {
		case goja.PromiseStateFulfilled:
			resVal := p.Result()
			if resVal == nil || goja.IsUndefined(resVal) || goja.IsNull(resVal) {
				return
			}
			unwrapped = resVal.Export()
			hasValue = true
		case goja.PromiseStateRejected:
			reason := formatJSVal(p.Result())
			if reason == "" {
				reason = "rejected Promise"
			}
			errText = "Promise rejected: " + reason
		default:
			if readOnly {
				unwrapped = "[pending Promise: Goja has no async event loop — use sync fs.readMany(paths) or fs.grepMany(patterns, globOrDir) instead]"
			} else {
				unwrapped = "[pending Promise: Goja has no async event loop — use sync fs.readMany(paths), fs.grepMany(patterns, globOrDir), sh.parallel(cmds), or sh.checkAll(cmds) instead]"
			}
			hasValue = true
		}
	}); err != nil {
		return nil, err.Error(), false
	}
	return unwrapped, errText, hasValue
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

var sessionDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"id", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return vm.ToValue(getSB().sessionID)
	}},
	hostAPIMethodEntry{"persistent", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return vm.ToValue(getSB().session != nil)
	}},
	hostAPIMethodEntry{"evalCount", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		if s := getSB().session; s != nil {
			return vm.ToValue(s.evalCount)
		}
		return vm.ToValue(0)
	}},
	hostAPIMethodEntry{"vars", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return toJSArrayWithProps(vm, collectSessionVars(vm), nil)
	}},
	hostAPIMethodEntry{"info", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		evalCount := 0
		if sb.session != nil {
			evalCount = sb.session.evalCount
		}
		return vm.ToValue(map[string]any{
			"id":         sb.sessionID,
			"persistent": sb.session != nil,
			"evalCount":  evalCount,
			"cwd":        sb.root,
			"vars":       toJSArrayWithProps(vm, collectSessionVars(vm), nil),
		})
	}},
)

func bindSessionAPIs(vm *goja.Runtime, getSB func() *sandbox) {
	_ = vm.Set("session", newLazyHostAPI(vm, getSB, sessionDescriptor))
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

// linePrefixCounter formats right-aligned "\n<digits>:" prefixes in place on the stack,
// avoiding per-line strconv.AppendInt calls for non-negative line numbers.
type linePrefixCounter struct {
	buf  [24]byte // right-aligned: buf[pos:] == "\n<digits>:", first line uses buf[pos+1:]
	pos  int      // index of leading '\n'
	line int      // current line number
}

func newLinePrefixCounter(startLine int) linePrefixCounter {
	var c linePrefixCounter
	c.line = startLine
	if startLine >= 0 {
		c.setNonNegative(startLine)
	}
	return c
}

func (c *linePrefixCounter) setNonNegative(n int) {
	i := len(c.buf) - 1
	c.buf[i] = ':'
	if n == 0 {
		i--
		c.buf[i] = '0'
	} else {
		for n > 0 {
			i--
			c.buf[i] = byte('0' + n%10)
			n /= 10
		}
	}
	i--
	c.buf[i] = '\n'
	c.pos = i
}

func (c *linePrefixCounter) appendPrefix(out []byte, first bool) []byte {
	if c.line < 0 {
		return c.appendNegativePrefix(out, first)
	}
	if first {
		return append(out, c.buf[c.pos+1:]...)
	}
	return append(out, c.buf[c.pos:]...)
}

//go:noinline
func (c *linePrefixCounter) appendNegativePrefix(out []byte, first bool) []byte {
	if !first {
		out = append(out, '\n')
	}
	out = strconv.AppendInt(out, int64(c.line), 10)
	return append(out, ':')
}

func (c *linePrefixCounter) next() {
	c.line++
	if c.line > 0 && c.buf[len(c.buf)-2] < '9' {
		c.buf[len(c.buf)-2]++
		return
	}
	c.nextSlow()
}

//go:noinline
func (c *linePrefixCounter) nextSlow() {
	if c.line <= 0 {
		if c.line == 0 {
			c.setNonNegative(0)
		}
		return
	}
	for i := len(c.buf) - 2; i > c.pos; i-- {
		if c.buf[i] < '9' {
			c.buf[i]++
			return
		}
		c.buf[i] = '0'
	}
	c.buf[c.pos] = '1'
	c.pos--
	c.buf[c.pos] = '\n'
}

func formatCompactNumberedBytes(data []byte, startLine int) (string, int) {
	if len(data) == 0 {
		return "", 0
	}
	estLines := countLinesBytes(data)
	prefixEst := max(intDigits(startLine), intDigits(startLine+estLines-1)) + 1
	if startLine < 0 {
		prefixEst++
	}
	out := make([]byte, 0, len(data)+estLines*prefixEst)
	counter := newLinePrefixCounter(startLine)
	lineCount := 0
	rem := data
	for len(rem) > 0 {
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
		out = counter.appendPrefix(out, lineCount == 0)
		out = append(out, line...)
		counter.next()
		lineCount++
	}
	return unsafe.String(unsafe.SliceData(out), len(out)), lineCount
}

func formatCompactNumberedLines(lines []string, startLine int) string {
	if len(lines) == 0 {
		return ""
	}
	total := len(lines) - 1
	prefixEst := max(intDigits(startLine), intDigits(startLine+len(lines)-1)) + 1
	if startLine < 0 {
		prefixEst++
	}
	for _, ln := range lines {
		total += len(ln) + prefixEst
	}
	out := make([]byte, 0, total)
	counter := newLinePrefixCounter(startLine)
	for i, ln := range lines {
		out = counter.appendPrefix(out, i == 0)
		out = append(out, ln...)
		counter.next()
	}
	return unsafe.String(unsafe.SliceData(out), len(out))
}

func readFileWithCapInto(sb *sandbox, abs string, dst []byte, maxBytes int64) ([]byte, []byte, int64, bool, bool, error) {
	data, nextDst, _, size, truncated, isBinary, err := readFileWithCap(sb, abs, dst, maxBytes)
	return data, nextDst, size, truncated, isBinary, err
}

func readFileWithCap(sb *sandbox, abs string, dst []byte, maxBytes int64) (data []byte, nextDst []byte, owned bool, size int64, truncated bool, isBinary bool, err error) {
	maxBytes = max(maxBytes, 0)
	if staged, ok := sb.staged[abs]; ok {
		size = int64(len(staged))
		if size > maxBytes {
			if bytes.IndexByte(staged[:maxBytes], 0) != -1 {
				return nil, dst, false, size, false, true, nil
			}
			return trimUTF8PrefixBytes(staged, int(maxBytes)), dst, false, size, true, false, nil
		}
		if bytes.IndexByte(staged, 0) != -1 {
			return nil, dst, false, size, false, true, nil
		}
		return staged, dst, false, size, false, false, nil
	}
	var rf safepath.RegularFile
	if err = sb.openRegularFileRawInto(abs, &rf); err != nil {
		return nil, dst, false, 0, false, false, err
	}
	defer rf.Close()
	size = rf.Size()
	if maxBytes == 0 {
		return nil, dst, false, size, size > 0, false, nil
	}
	remaining := sb.remainingReadQuota()
	want := min(size, maxBytes)
	if remaining < want {
		return nil, dst, false, size, false, false, readQuotaExceededError()
	}
	// When dst == nil, readRegularFileForScanInto allocates a fresh, non-pooled
	// slice that is safe for zero-copy unsafe.String conversion if never
	// returned to a worker scratch pool.
	freshOwned := dst == nil
	buf, bytesRead, isBinary, exceeded, err := readRegularFileForScanInto(&rf, dst[:0], maxBytes, size, true, true)
	charge := min(bytesRead, maxBytes)
	if qErr := sb.chargeReadQuota(charge); qErr != nil {
		return nil, buf, false, size, false, false, qErr
	}
	if err != nil {
		return nil, buf, false, size, false, false, err
	}
	if isBinary {
		return nil, buf, false, size, false, true, nil
	}
	if exceeded {
		return trimUTF8PrefixBytes(buf, int(maxBytes)), buf, freshOwned, size, true, false, nil
	}
	return buf, buf, freshOwned, size, false, false, nil
}

func fsReadMany(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.readMany(paths, opts?)"
	if len(call.Arguments) < 1 || isJSNullish(call.Arguments[0]) {
		panic(vm.NewTypeError(sig + " requires an array of paths or {path, startLine?, endLine?, numbered?} objects"))
	}
	arrObj := requireJSArray(vm, call.Arguments[0], sig)
	n := jsArrayLength(vm, arrObj, maxJSArrayLen, sig)

	defaultNumbered := false
	defaultStart := 1
	defaultEnd := 0
	defaultHasStart := false
	defaultHasEnd := false
	optional := true
	maxBytes := int64(maxScanFileBytes)

	if len(call.Arguments) >= 2 && !isJSNullish(call.Arguments[1]) {
		if optsObj, ok := isJSPlainObject(call.Arguments[1]); ok {
			o := jsOpts{optsObj}
			o.rejectUnknown(vm, sig, "numbered", "optional", "startLine", "start", "endLine", "end", "maxBytesPerFile", "maxBytes")
			if b, ok := o.optBool(vm, "numbered", sig); ok {
				defaultNumbered = b
			}
			if b, ok := o.optBool(vm, "optional", sig); ok {
				optional = b
			}
			if v, ok := o.optPosIntAlias(vm, sig, "startLine", "start"); ok {
				defaultStart = v
				defaultHasStart = true
			}
			if v, ok := o.optPosIntAlias(vm, sig, "endLine", "end"); ok {
				defaultEnd = v
				defaultHasEnd = true
			}
			if defaultHasEnd && defaultStart > defaultEnd {
				panic(vm.NewTypeError(fmt.Sprintf("%s: startLine (%d) cannot be greater than endLine (%d)", sig, defaultStart, defaultEnd)))
			}
			if v, ok := o.optPosIntAlias(vm, sig, "maxBytesPerFile", "maxBytes"); ok {
				maxBytes = min(int64(v), int64(maxScanFileBytes))
			}
		} else {
			panic(vm.NewTypeError(sig + ": opts must be an options object"))
		}
	}

	specs := make([]readManySpec, 0, n)
	for i := range n {
		checkJSLoopCtx(vm, sb.ctx, i)
		item := arrObj.Get(strconv.Itoa(i))
		if item == nil || goja.IsUndefined(item) || goja.IsNull(item) {
			continue
		}
		spec := readManySpec{
			startLine: defaultStart,
			endLine:   defaultEnd,
			hasStart:  defaultHasStart,
			hasEnd:    defaultHasEnd,
			numbered:  defaultNumbered,
		}
		if obj, ok := isJSPlainObject(item); ok {
			o := jsOpts{obj}
			itemSig := fmt.Sprintf("%s item %d", sig, i)
			o.rejectUnknown(vm, itemSig, "path", "startLine", "start", "endLine", "end", "numbered")
			p, ok := o.optString(vm, "path", itemSig)
			if !ok || strings.TrimSpace(p) == "" {
				panic(vm.NewTypeError(fmt.Sprintf("%s: item %d missing non-empty path", sig, i)))
			}
			spec.path = p
			if v, ok := o.optPosIntAlias(vm, itemSig, "startLine", "start"); ok {
				spec.startLine = v
				spec.hasStart = true
			}
			if v, ok := o.optPosIntAlias(vm, itemSig, "endLine", "end"); ok {
				spec.endLine = v
				spec.hasEnd = true
			}
			if spec.hasEnd && spec.startLine > spec.endLine {
				panic(vm.NewTypeError(fmt.Sprintf("%s: startLine (%d) cannot be greater than endLine (%d)", itemSig, spec.startLine, spec.endLine)))
			}
			if b, ok := o.optBool(vm, "numbered", itemSig); ok {
				spec.numbered = b
			}
		} else if s, ok := asJSString(item); ok {
			p := strings.TrimSpace(s)
			if p == "" {
				continue
			}
			spec.path = p
		} else {
			panic(vm.NewTypeError(fmt.Sprintf("%s: item %d must be a path string or options object", sig, i)))
		}
		specs = append(specs, spec)
	}

	if len(specs) == 0 {
		return toJSArrayWithProps(vm, []readManyResult{}, nil)
	}

	useOpenFirst := sb.canUseOpenFirst()
	results := make([]readManyResult, len(specs))
	if err := runParallelScan(sb.ctx, len(specs), 0, func(idx int, scratch []byte) (int, []byte, error) {
		spec := specs[idx]
		var (
			abs string
			rel string
			err error
		)
		if useOpenFirst {
			abs, rel, err = sb.resolveLexicalPath(spec.path)
		} else {
			abs, rel, err = sb.resolvePath(spec.path)
		}
		if err != nil {
			results[idx] = readManyResult{Path: spec.path, Exists: false, Error: err.Error()}
			if !optional {
				return 0, scratch, err
			}
			return 0, scratch, nil
		}
		if spec.hasStart || spec.hasEnd {
			startLine := max(spec.startLine, 1)
			format := lineRangePlain
			if spec.numbered {
				format = lineRangeCompactNumbered
			}
			text, lineCount, nextScratch, size, truncated, isBinary, err := sb.readFileLineRangeCappedInto(abs, startLine, spec.endLine, spec.hasEnd, format, maxBytes, scratch)
			if err != nil && useOpenFirst && safepath.IsOpenFirstFallbackErr(err) {
				var resolveErr error
				abs, rel, resolveErr = sb.resolvePath(spec.path)
				if resolveErr != nil {
					results[idx] = readManyResult{Path: spec.path, Exists: false, Error: resolveErr.Error()}
					if !optional {
						return 0, nextScratch, resolveErr
					}
					return 0, nextScratch, nil
				}
				text, lineCount, nextScratch, size, truncated, isBinary, err = sb.readFileLineRangeCappedInto(abs, startLine, spec.endLine, spec.hasEnd, format, maxBytes, nextScratch)
			}
			if err != nil {
				results[idx] = readManyResult{Path: rel, Exists: false, Error: err.Error()}
				if errors.Is(err, errReadQuotaExceeded) || !optional {
					return 0, nextScratch, err
				}
				return 0, nextScratch, nil
			}
			if isBinary {
				results[idx] = readManyResult{Path: rel, Exists: true, Size: size, Error: "binary file"}
				return 1, nextScratch, nil
			}
			endLine := startLine + lineCount - 1
			if lineCount == 0 {
				endLine = 0
			}
			results[idx] = readManyResult{
				Path:      rel,
				Exists:    true,
				Size:      size,
				Lines:     lineCount,
				StartLine: startLine,
				EndLine:   endLine,
				Text:      text,
				Truncated: truncated,
			}
			return 1, nextScratch, nil
		}

		readCap := func(targetAbs string, buf []byte) (data []byte, nextScratch []byte, owned bool, size int64, truncated bool, isBinary bool, readErr error) {
			if spec.numbered {
				data, nextScratch, _, size, truncated, isBinary, readErr = readFileWithCap(sb, targetAbs, buf, maxBytes)
			} else {
				data, _, owned, size, truncated, isBinary, readErr = readFileWithCap(sb, targetAbs, nil, maxBytes)
				nextScratch = buf
			}
			return
		}
		data, nextScratch, owned, size, truncated, isBinary, err := readCap(abs, scratch)
		if err != nil && useOpenFirst && safepath.IsOpenFirstFallbackErr(err) {
			var resolveErr error
			abs, rel, resolveErr = sb.resolvePath(spec.path)
			if resolveErr != nil {
				results[idx] = readManyResult{Path: spec.path, Exists: false, Error: resolveErr.Error()}
				if !optional {
					return 0, nextScratch, resolveErr
				}
				return 0, nextScratch, nil
			}
			data, nextScratch, owned, size, truncated, isBinary, err = readCap(abs, nextScratch)
		}
		if err != nil {
			results[idx] = readManyResult{Path: rel, Exists: false, Error: err.Error()}
			if errors.Is(err, errReadQuotaExceeded) || !optional {
				return 0, nextScratch, err
			}
			return 0, nextScratch, nil
		}
		if isBinary {
			results[idx] = readManyResult{Path: rel, Exists: true, Size: size, Error: "binary file"}
			return 1, nextScratch, nil
		}
		lineCount := 0
		text := ""
		if len(data) > 0 {
			if spec.numbered {
				text, lineCount = formatCompactNumberedBytes(data, 1)
			} else {
				lineCount = countLinesBytes(data)
				if owned {
					text = unsafe.String(unsafe.SliceData(data), len(data))
				} else {
					text = string(data)
				}
			}
		}
		results[idx] = readManyResult{
			Path:      rel,
			Exists:    true,
			Size:      size,
			Lines:     lineCount,
			StartLine: 1,
			EndLine:   lineCount,
			Text:      text,
			Truncated: truncated,
		}
		return 1, nextScratch, nil
	}); err != nil {
		panic(vm.NewGoError(err))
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

func (r grepManyResult) ToJSON() map[string]any {
	m := map[string]any{
		"pattern": r.Pattern,
		"count":   r.Count,
		"hits":    r.Hits,
	}
	if r.Name != "" {
		m["name"] = r.Name
	}
	if r.Truncated {
		m["truncated"] = true
	}
	if r.SkippedLargeFiles != 0 {
		m["skippedLargeFiles"] = r.SkippedLargeFiles
	}
	return m
}

type grepManySpec struct {
	origIdx    int
	rawPattern string
	name       string
	matcher    grepMatcher
	globPat    string
	paths      []string
	hasPaths   bool
	ignore     []string
	maxHits    int
}

func fsGrepMany(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "fs.grepMany(patterns, globOrDir?, opts?)"
	args := call.Arguments
	if len(args) < 1 || isJSNullish(args[0]) {
		panic(vm.NewTypeError(sig + " requires an array of patterns"))
	}
	// Unambiguously accept swapped (globOrDir, patterns, opts?) when arg0 is a string and arg1 is an array.
	if len(args) >= 2 && !isJSNullish(args[1]) {
		if _, isStr := asJSString(args[0]); isStr {
			if _, isArr := isJSArray(args[1]); isArr {
				reordered := make([]goja.Value, len(args))
				copy(reordered, args)
				reordered[0], reordered[1] = args[1], args[0]
				args = reordered
			}
		}
	}
	arrObj := requireJSArray(vm, args[0], sig)
	n := jsArrayLength(vm, arrObj, maxJSArrayLen, sig)
	baseOpts := parseSearchCallOpts(vm, sb.ctx, args, sig, 200, grepManyOptSpec)
	if baseOpts.flags != "" {
		parseRegexFlags(vm, baseOpts.flags, sig, "flags option")
	}
	if n == 0 {
		return toJSArrayWithProps(vm, []grepManyResult{}, map[string]any{"totalHits": 0, "truncated": false})
	}
	baseGlob := sb.expandSearchDirGlob(baseOpts.globPat)

	specs := make([]grepManySpec, 0, n)
	for i := range n {
		checkJSLoopCtx(vm, sb.ctx, i)
		item := arrObj.Get(strconv.Itoa(i))
		if isJSNullish(item) {
			continue
		}
		spec := grepManySpec{
			origIdx:  len(specs),
			globPat:  baseGlob,
			paths:    baseOpts.paths,
			hasPaths: baseOpts.hasPaths,
			ignore:   baseOpts.ignore,
			maxHits:  baseOpts.maxCount,
		}
		if obj, ok := isJSPlainObject(item); ok {
			o := jsOpts{obj}
			itemSig := fmt.Sprintf("%s item %d", sig, i)
			o.rejectUnknown(vm, itemSig, "pattern", "name", "glob", "dir", "path", "paths", "ignore", "ignoreCase", "caseInsensitive", "flags", "maxHits", "maxMatches", "maxResults", "limit", "max")
			patVal, hasPat := o.get("pattern")
			if !hasPat || isJSNullish(patVal) {
				panic(vm.NewTypeError(fmt.Sprintf("%s: item %d missing pattern", sig, i)))
			}
			raw, re := parseRegexArgWithLabel(vm, patVal, sig, fmt.Sprintf("item %d pattern", i))
			itemIC := baseOpts.ignoreCase
			if b, ok := o.optBoolAlias(vm, itemSig, "ignoreCase", "caseInsensitive"); ok {
				itemIC = b
			}
			itemFlags := baseOpts.flags
			if fl, ok := o.optString(vm, "flags", itemSig); ok {
				itemFlags = fl
			}
			raw, re = applyRegexOptFlags(vm, raw, re, itemIC, itemFlags, sig)
			spec.rawPattern = raw
			spec.matcher = newGrepMatcher(re)
			if name, ok := o.optString(vm, "name", itemSig); ok {
				spec.name = name
			}
			itemHasGlob := false
			if g, ok := optJSOptsAlias(o, func(gKey string, gv goja.Value) string {
				if _, isArr := isJSArray(gv); isArr {
					panic(vm.NewTypeError(fmt.Sprintf(`%s: item %d %s option must be a glob string, not an array (use brace syntax like "{*.go,*.ts}")`, sig, i, gKey)))
				}
				s, ok := asJSString(gv)
				if !ok {
					panic(vm.NewTypeError(fmt.Sprintf("%s: item %d %s option must be a string", sig, i, gKey)))
				}
				return s
			}, "glob", "dir", "path"); ok && g != "" {
				spec.globPat = sb.expandSearchDirGlob(g)
				spec.paths = nil
				spec.hasPaths = false
				itemHasGlob = true
			}
			if ps, ok := o.optStringSlice(vm, sb.ctx, "paths", itemSig); ok {
				if itemHasGlob {
					panic(vm.NewTypeError(itemSig + `: cannot combine "paths" with glob/dir/path; include globs directly in "paths"`))
				}
				spec.paths = normalizeSearchPaths(vm, ps, itemSig)
				spec.hasPaths = true
				spec.globPat = ""
			}
			if ig, ok := o.optStringSlice(vm, sb.ctx, "ignore", itemSig); ok {
				spec.ignore = ig
			}
			if mh, ok := o.optPosIntAlias(vm, itemSig, "maxHits", "maxMatches", "maxResults", "limit", "max"); ok {
				spec.maxHits = mh
			}
		} else {
			raw, re := parseRegexArgWithLabel(vm, item, sig, fmt.Sprintf("item %d", i))
			raw, re = applyRegexOptFlags(vm, raw, re, baseOpts.ignoreCase, baseOpts.flags, sig)
			spec.rawPattern = raw
			spec.matcher = newGrepMatcher(re)
		}
		specs = append(specs, spec)
	}

	if len(specs) == 0 {
		return toJSArrayWithProps(vm, []grepManyResult{}, map[string]any{"totalHits": 0, "truncated": false})
	}

	// Group specs sharing exact (globPat, paths, ignore) so every file is walked and read once per group.
	type groupKey struct {
		globPat  string
		hasPaths bool
		paths    string
		ignore   string
	}
	groupOrder := make([]groupKey, 0)
	groups := make(map[groupKey][]grepManySpec)
	for _, spec := range specs {
		igSorted := slices.Clone(spec.ignore)
		slices.Sort(igSorted)
		gk := groupKey{
			globPat:  spec.globPat,
			hasPaths: spec.hasPaths,
			paths:    strings.Join(spec.paths, "\x00"),
			ignore:   strings.Join(igSorted, "\x00"),
		}
		if _, exists := groups[gk]; !exists {
			groupOrder = append(groupOrder, gk)
		}
		groups[gk] = append(groups[gk], spec)
	}

	results := make([]grepManyResult, len(specs))
	totalHits := 0
	anyTruncated := false

	for _, gk := range groupOrder {
		grp := groups[gk]
		entries, _, err := sb.walkSearchEntries(searchCallOpts{
			globPat:  grp[0].globPat,
			paths:    grp[0].paths,
			hasPaths: grp[0].hasPaths,
			ignore:   grp[0].ignore,
		}, 2000, nil)
		if err != nil {
			panic(vm.NewGoError(err))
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
			panic(vm.NewGoError(err))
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
	}

	return toJSArrayWithProps(vm, results, map[string]any{
		"totalHits": totalHits,
		"truncated": anyTruncated,
	})
}
