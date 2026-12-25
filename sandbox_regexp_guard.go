package main

import (
	"context"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

const (
	// defaultDirectVMRegExpTimeout bounds regexp2 execution when a VM created via
	// newConfiguredVM is invoked directly outside runCodeExec (e.g. unit tests).
	defaultDirectVMRegExpTimeout = 30 * time.Second
	// maxRegExpGuardCacheEntries bounds the per-VM compiled pattern cache.
	maxRegExpGuardCacheEntries = 256
	// maxJSSafeInt is Number.MAX_SAFE_INTEGER (2^53 - 1) for ES ToLength.
	maxJSSafeInt int64 = (1 << 53) - 1
)

var (
	// interruptTriggerProg executes a single bytecode instruction so that calling
	// vm.RunProgram(interruptTriggerProg) after vm.Interrupt(msg) produces a genuine
	// uncatchable *goja.InterruptedError that unwinds try/catch and Go loops alike.
	interruptTriggerProg = goja.MustCompile("<regexp-timeout>", "0", false)
	regExpGuardInitProg  = goja.MustCompile("<regexp-guard-init>", `({
		source: Object.getOwnPropertyDescriptor(RegExp.prototype, "source").get,
		global: Object.getOwnPropertyDescriptor(RegExp.prototype, "global").get,
		ignoreCase: Object.getOwnPropertyDescriptor(RegExp.prototype, "ignoreCase").get,
		multiline: Object.getOwnPropertyDescriptor(RegExp.prototype, "multiline").get,
		dotAll: Object.getOwnPropertyDescriptor(RegExp.prototype, "dotAll").get,
		unicode: Object.getOwnPropertyDescriptor(RegExp.prototype, "unicode").get,
		sticky: Object.getOwnPropertyDescriptor(RegExp.prototype, "sticky").get,
		iterProto: Object.getPrototypeOf(/(?:)/g[Symbol.matchAll]("")),
	})`, false)
)

func init() {
	// dlclark/regexp2 defaults its internal timeout clock tick to 100ms.
	// Lowering it once at package init makes short timeoutMs budgets (e.g. 50ms)
	// abort promptly without introducing data races on clockPeriod.
	regexp2.SetTimeoutCheckPeriod(10 * time.Millisecond)
}

type cachedRegExpTarget struct {
	valid    bool
	str      string
	unicode  bool
	ascii    bool
	utf16Len int
	runes    []rune
	u16      []uint16
	posMap   []int
}

// vmRegExpBudget is a per-VM execution deadline and scratch cache handle shared
// between regExpGuard, installBuiltinAllocLimits, and vmSession/runCodeExec.
// Only expired is accessed concurrently (written by the context.AfterFunc timer
// goroutine and read atomically on the VM execution goroutine); all other fields
// are owned exclusively by the VM execution goroutine.
type vmRegExpBudget struct {
	expired     atomic.Bool
	ctx         context.Context
	timeoutMsg  string
	targetCache cachedRegExpTarget
	guard       *regExpGuard
}

func newVMRegExpBudget() *vmRegExpBudget {
	return &vmRegExpBudget{}
}

func (b *vmRegExpBudget) set(ctx context.Context, timeoutMsg string) {
	if b == nil {
		return
	}
	b.ctx = ctx
	b.timeoutMsg = timeoutMsg
	b.targetCache = cachedRegExpTarget{}
	expired := false
	if ctx != nil {
		if ctx.Err() != nil {
			expired = true
		} else if deadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(deadline) <= 0 {
			expired = true
		}
	}
	b.expired.Store(expired)
}

func (b *vmRegExpBudget) markExpired() {
	if b == nil {
		return
	}
	b.expired.Store(true)
}

func (b *vmRegExpBudget) clear() {
	if b == nil {
		return
	}
	b.ctx = nil
	b.timeoutMsg = ""
	b.targetCache = cachedRegExpTarget{}
	b.expired.Store(false)
	if b.guard != nil && len(b.guard.receiverCache) > 0 {
		clear(b.guard.receiverCache)
	}
}

func (b *vmRegExpBudget) interruptTimeout(vm *goja.Runtime) {
	msg := ""
	if b != nil {
		msg = b.timeoutMsg
	}
	if msg == "" {
		msg = "execution timeout exceeded"
	}
	vm.Interrupt(msg)
	if _, err := vm.RunProgram(interruptTriggerProg); err != nil {
		panic(err)
	}
	panic(vm.NewGoError(context.DeadlineExceeded))
}

func (b *vmRegExpBudget) checkDeadline(vm *goja.Runtime) {
	if b == nil || !b.expired.Load() {
		return
	}
	b.interruptTimeout(vm)
}

type regExpCacheKey struct {
	source     string
	global     bool
	ignoreCase bool
	multiline  bool
	dotAll     bool
	unicode    bool
	sticky     bool
}

type compiledRegExpEntry struct {
	isRE2 bool
	rx2   *regexp2.Regexp
	err   error
}

type cachedRegExpReceiver struct {
	key   regExpCacheKey
	entry *compiledRegExpEntry
}

type regExpGuard struct {
	vm               *goja.Runtime
	budget           *vmRegExpBudget
	regExpCtor       *goja.Object
	regExpProto      *goja.Object
	iterProto        *goja.Object
	origExec         goja.Callable
	origTest         goja.Callable
	origCompile      goja.Callable
	origSourceGetter goja.Callable
	origGlobalGetter goja.Callable
	origIgnoreGetter goja.Callable
	origMultiGetter  goja.Callable
	origDotAllGetter goja.Callable
	origUniGetter    goja.Callable
	origStickyGetter goja.Callable
	origSymReplace   goja.Callable
	origSymSplit     goja.Callable
	jsExecObj        *goja.Object
	cache            map[regExpCacheKey]*compiledRegExpEntry
	receiverCache    map[*goja.Object]cachedRegExpReceiver
}

// installRegExpGuard wraps Goja's built-in RegExp execution entry points on vm
// before any user script executes so that:
//  1. Linear-time RE2-compatible patterns at lastIndex == 0 stay on Goja's RE2 fast path.
//  2. Non-RE2 patterns (backreferences, lookarounds) and matches starting at lastIndex > 0
//     (where Goja internally falls back to unguarded regexp2) run with a regexp2 MatchTimeout
//     bound to the active sandbox execution deadline.
//  3. User scripts cannot restore unguarded built-in regex methods or crash Goja via
//     tampered/null-prototype RegExp receivers.
func installRegExpGuard(vm *goja.Runtime, budget *vmRegExpBudget) {
	if vm == nil {
		return
	}
	regExpCtorVal := vm.Get("RegExp")
	regExpCtor, ok := regExpCtorVal.(*goja.Object)
	if !ok {
		return
	}
	regExpProto, ok := regExpCtor.Get("prototype").(*goja.Object)
	if !ok {
		return
	}

	origExec, ok := goja.AssertFunction(regExpProto.Get("exec"))
	if !ok {
		return
	}
	origTest, _ := goja.AssertFunction(regExpProto.Get("test"))
	initVal, err := vm.RunProgram(regExpGuardInitProg)
	if err != nil {
		return
	}
	initObj, ok := initVal.(*goja.Object)
	if !ok {
		return
	}
	origSourceGetter, _ := goja.AssertFunction(initObj.Get("source"))
	origGlobalGetter, _ := goja.AssertFunction(initObj.Get("global"))
	origIgnoreGetter, _ := goja.AssertFunction(initObj.Get("ignoreCase"))
	origMultiGetter, _ := goja.AssertFunction(initObj.Get("multiline"))
	origDotAllGetter, _ := goja.AssertFunction(initObj.Get("dotAll"))
	origUniGetter, _ := goja.AssertFunction(initObj.Get("unicode"))
	origStickyGetter, _ := goja.AssertFunction(initObj.Get("sticky"))
	iterProto, _ := initObj.Get("iterProto").(*goja.Object)

	origCompile, _ := goja.AssertFunction(regExpProto.Get("compile"))
	origSymReplace, _ := goja.AssertFunction(regExpProto.GetSymbol(goja.SymReplace))
	origSymSplit, _ := goja.AssertFunction(regExpProto.GetSymbol(goja.SymSplit))

	g := &regExpGuard{
		vm:               vm,
		budget:           budget,
		regExpCtor:       regExpCtor,
		regExpProto:      regExpProto,
		iterProto:        iterProto,
		origExec:         origExec,
		origTest:         origTest,
		origCompile:      origCompile,
		origSourceGetter: origSourceGetter,
		origGlobalGetter: origGlobalGetter,
		origIgnoreGetter: origIgnoreGetter,
		origMultiGetter:  origMultiGetter,
		origDotAllGetter: origDotAllGetter,
		origUniGetter:    origUniGetter,
		origStickyGetter: origStickyGetter,
		origSymReplace:   origSymReplace,
		origSymSplit:     origSymSplit,
		cache:            make(map[regExpCacheKey]*compiledRegExpEntry),
		receiverCache:    make(map[*goja.Object]cachedRegExpReceiver),
	}
	if budget != nil {
		budget.guard = g
	}

	// Replacing RegExp.prototype.exec triggers Goja's guardedObject check on
	// RegExp.prototype, permanently invalidating stdRegexpProto so Symbol.match,
	// Symbol.search, Symbol.replace, and Symbol.split all route through exec.
	jsExecVal := vm.ToValue(g.jsExec)
	g.jsExecObj, _ = jsExecVal.(*goja.Object)
	_ = regExpProto.DefineDataProperty("exec", jsExecVal, goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = regExpProto.DefineDataProperty("test", vm.ToValue(g.jsTest), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = regExpProto.DefineDataPropertySymbol(goja.SymMatchAll, vm.ToValue(g.jsMatchAll), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)

	if origCompile != nil {
		_ = regExpProto.DefineDataProperty("compile", vm.ToValue(g.jsCompile), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	}

	// Wrap Symbol.replace and Symbol.split to prevent Goja's generic paths from
	// nil-dereferencing when a script deletes or nulls out exec.
	if origSymReplace != nil {
		_ = regExpProto.DefineDataPropertySymbol(goja.SymReplace, vm.ToValue(g.jsSymbolReplace), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	}
	if origSymSplit != nil {
		_ = regExpProto.DefineDataPropertySymbol(goja.SymSplit, vm.ToValue(g.jsSymbolSplit), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	}
}

func (g *regExpGuard) jsCompile(call goja.FunctionCall) goja.Value {
	if thisObj, ok := call.This.(*goja.Object); ok {
		delete(g.receiverCache, thisObj)
	}
	res, err := g.origCompile(call.This, call.Arguments...)
	if err != nil {
		panic(err)
	}
	if thisObj, ok := call.This.(*goja.Object); ok {
		delete(g.receiverCache, thisObj)
	}
	return res
}

func (g *regExpGuard) interruptTimeout(timeoutMsg string) {
	if timeoutMsg == "" {
		timeoutMsg = "execution timeout exceeded"
	}
	g.vm.Interrupt(timeoutMsg)
	if _, err := g.vm.RunProgram(interruptTriggerProg); err != nil {
		panic(err)
	}
	panic(g.vm.NewGoError(context.DeadlineExceeded))
}

func (g *regExpGuard) remainingBudget() (time.Duration, context.Context, string) {
	b := g.budget
	if b == nil || b.ctx == nil {
		return defaultDirectVMRegExpTimeout, nil, ""
	}
	if b.expired.Load() || b.ctx.Err() != nil {
		b.interruptTimeout(g.vm)
	}
	deadline, hasDeadline := b.ctx.Deadline()
	if !hasDeadline {
		return defaultDirectVMRegExpTimeout, b.ctx, b.timeoutMsg
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		b.interruptTimeout(g.vm)
	}
	if rem < time.Millisecond {
		rem = time.Millisecond
	}
	return rem, b.ctx, b.timeoutMsg
}

func (g *regExpGuard) checkDeadline() {
	g.budget.checkDeadline(g.vm)
}

func (g *regExpGuard) callGetter(fn goja.Callable, thisObj *goja.Object) goja.Value {
	v, err := fn(thisObj)
	if err != nil {
		panic(err)
	}
	return v
}

func (g *regExpGuard) readRegExpKey(thisObj *goja.Object) regExpCacheKey {
	if thisObj == nil || thisObj == g.regExpProto {
		panic(g.vm.NewTypeError("Method RegExp.prototype.exec called on incompatible receiver"))
	}
	srcVal := g.callGetter(g.origSourceGetter, thisObj)
	return regExpCacheKey{
		source:     srcVal.String(),
		global:     g.callGetter(g.origGlobalGetter, thisObj).ToBoolean(),
		ignoreCase: g.callGetter(g.origIgnoreGetter, thisObj).ToBoolean(),
		multiline:  g.callGetter(g.origMultiGetter, thisObj).ToBoolean(),
		dotAll:     g.callGetter(g.origDotAllGetter, thisObj).ToBoolean(),
		unicode:    g.callGetter(g.origUniGetter, thisObj).ToBoolean(),
		sticky:     g.callGetter(g.origStickyGetter, thisObj).ToBoolean(),
	}
}

func (g *regExpGuard) lookupOrCompile(key regExpCacheKey) *compiledRegExpEntry {
	if entry, ok := g.cache[key]; ok {
		return entry
	}
	if len(g.cache) >= maxRegExpGuardCacheEntries {
		clear(g.cache)
	}

	patternStr := key.source
	if key.unicode {
		patternStr = convertRegExpPatternToUnicode(patternStr)
	} else {
		patternStr = convertRegExpPatternToUTF16(patternStr)
	}

	isRE2 := isPatternRE2Compatible(patternStr, key.multiline, key.dotAll, key.ignoreCase, key.unicode)
	entry := &compiledRegExpEntry{isRE2: isRE2}
	g.cache[key] = entry
	return entry
}

func (g *regExpGuard) ensureRegexp2(key regExpCacheKey, entry *compiledRegExpEntry) *regexp2.Regexp {
	if entry.rx2 != nil || entry.err != nil {
		return entry.rx2
	}
	patternStr := key.source
	if key.unicode {
		patternStr = convertRegExpPatternToUnicode(patternStr)
	} else {
		patternStr = convertRegExpPatternToUTF16(patternStr)
	}
	opts := regexp2.RegexOptions(regexp2.ECMAScript)
	if key.multiline {
		opts |= regexp2.Multiline
	}
	if key.dotAll {
		opts |= regexp2.Singleline
	}
	if key.ignoreCase {
		opts |= regexp2.IgnoreCase
	}
	if key.unicode {
		opts |= regexp2.Unicode
	}
	// Anchor sticky (/y) patterns at startPos with \G so regexp2 never scans
	// or backtracks past lastIndex.
	if key.sticky {
		patternStr = `\G(?:` + patternStr + `)`
	}
	rx, err := regexp2.Compile(patternStr, opts)
	entry.rx2 = rx
	entry.err = err
	return rx
}

func isPatternRE2Compatible(patternStr string, multiline, dotAll, ignoreCase, unicode bool) bool {
	re2Str, err := parser.TransformRegExp(patternStr, dotAll, unicode)
	if err != nil {
		return false
	}
	re2Flags := ""
	if multiline {
		re2Flags += "m"
	}
	if dotAll {
		re2Flags += "s"
	}
	if ignoreCase {
		re2Flags += "i"
	}
	if re2Flags != "" {
		re2Str = "(?" + re2Flags + ":" + re2Str + ")"
	}
	_, err = regexp.Compile(re2Str)
	return err == nil
}

func jsToLength(v goja.Value) int64 {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0
	}
	f := v.ToFloat()
	if math.IsNaN(f) || f <= 0 {
		return 0
	}
	if math.IsInf(f, 1) || f >= float64(maxJSSafeInt) {
		return maxJSSafeInt
	}
	return int64(math.Trunc(f))
}

func setLastIndex(obj *goja.Object, idx int64) {
	if err := obj.Set("lastIndex", idx); err != nil {
		panic(err)
	}
}

func (g *regExpGuard) resolveReceiver(thisObj *goja.Object) cachedRegExpReceiver {
	if cached, ok := g.receiverCache[thisObj]; ok {
		return cached
	}
	key := g.readRegExpKey(thisObj)
	entry := g.lookupOrCompile(key)
	if len(g.receiverCache) >= maxRegExpGuardCacheEntries {
		clear(g.receiverCache)
	}
	cached := cachedRegExpReceiver{key: key, entry: entry}
	g.receiverCache[thisObj] = cached
	return cached
}

func (g *regExpGuard) execBuiltin(thisObj *goja.Object, targetVal goja.Value) goja.Value {
	g.checkDeadline()
	cached := g.resolveReceiver(thisObj)

	if targetVal == nil {
		targetVal = goja.Undefined()
	}
	targetJSVal := targetVal
	if _, targetIsObj := targetVal.(*goja.Object); targetIsObj {
		targetJSVal = targetVal.ToString()
		// ToString may have run user code (e.g. a custom toString() that called
		// RegExp.prototype.compile); re-resolve in case thisObj was invalidated.
		cached = g.resolveReceiver(thisObj)
	}
	key := cached.key
	entry := cached.entry

	// Fast path: RE2-compatible pattern starting at index 0 executes purely in Go's
	// linear-time regexp engine via Goja's native exec.
	if entry.isRE2 {
		// Always read lastIndex before calling origExec: Goja's execRegexp
		// unconditionally coerces lastIndex (even for non-global/non-sticky regexes),
		// so an object lastIndex.valueOf() could call re.compile() with a ReDoS pattern
		// or observe double coercion if passed through to origExec.
		lastIdxVal := thisObj.Get("lastIndex")
		if _, isObj := lastIdxVal.(*goja.Object); isObj {
			rawLastIndex := jsToLength(lastIdxVal)
			cached = g.resolveReceiver(thisObj)
			key = cached.key
			entry = cached.entry
			start := int64(0)
			if key.global || key.sticky {
				start = rawLastIndex
			}
			rx2 := g.ensureRegexp2(key, entry)
			if rx2 == nil {
				panic(g.vm.NewGoError(entry.err))
			}
			return g.execWithRegexp2(thisObj, key, rx2, targetJSVal.String(), targetJSVal.ToString(), start)
		}
		if (!key.global && !key.sticky) || jsToLength(lastIdxVal) == 0 {
			res, err := g.origExec(thisObj, targetJSVal)
			if err != nil {
				panic(err)
			}
			g.checkDeadline()
			return res
		}
		start := jsToLength(lastIdxVal)
		rx2 := g.ensureRegexp2(key, entry)
		if rx2 == nil {
			panic(g.vm.NewGoError(entry.err))
		}
		return g.execWithRegexp2(thisObj, key, rx2, targetJSVal.String(), targetJSVal.ToString(), start)
	}

	// Per ES 21.2.5.2.2 RegExpBuiltinExec, always coerce lastIndex before matching.
	lastIdxVal := thisObj.Get("lastIndex")
	rawLastIndex := jsToLength(lastIdxVal)
	if _, isObj := lastIdxVal.(*goja.Object); isObj {
		cached = g.resolveReceiver(thisObj)
		key = cached.key
		entry = cached.entry
	}
	start := int64(0)
	if key.global || key.sticky {
		start = rawLastIndex
	}

	// Guarded regexp2 path: covers all non-RE2 patterns AND start > 0 calls where
	// Goja's native exec would otherwise fall back to unguarded regexp2.
	rx2 := g.ensureRegexp2(key, entry)
	if rx2 == nil {
		panic(g.vm.NewGoError(entry.err))
	}

	return g.execWithRegexp2(thisObj, key, rx2, targetJSVal.String(), targetJSVal.ToString(), start)
}

func (g *regExpGuard) testBuiltin(thisObj *goja.Object, targetVal goja.Value) goja.Value {
	g.checkDeadline()
	cached := g.resolveReceiver(thisObj)

	if targetVal == nil {
		targetVal = goja.Undefined()
	}
	targetJSVal := targetVal
	if _, targetIsObj := targetVal.(*goja.Object); targetIsObj {
		targetJSVal = targetVal.ToString()
		cached = g.resolveReceiver(thisObj)
	}
	key := cached.key
	entry := cached.entry

	if entry.isRE2 && g.origTest != nil {
		lastIdxVal := thisObj.Get("lastIndex")
		if _, isObj := lastIdxVal.(*goja.Object); isObj {
			rawLastIndex := jsToLength(lastIdxVal)
			cached = g.resolveReceiver(thisObj)
			key = cached.key
			entry = cached.entry
			start := int64(0)
			if key.global || key.sticky {
				start = rawLastIndex
			}
			rx2 := g.ensureRegexp2(key, entry)
			if rx2 == nil {
				panic(g.vm.NewGoError(entry.err))
			}
			res := g.execWithRegexp2(thisObj, key, rx2, targetJSVal.String(), targetJSVal.ToString(), start)
			return g.vm.ToValue(res != nil && !goja.IsNull(res))
		}
		if (!key.global && !key.sticky) || jsToLength(lastIdxVal) == 0 {
			res, err := g.origTest(thisObj, targetJSVal)
			if err != nil {
				panic(err)
			}
			g.checkDeadline()
			return res
		}
		start := jsToLength(lastIdxVal)
		rx2 := g.ensureRegexp2(key, entry)
		if rx2 == nil {
			panic(g.vm.NewGoError(entry.err))
		}
		res := g.execWithRegexp2(thisObj, key, rx2, targetJSVal.String(), targetJSVal.ToString(), start)
		return g.vm.ToValue(res != nil && !goja.IsNull(res))
	}

	res := g.execBuiltin(thisObj, targetJSVal)
	return g.vm.ToValue(res != nil && !goja.IsNull(res))
}

func prepareRegExpTarget(cache *cachedRegExpTarget, targetStr string, unicode bool) (ascii bool, utf16Len int, runes []rune, u16 []uint16, posMap []int) {
	if cache != nil && cache.valid && cache.unicode == unicode && cache.str == targetStr {
		return cache.ascii, cache.utf16Len, cache.runes, cache.u16, cache.posMap
	}
	ascii = isASCIIString(targetStr)
	if ascii {
		utf16Len = len(targetStr)
		runes = make([]rune, len(targetStr))
		for i := 0; i < len(targetStr); i++ {
			runes[i] = rune(targetStr[i])
		}
	} else if !unicode {
		u16 = utf16.Encode([]rune(targetStr))
		utf16Len = len(u16)
		runes = make([]rune, len(u16))
		for i, cu := range u16 {
			runes[i] = rune(cu)
		}
	} else {
		runes = []rune(targetStr)
		posMap = make([]int, len(runes)+1)
		off := 0
		for i, r := range runes {
			posMap[i] = off
			if r > 0xFFFF {
				off += 2
			} else {
				off++
			}
		}
		posMap[len(runes)] = off
		utf16Len = off
	}
	if cache != nil {
		*cache = cachedRegExpTarget{
			valid:    true,
			str:      targetStr,
			unicode:  unicode,
			ascii:    ascii,
			utf16Len: utf16Len,
			runes:    runes,
			u16:      u16,
			posMap:   posMap,
		}
	}
	return ascii, utf16Len, runes, u16, posMap
}

func (g *regExpGuard) execWithRegexp2(thisObj *goja.Object, key regExpCacheKey, rx2 *regexp2.Regexp, targetStr string, targetJSVal goja.Value, start int64) goja.Value {
	var targetCache *cachedRegExpTarget
	if g.budget != nil && g.budget.ctx != nil {
		targetCache = &g.budget.targetCache
	}
	ascii, utf16Len, runes, u16, posMap := prepareRegExpTarget(targetCache, targetStr, key.unicode)

	if start < 0 || start > int64(utf16Len) {
		if key.global || key.sticky {
			setLastIndex(thisObj, 0)
		}
		return goja.Null()
	}

	var (
		startPos  int
		splitPair bool
		savedRune rune
	)
	if ascii || !key.unicode {
		startPos = int(start)
	} else {
		startPos, splitPair = posMapReverseIndex(posMap, int(start))
		if splitPair {
			_, second := utf16.EncodeRune(runes[startPos])
			savedRune, runes[startPos] = runes[startPos], second
		}
	}

	remaining, ctx, timeoutMsg := g.remainingBudget()
	rx2.MatchTimeout = remaining
	match, err := rx2.FindRunesMatchStartingAt(runes, startPos)
	if splitPair {
		runes[startPos] = savedRune
	}
	if err != nil {
		g.interruptTimeout(timeoutMsg)
	}
	if ctx != nil && ctx.Err() != nil {
		g.interruptTimeout(timeoutMsg)
	}

	if match == nil {
		if key.global || key.sticky {
			setLastIndex(thisObj, 0)
		}
		return goja.Null()
	}

	matchStart := match.Index
	matchEnd := match.Index + match.Length
	if !ascii && key.unicode {
		matchStart = posMap[matchStart]
		matchEnd = posMap[matchEnd]
	}

	if key.sticky && int64(matchStart) != start {
		setLastIndex(thisObj, 0)
		return goja.Null()
	}
	if key.global || key.sticky {
		setLastIndex(thisObj, int64(matchEnd))
	}

	groups := match.Groups()
	vals := make([]any, len(groups))
	for i, grp := range groups {
		if len(grp.Captures) == 0 {
			vals[i] = goja.Undefined()
			continue
		}
		gStart := grp.Index
		gEnd := grp.Index + grp.Length
		switch {
		case ascii:
			vals[i] = targetStr[gStart:gEnd]
		case !key.unicode:
			vals[i] = string(utf16.Decode(u16[gStart:gEnd]))
		default:
			vals[i] = string(runes[gStart:gEnd])
		}
	}

	arr := g.vm.NewArray(vals...)
	_ = arr.Set("index", matchStart)
	_ = arr.Set("input", targetJSVal)
	return arr
}

func (g *regExpGuard) jsExec(call goja.FunctionCall) goja.Value {
	thisObj, ok := call.This.(*goja.Object)
	if !ok {
		panic(g.vm.NewTypeError("Method RegExp.prototype.exec called on incompatible receiver"))
	}
	return g.execBuiltin(thisObj, call.Argument(0))
}

func (g *regExpGuard) regExpExecAbstract(rxObj *goja.Object, targetVal goja.Value) goja.Value {
	execVal := rxObj.Get("exec")
	if execObj, ok := execVal.(*goja.Object); ok && execObj == g.jsExecObj {
		return g.execBuiltin(rxObj, targetVal)
	}
	g.checkDeadline()
	if execFn, ok := goja.AssertFunction(execVal); ok {
		res, err := execFn(rxObj, targetVal)
		if err != nil {
			panic(err)
		}
		if res != nil && !goja.IsNull(res) {
			if _, isObj := res.(*goja.Object); !isObj {
				panic(g.vm.NewTypeError("RegExp exec method returned something other than an Object or null"))
			}
		}
		if res == nil {
			return goja.Null()
		}
		return res
	}
	return g.execBuiltin(rxObj, targetVal)
}

func (g *regExpGuard) jsTest(call goja.FunctionCall) goja.Value {
	thisObj, ok := call.This.(*goja.Object)
	if !ok {
		panic(g.vm.NewTypeError("Method RegExp.prototype.test called on incompatible receiver"))
	}
	arg0 := call.Argument(0)
	if _, targetIsObj := arg0.(*goja.Object); targetIsObj {
		arg0 = arg0.ToString()
	}
	execVal := thisObj.Get("exec")
	if execObj, ok := execVal.(*goja.Object); ok && execObj == g.jsExecObj {
		return g.testBuiltin(thisObj, arg0)
	}
	execFn, ok := goja.AssertFunction(execVal)
	if !ok {
		return g.testBuiltin(thisObj, arg0)
	}
	g.checkDeadline()
	targetVal := arg0.ToString()
	res, err := execFn(thisObj, targetVal)
	if err != nil {
		panic(err)
	}
	if res != nil && !goja.IsNull(res) {
		if _, isObj := res.(*goja.Object); !isObj {
			panic(g.vm.NewTypeError("RegExp exec method returned something other than an Object or null"))
		}
	}
	return g.vm.ToValue(res != nil && !goja.IsNull(res))
}

func (g *regExpGuard) resolveSpeciesCtor(rxObj *goja.Object) goja.Value {
	ctor := rxObj.Get("constructor")
	if ctor == nil || goja.IsUndefined(ctor) {
		return g.regExpCtor
	}
	ctorObj, ok := ctor.(*goja.Object)
	if !ok {
		panic(g.vm.NewTypeError("constructor is not an object"))
	}
	species := ctorObj.GetSymbol(goja.SymSpecies)
	if species == nil || goja.IsUndefined(species) || goja.IsNull(species) {
		return g.regExpCtor
	}
	return species
}

func (g *regExpGuard) jsMatchAll(call goja.FunctionCall) goja.Value {
	thisObj, ok := call.This.(*goja.Object)
	if !ok {
		panic(g.vm.NewTypeError("Method RegExp.prototype[Symbol.matchAll] called on incompatible receiver"))
	}
	targetStr := call.Argument(0).String()
	targetVal := g.vm.ToValue(targetStr)

	flagsVal := thisObj.Get("flags")
	flagsStr := ""
	if flagsVal != nil && !goja.IsUndefined(flagsVal) {
		flagsStr = flagsVal.String()
	}

	species := g.resolveSpeciesCtor(thisObj)
	matcher, err := g.vm.New(species, thisObj, g.vm.ToValue(flagsStr))
	if err != nil {
		panic(err)
	}
	setLastIndex(matcher, jsToLength(thisObj.Get("lastIndex")))

	global := strings.ContainsRune(flagsStr, 'g')
	fullUnicode := strings.ContainsRune(flagsStr, 'u')
	done := false

	var iter *goja.Object
	if g.iterProto != nil {
		iter = g.vm.CreateObject(g.iterProto)
	} else {
		iter = g.vm.NewObject()
	}

	nextFn := func(goja.FunctionCall) goja.Value {
		if done {
			res := g.vm.NewObject()
			_ = res.Set("value", goja.Undefined())
			_ = res.Set("done", true)
			return res
		}
		match := g.regExpExecAbstract(matcher, targetVal)
		if match == nil || goja.IsNull(match) {
			done = true
			res := g.vm.NewObject()
			_ = res.Set("value", goja.Undefined())
			_ = res.Set("done", true)
			return res
		}
		if !global {
			done = true
			res := g.vm.NewObject()
			_ = res.Set("value", match)
			_ = res.Set("done", false)
			return res
		}
		matchObj := match.ToObject(g.vm)
		matchStr := ""
		if m0 := matchObj.Get("0"); m0 != nil && !goja.IsUndefined(m0) {
			matchStr = m0.String()
		}
		if len(matchStr) == 0 {
			thisIdx := jsToLength(matcher.Get("lastIndex"))
			setLastIndex(matcher, advanceJSStringIndex(targetStr, thisIdx, fullUnicode))
		}
		res := g.vm.NewObject()
		_ = res.Set("value", match)
		_ = res.Set("done", false)
		return res
	}

	_ = iter.DefineDataProperty("next", g.vm.ToValue(nextFn), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	return iter
}

func (g *regExpGuard) jsSymbolReplace(call goja.FunctionCall) goja.Value {
	g.checkDeadline()
	thisObj, ok := call.This.(*goja.Object)
	if !ok {
		panic(g.vm.NewTypeError("Method RegExp.prototype[Symbol.replace] called on incompatible receiver"))
	}
	if _, ok := goja.AssertFunction(thisObj.Get("exec")); !ok {
		panic(g.vm.NewTypeError("exec is not a function"))
	}
	res, err := g.origSymReplace(thisObj, call.Arguments...)
	if err != nil {
		panic(err)
	}
	return res
}

func (g *regExpGuard) jsSymbolSplit(call goja.FunctionCall) goja.Value {
	g.checkDeadline()
	thisObj, ok := call.This.(*goja.Object)
	if !ok {
		panic(g.vm.NewTypeError("Method RegExp.prototype[Symbol.split] called on incompatible receiver"))
	}
	// Goja's stdSplitterGeneric creates a splitter via SpeciesConstructor (defaulting
	// to RegExp) and calls toMethod(splitter.exec) without a nil check. Guard against
	// a deleted/null RegExp.prototype.exec when using the default constructor.
	if species := g.resolveSpeciesCtor(thisObj); species == g.regExpCtor {
		if _, ok := goja.AssertFunction(g.regExpProto.Get("exec")); !ok {
			panic(g.vm.NewTypeError("exec is not a function"))
		}
	}
	res, err := g.origSymSplit(thisObj, call.Arguments...)
	if err != nil {
		panic(err)
	}
	return res
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func posMapReverseIndex(posMap []int, pos int) (int, bool) {
	mapped := sort.SearchInts(posMap, pos)
	if mapped < len(posMap) && posMap[mapped] != pos {
		return mapped - 1, true
	}
	return mapped, false
}

func advanceJSStringIndex(s string, pos int64, unicode bool) int64 {
	next := pos + 1
	if !unicode || isASCIIString(s) {
		return next
	}
	u16 := utf16.Encode([]rune(s))
	if pos < 0 || next >= int64(len(u16)) {
		return next
	}
	first := u16[pos]
	second := u16[next]
	if first >= 0xD800 && first <= 0xDBFF && second >= 0xDC00 && second <= 0xDFFF {
		return next + 1
	}
	return next
}

func decodeHex4(s string) (int, bool) {
	if len(s) != 4 {
		return 0, false
	}
	hex := 0
	for i := 0; i < 4; i++ {
		var n byte
		c := s[i]
		switch {
		case '0' <= c && c <= '9':
			n = c - '0'
		case 'a' <= c && c <= 'f':
			n = c - 'a' + 10
		case 'A' <= c && c <= 'F':
			n = c - 'A' + 10
		default:
			return 0, false
		}
		hex = hex*16 + int(n)
	}
	return hex, true
}

func writeHex4Escape(b *strings.Builder, v int) {
	const digits = "0123456789abcdef"
	b.WriteString(`\u`)
	b.WriteByte(digits[(v>>12)&0xF])
	b.WriteByte(digits[(v>>8)&0xF])
	b.WriteByte(digits[(v>>4)&0xF])
	b.WriteByte(digits[v&0xF])
}

func convertRegExpPatternToUnicode(patternStr string) string {
	var sb strings.Builder
	pos := 0
	for i := 0; i < len(patternStr)-11; {
		r, size := utf8.DecodeRuneInString(patternStr[i:])
		if r == '\\' {
			i++
			if i+11 <= len(patternStr) && patternStr[i] == 'u' && patternStr[i+5] == '\\' && patternStr[i+6] == 'u' {
				if first, ok := decodeHex4(patternStr[i+1 : i+5]); ok && first >= 0xD800 && first <= 0xDBFF {
					if second, ok := decodeHex4(patternStr[i+7 : i+11]); ok && second >= 0xDC00 && second <= 0xDFFF {
						decoded := utf16.DecodeRune(rune(first), rune(second))
						sb.WriteString(patternStr[pos : i-1])
						sb.WriteRune(decoded)
						i += 11
						pos = i
						continue
					}
				}
			}
			i++
		} else {
			i += size
		}
	}
	if pos > 0 {
		sb.WriteString(patternStr[pos:])
		return sb.String()
	}
	return patternStr
}

func convertRegExpPatternToUTF16(patternStr string) string {
	var sb strings.Builder
	pos := 0
	var prevRune rune
	for i := 0; i < len(patternStr); {
		r, size := utf8.DecodeRuneInString(patternStr[i:])
		if r > 0xFFFF {
			sb.WriteString(patternStr[pos:i])
			if prevRune == '\\' {
				sb.WriteRune('\\')
			}
			first, second := utf16.EncodeRune(r)
			writeHex4Escape(&sb, int(first))
			writeHex4Escape(&sb, int(second))
			pos = i + size
		}
		i += size
		prevRune = r
	}
	if pos > 0 {
		sb.WriteString(patternStr[pos:])
		return sb.String()
	}
	return patternStr
}
