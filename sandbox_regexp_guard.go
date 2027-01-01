package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
type proxyTargetMeta struct {
	target  *goja.Object
	handler *goja.Object
}

type vmRegExpBudget struct {
	expired     atomic.Bool
	ctx         context.Context
	timeoutMsg  string
	targetCache cachedRegExpTarget
	guard       *regExpGuard

	// Demand-driven per-VM hardening state (owned exclusively by the VM goroutine).
	maxAllocBytes        int64
	baselineDone         bool
	jsonDone             bool
	typedArrayDone       bool
	regExpDone           bool
	reflectDone          bool
	collectionsDone      bool
	bigIntDone           bool
	objectCopyDone       bool
	bigIntTainted        bool
	helperObj            *goja.Object
	bigIntHelperName     string
	bigIntOps            *bigIntRuntimeOps
	rangeErrorCtor       goja.Value
	reflectHas           goja.Callable
	reflectHasDone       bool
	reflectConstruct        goja.Callable
	reflectConstructDone    bool
	reflectOwnKeys          goja.Callable
	reflectOwnKeysDone      bool
	objectIntrospectionDone bool
	reflectOwnKeysWrapped   bool
	proxyWrapped            bool
	proxyTargets            map[*goja.Object]proxyTargetMeta
	proxyWrapHandler        func(targetArg, handlerArg goja.Value) goja.Value
	proxyRecordGlobal       func(targetArg goja.Value, proxyObj *goja.Object)
	taMeta               *typedArrayRuntimeMeta
	origArrayIterObj     *goja.Object
	numProto             *goja.Object
	origNumToLocale      goja.Value
	bigIntProto          *goja.Object
	origBigIntToLocale   goja.Value
}

func (b *vmRegExpBudget) ensureBigIntHelperName() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("failed to generate BigInt guard helper name: " + err.Error())
	}
	name := "__cm_bi_" + hex.EncodeToString(raw[:])
	if b != nil {
		if b.bigIntHelperName != "" {
			return b.bigIntHelperName
		}
		b.bigIntHelperName = name
	}
	return name
}

func newVMRegExpBudget() *vmRegExpBudget {
	return &vmRegExpBudget{}
}

func (b *vmRegExpBudget) allocLimit() int64 {
	if b != nil && b.maxAllocBytes > 0 {
		return b.maxAllocBytes
	}
	return defaultMaxJSAllocBytes
}

func (b *vmRegExpBudget) ensureRangeErrorCtor(vm *goja.Runtime) goja.Value {
	if vm == nil {
		return nil
	}
	if b != nil {
		if b.rangeErrorCtor != nil {
			return b.rangeErrorCtor
		}
		v := vm.Get("RangeError")
		b.rangeErrorCtor = v
		return v
	}
	return vm.Get("RangeError")
}

func (b *vmRegExpBudget) ensureReflectHas(vm *goja.Runtime) goja.Callable {
	if vm == nil {
		return nil
	}
	if b != nil && b.reflectHasDone {
		return b.reflectHas
	}
	var fn goja.Callable
	if reflectObj := vm.Get("Reflect"); reflectObj != nil && !goja.IsUndefined(reflectObj) {
		fn, _ = goja.AssertFunction(reflectObj.ToObject(vm).Get("has"))
	}
	if b != nil {
		b.reflectHas = fn
		b.reflectHasDone = true
	}
	return fn
}

func (b *vmRegExpBudget) ensureReflectConstruct(vm *goja.Runtime) goja.Callable {
	if vm == nil {
		return nil
	}
	if b != nil && b.reflectConstructDone {
		return b.reflectConstruct
	}
	var fn goja.Callable
	if reflectObj := vm.Get("Reflect"); reflectObj != nil && !goja.IsUndefined(reflectObj) {
		fn, _ = goja.AssertFunction(reflectObj.ToObject(vm).Get("construct"))
	}
	if b != nil {
		b.reflectConstruct = fn
		b.reflectConstructDone = true
	}
	return fn
}

func (b *vmRegExpBudget) ensureReflectOwnKeys(vm *goja.Runtime) goja.Callable {
	if vm == nil {
		return nil
	}
	if b != nil && b.reflectOwnKeysDone {
		return b.reflectOwnKeys
	}
	var fn goja.Callable
	if reflectObj := vm.Get("Reflect"); reflectObj != nil && !goja.IsUndefined(reflectObj) {
		fn, _ = goja.AssertFunction(reflectObj.ToObject(vm).Get("ownKeys"))
	}
	if b != nil {
		b.reflectOwnKeys = fn
		b.reflectOwnKeysDone = true
	}
	return fn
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
	vm                *goja.Runtime
	budget            *vmRegExpBudget
	regExpCtor        *goja.Object
	regExpProto       *goja.Object
	iterProto         *goja.Object
	iterProtoResolved bool
	origExec          goja.Callable
	origTest          goja.Callable
	origCompile       goja.Callable
	origSourceGetter  goja.Callable
	origGlobalGetter  goja.Callable
	origIgnoreGetter  goja.Callable
	origMultiGetter   goja.Callable
	origDotAllGetter  goja.Callable
	origUniGetter     goja.Callable
	origStickyGetter  goja.Callable
	origSymMatchAll   goja.Callable
	origSymReplace    goja.Callable
	origSymSplit      goja.Callable
	jsExecObj         *goja.Object
	rangeErrorCtor    goja.Value
	maxBytes          int64
	cache             map[regExpCacheKey]*compiledRegExpEntry
	receiverCache     map[*goja.Object]cachedRegExpReceiver
}

// installRegExpGuard wraps Goja's built-in RegExp execution entry points on vm
// before any user script executes so that:
//  1. Linear-time RE2-compatible patterns at lastIndex == 0 stay on Goja's RE2 fast path.
//  2. Non-RE2 patterns (backreferences, lookarounds) and matches starting at lastIndex > 0
//     (where Goja internally falls back to unguarded regexp2) run with a regexp2 MatchTimeout
//     bound to the active sandbox execution deadline.
//  3. User scripts cannot restore unguarded built-in regex methods or crash Goja via
//     tampered/null-prototype RegExp receivers.
func installRegExpGuard(vm *goja.Runtime, budget *vmRegExpBudget) bool {
	if vm == nil {
		return false
	}
	regExpCtorVal := vm.Get("RegExp")
	regExpCtor, ok := regExpCtorVal.(*goja.Object)
	if !ok {
		return false
	}
	regExpProto, ok := regExpCtor.Get("prototype").(*goja.Object)
	if !ok {
		return false
	}

	origExec, ok := goja.AssertFunction(regExpProto.Get("exec"))
	if !ok {
		return false
	}
	origTest, _ := goja.AssertFunction(regExpProto.Get("test"))

	objCtorVal := vm.Get("Object")
	objCtor, ok := objCtorVal.(*goja.Object)
	if !ok {
		return false
	}
	getDesc, ok := goja.AssertFunction(objCtor.Get("getOwnPropertyDescriptor"))
	if !ok {
		return false
	}
	getProtoGetter := func(prop string) goja.Callable {
		descVal, err := getDesc(objCtor, regExpProto, vm.ToValue(prop))
		if err != nil || descVal == nil || goja.IsUndefined(descVal) || goja.IsNull(descVal) {
			return nil
		}
		getter, _ := goja.AssertFunction(descVal.ToObject(vm).Get("get"))
		return getter
	}
	origSourceGetter := getProtoGetter("source")
	origGlobalGetter := getProtoGetter("global")
	origIgnoreGetter := getProtoGetter("ignoreCase")
	origMultiGetter := getProtoGetter("multiline")
	origDotAllGetter := getProtoGetter("dotAll")
	origUniGetter := getProtoGetter("unicode")
	origStickyGetter := getProtoGetter("sticky")

	origCompile, _ := goja.AssertFunction(regExpProto.Get("compile"))
	origSymMatchAll, _ := goja.AssertFunction(regExpProto.GetSymbol(goja.SymMatchAll))
	origSymReplace, _ := goja.AssertFunction(regExpProto.GetSymbol(goja.SymReplace))
	origSymSplit, _ := goja.AssertFunction(regExpProto.GetSymbol(goja.SymSplit))

	g := &regExpGuard{
		vm:               vm,
		budget:           budget,
		regExpCtor:       regExpCtor,
		regExpProto:      regExpProto,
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
		origSymMatchAll:  origSymMatchAll,
		origSymReplace:   origSymReplace,
		origSymSplit:     origSymSplit,
		rangeErrorCtor:   budget.ensureRangeErrorCtor(vm),
		maxBytes:         budget.allocLimit(),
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

	// Wrap and harden Symbol.replace and Symbol.split to prevent Goja's generic
	// paths from nil-dereferencing when a script deletes or nulls out exec, and
	// to bound replacement/split output size against defaultMaxJSAllocBytes.
	if origSymReplace != nil {
		_ = regExpProto.DefineDataPropertySymbol(goja.SymReplace, vm.ToValue(g.jsSymbolReplace), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	if origSymSplit != nil {
		_ = regExpProto.DefineDataPropertySymbol(goja.SymSplit, vm.ToValue(g.jsSymbolSplit), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	return true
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

func (g *regExpGuard) resolveIterProto() *goja.Object {
	if g.iterProtoResolved {
		return g.iterProto
	}
	if g.origSymMatchAll == nil || g.regExpCtor == nil {
		g.iterProtoResolved = true
		return nil
	}
	dummyRx, err := g.vm.New(g.regExpCtor, g.vm.ToValue("(?:)"), g.vm.ToValue("g"))
	if err != nil || dummyRx == nil {
		return nil
	}
	// Shadow flags, constructor, lastIndex, and [Symbol.match] as own data
	// properties so user tampering on RegExp.prototype or RegExp[Symbol.species]
	// cannot interfere with obtaining %RegExpStringIteratorPrototype%.
	_ = dummyRx.DefineDataProperty("flags", g.vm.ToValue("g"), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = dummyRx.DefineDataProperty("constructor", goja.Undefined(), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = dummyRx.DefineDataProperty("lastIndex", g.vm.ToValue(0), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = dummyRx.DefineDataPropertySymbol(goja.SymMatch, g.vm.ToValue(true), goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	sampleIter, err := g.origSymMatchAll(dummyRx, g.vm.ToValue(""))
	if err != nil || sampleIter == nil {
		return nil
	}
	if sampleObj, ok := sampleIter.(*goja.Object); ok {
		g.iterProto = sampleObj.Prototype()
	}
	g.iterProtoResolved = true
	return g.iterProto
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
	if iterProto := g.resolveIterProto(); iterProto != nil {
		iter = g.vm.CreateObject(iterProto)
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

type jsStringUTF16View struct {
	str          string
	ascii        bool
	utf16Len     int
	u16Loaded    bool
	u16          []uint16
	lastUTF16Pos int
	lastByteOff  int
}

func newJSStringUTF16View(s string) jsStringUTF16View {
	u16Len, nonASCII := stringUTF16Stats(s)
	return jsStringUTF16View{str: s, ascii: !nonASCII, utf16Len: int(u16Len)}
}

func (v *jsStringUTF16View) ensureU16() {
	if v.ascii || v.u16Loaded {
		return
	}
	v.u16 = utf16.Encode([]rune(v.str))
	v.u16Loaded = true
}

func (v *jsStringUTF16View) slice(start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > v.utf16Len {
		end = v.utf16Len
	}
	if start >= end {
		return ""
	}
	if v.ascii {
		return v.str[start:end]
	}
	v.ensureU16()
	return string(utf16.Decode(v.u16[start:end]))
}

func (v *jsStringUTF16View) advance(pos int64, unicode bool) int64 {
	next := pos + 1
	if !unicode || v.ascii || pos < 0 || next >= int64(v.utf16Len) {
		return next
	}
	v.ensureU16()
	first := v.u16[pos]
	second := v.u16[next]
	if first >= 0xD800 && first <= 0xDBFF && second >= 0xDC00 && second <= 0xDFFF {
		return next + 1
	}
	return next
}

func (v *jsStringUTF16View) byteOffset(utf16Pos int) int {
	if utf16Pos <= 0 {
		return 0
	}
	if v.ascii {
		if utf16Pos >= len(v.str) {
			return len(v.str)
		}
		return utf16Pos
	}
	u16Idx := 0
	byteOff := 0
	if utf16Pos >= v.lastUTF16Pos {
		u16Idx = v.lastUTF16Pos
		byteOff = v.lastByteOff
	}
	for byteOff < len(v.str) && u16Idx < utf16Pos {
		r, sz := utf8.DecodeRuneInString(v.str[byteOff:])
		if r > 0xFFFF {
			u16Idx += 2
		} else {
			u16Idx++
		}
		byteOff += sz
	}
	v.lastUTF16Pos = u16Idx
	v.lastByteOff = byteOff
	return byteOff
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

	str := jsToStringChecked(g.vm, call.Argument(0))
	strVal := g.vm.ToValue(str)
	replaceVal := call.Argument(1)
	replaceFn, functionalReplace := goja.AssertFunction(replaceVal)
	var replaceStr string
	var repBytes, repUTF16 int64
	var repNonASCII, hasDollar bool
	if !functionalReplace {
		replaceStr = jsToStringChecked(g.vm, replaceVal)
		hasDollar = strings.ContainsRune(replaceStr, '$')
		repBytes, repUTF16, repNonASCII = jsStringAllocBytes(replaceStr)
	}

	global := thisObj.Get("global").ToBoolean()
	fullUnicode := false
	if global {
		fullUnicode = thisObj.Get("unicode").ToBoolean()
		setLastIndex(thisObj, 0)
	}

	view := newJSStringUTF16View(str)
	maxBytes := g.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSAllocBytes
	}
	maxMatches := maxJSElems(maxBytes)

	var results []*goja.Object
	var bufferedMatchBytes int64
	for {
		if len(results)&1023 == 0 {
			g.checkDeadline()
		}
		res := g.regExpExecAbstract(thisObj, strVal)
		if res == nil || goja.IsNull(res) {
			break
		}
		resObj := res.ToObject(g.vm)
		results = append(results, resObj)
		nCaps := toJSLength(resObj.Get("length"))
		if nCaps < 1 {
			nCaps = 1
		}
		bufferedMatchBytes += 256 + nCaps*32
		if int64(len(results)) > maxMatches || bufferedMatchBytes > maxBytes {
			throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
		}
		if !functionalReplace && !hasDollar {
			nMatches := int64(len(results))
			if repBytes > 0 && nMatches > maxBytes/repBytes {
				throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
			}
			if (repNonASCII || !view.ascii) && repUTF16 > 0 && nMatches > (maxBytes/2)/repUTF16 {
				throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
			}
		}
		if !global {
			break
		}
		m0 := resObj.Get("0")
		matchStr := ""
		if m0 != nil && !goja.IsUndefined(m0) {
			matchStr = jsToStringChecked(g.vm, m0)
		}
		if len(matchStr) == 0 {
			thisIdx := jsToLength(thisObj.Get("lastIndex"))
			setLastIndex(thisObj, view.advance(thisIdx, fullUnicode))
		}
	}

	if len(results) == 0 {
		return strVal
	}

	b := newBoundedStringBuilder(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
	nextSourcePos := 0
	for i, resObj := range results {
		if i&1023 == 0 {
			g.checkDeadline()
		}
		nCaptures := toJSLength(resObj.Get("length")) - 1
		if nCaptures < 0 {
			nCaptures = 0
		}
		matched := jsToStringChecked(g.vm, resObj.Get("0"))
		posRaw, posInf := toJSIntegerOrInfinity(resObj.Get("index"))
		var pos int
		if posInf < 0 || posRaw < 0 {
			pos = 0
		} else if posInf > 0 || posRaw > int64(view.utf16Len) {
			pos = view.utf16Len
		} else {
			pos = int(posRaw)
		}

		var captures []goja.Value
		if nCaptures > 0 {
			if nCaptures > maxMatches {
				throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
			}
			captures = make([]goja.Value, int(nCaptures))
			for n := int64(1); n <= nCaptures; n++ {
				capV := resObj.Get(intKey(n))
				if capV != nil && !goja.IsUndefined(capV) {
					capV = g.vm.ToValue(jsToStringChecked(g.vm, capV))
				}
				captures[n-1] = capV
			}
		}
		namedCaptures := resObj.Get("groups")

		if pos >= nextSourcePos {
			b.writeString(view.slice(nextSourcePos, pos))
			if functionalReplace {
				args := make([]goja.Value, 0, 3+len(captures)+1)
				args = append(args, g.vm.ToValue(matched))
				args = append(args, captures...)
				args = append(args, g.vm.ToValue(pos), strVal)
				if namedCaptures != nil && !goja.IsUndefined(namedCaptures) {
					args = append(args, namedCaptures)
				}
				repVal, err := replaceFn(goja.Undefined(), args...)
				if err != nil {
					rethrowGojaErr(g.vm, err)
				}
				b.writeString(jsToStringChecked(g.vm, repVal))
			} else {
				if namedCaptures != nil && !goja.IsUndefined(namedCaptures) {
					namedCaptures = namedCaptures.ToObject(g.vm)
				}
				if !hasDollar {
					b.writeString(replaceStr)
				} else {
					expandReplacementTemplate(b, replaceStr, matched, str, view.byteOffset(pos), captures, namedCaptures)
				}
			}
			matchedU16, _ := stringUTF16Stats(matched)
			nextSourcePos = pos + int(matchedU16)
		} else if functionalReplace {
			// Per ES spec, replacer function is still invoked even if pos < nextSourcePos.
			args := make([]goja.Value, 0, 3+len(captures)+1)
			args = append(args, g.vm.ToValue(matched))
			args = append(args, captures...)
			args = append(args, g.vm.ToValue(pos), strVal)
			if namedCaptures != nil && !goja.IsUndefined(namedCaptures) {
				args = append(args, namedCaptures)
			}
			if _, err := replaceFn(goja.Undefined(), args...); err != nil {
				rethrowGojaErr(g.vm, err)
			}
		}
	}

	if nextSourcePos < view.utf16Len {
		b.writeString(view.slice(nextSourcePos, view.utf16Len))
	}
	return g.vm.ToValue(b.String())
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
	species := g.resolveSpeciesCtor(thisObj)
	if species == g.regExpCtor {
		if _, ok := goja.AssertFunction(g.regExpProto.Get("exec")); !ok {
			panic(g.vm.NewTypeError("exec is not a function"))
		}
	}

	str := jsToStringChecked(g.vm, call.Argument(0))
	strVal := g.vm.ToValue(str)
	flagsVal := thisObj.Get("flags")
	flags := ""
	if flagsVal != nil && !goja.IsUndefined(flagsVal) {
		flags = jsToStringChecked(g.vm, flagsVal)
	}
	unicodeMatching := strings.ContainsRune(flags, 'u')
	newFlags := flags
	if !strings.ContainsRune(flags, 'y') {
		newFlags += "y"
	}

	splitter, err := g.vm.New(species, thisObj, g.vm.ToValue(newFlags))
	if err != nil {
		rethrowGojaErr(g.vm, err)
	}

	lim := uint32(math.MaxUint32)
	if limArg := call.Argument(1); limArg != nil && !goja.IsUndefined(limArg) {
		lim = toJSUint32(limArg)
	}
	if lim == 0 {
		return g.vm.NewArray()
	}

	view := newJSStringUTF16View(str)
	if view.utf16Len == 0 {
		z := g.regExpExecAbstract(splitter, strVal)
		if z != nil && !goja.IsNull(z) {
			return g.vm.NewArray()
		}
		return g.vm.NewArray("")
	}

	maxBytes := g.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSAllocBytes
	}
	maxElems := maxJSElems(maxBytes)

	var elems []any
	var totalBytes int64
	appendElem := func(v any, strBytes int64) bool {
		if int64(len(elems)) >= maxElems {
			throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.split]", maxBytes)
		}
		totalBytes += strBytes
		if totalBytes > maxBytes {
			throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.split]", maxBytes)
		}
		elems = append(elems, v)
		return uint32(len(elems)) >= lim
	}

	p := int64(0)
	q := int64(0)
	size := int64(view.utf16Len)
	iter := 0
	for q < size {
		if iter&1023 == 0 {
			g.checkDeadline()
		}
		iter++
		setLastIndex(splitter, q)
		z := g.regExpExecAbstract(splitter, strVal)
		if z == nil || goja.IsNull(z) {
			q = view.advance(q, unicodeMatching)
			continue
		}
		e := jsToLength(splitter.Get("lastIndex"))
		if e > size {
			e = size
		}
		if e == p {
			q = view.advance(q, unicodeMatching)
			continue
		}
		part := view.slice(int(p), int(q))
		if appendElem(part, int64(len(part))) {
			return g.vm.NewArray(elems...)
		}
		p = e
		zObj := z.ToObject(g.vm)
		nCaptures := toJSLength(zObj.Get("length")) - 1
		if nCaptures < 0 {
			nCaptures = 0
		}
		for i := int64(1); i <= nCaptures; i++ {
			if i&1023 == 0 {
				g.checkDeadline()
			}
			nextCap := zObj.Get(intKey(i))
			var capBytes int64
			if nextCap != nil && !goja.IsUndefined(nextCap) {
				if cs, ok := nextCap.Export().(string); ok {
					capBytes = int64(len(cs))
				}
			}
			if appendElem(nextCap, capBytes) {
				return g.vm.NewArray(elems...)
			}
		}
		q = p
	}

	tail := view.slice(int(p), int(size))
	appendElem(tail, int64(len(tail)))
	return g.vm.NewArray(elems...)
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
