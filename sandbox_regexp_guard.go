package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"math"
	"regexp"
	"regexp/syntax"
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
	bigIntTainted        bool
	bigIntHelperName     string
	bigIntOps            *bigIntRuntimeOps
	rangeErrorCtor       goja.Value
	reflectHas           goja.Callable
	reflectHasDone       bool
	reflectConstruct     goja.Callable
	reflectConstructDone bool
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
	isRE2            bool
	re2              *regexp.Regexp
	canMatchZeroLen  bool
	hasNamedCaptures bool
	rx2              *regexp2.Regexp
	rx2NonSticky     *regexp2.Regexp
	rx2NonStickyErr  error
	err              error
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
	argScratch        [1]goja.Value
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

	re2, canMatchZeroLen := compileRE2Pattern(patternStr, key.multiline, key.dotAll, key.ignoreCase, key.unicode)
	hasNamed := hasNamedCaptureSyntax(key.source)
	if !hasNamed && re2 != nil {
		for _, name := range re2.SubexpNames() {
			if name != "" {
				hasNamed = true
				break
			}
		}
	}
	entry := &compiledRegExpEntry{
		isRE2:            re2 != nil,
		re2:              re2,
		canMatchZeroLen:  canMatchZeroLen,
		hasNamedCaptures: hasNamed,
	}
	g.cache[key] = entry
	return entry
}

func compileRegexp2ForKey(key regExpCacheKey, anchorSticky bool) (*regexp2.Regexp, error) {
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
	if anchorSticky && key.sticky {
		patternStr = `\G(?:` + patternStr + `)`
	}
	return regexp2.Compile(patternStr, opts)
}

func (g *regExpGuard) ensureRegexp2(key regExpCacheKey, entry *compiledRegExpEntry) *regexp2.Regexp {
	if entry.rx2 != nil || entry.err != nil {
		return entry.rx2
	}
	rx, err := compileRegexp2ForKey(key, true)
	entry.rx2 = rx
	entry.err = err
	return rx
}

func (g *regExpGuard) ensureRegexp2NonSticky(key regExpCacheKey, entry *compiledRegExpEntry) (*regexp2.Regexp, error) {
	if !key.sticky {
		rx := g.ensureRegexp2(key, entry)
		return rx, entry.err
	}
	if entry.rx2NonSticky != nil || entry.rx2NonStickyErr != nil {
		return entry.rx2NonSticky, entry.rx2NonStickyErr
	}
	rx, err := compileRegexp2ForKey(key, false)
	entry.rx2NonSticky = rx
	entry.rx2NonStickyErr = err
	return rx, err
}

func compileRE2Pattern(patternStr string, multiline, dotAll, ignoreCase, unicode bool) (*regexp.Regexp, bool) {
	re2Str, err := parser.TransformRegExp(patternStr, dotAll, unicode)
	if err != nil {
		return nil, true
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
	re, err := regexp.Compile(re2Str)
	if err != nil {
		return nil, true
	}
	canMatchZeroLen := true
	if parsed, parseErr := syntax.Parse(re2Str, syntax.Perl); parseErr == nil {
		canMatchZeroLen = syntaxCanMatchZeroLength(parsed)
	}
	return re, canMatchZeroLen
}

func syntaxCanMatchZeroLength(re *syntax.Regexp) bool {
	if re == nil {
		return true
	}
	switch re.Op {
	case syntax.OpNoMatch:
		return false
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary,
		syntax.OpStar, syntax.OpQuest:
		return true
	case syntax.OpLiteral:
		return len(re.Rune) == 0
	case syntax.OpCharClass, syntax.OpAnyCharNotNL, syntax.OpAnyChar:
		return false
	case syntax.OpCapture, syntax.OpPlus:
		return len(re.Sub) == 0 || syntaxCanMatchZeroLength(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min == 0 {
			return true
		}
		return len(re.Sub) == 0 || syntaxCanMatchZeroLength(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if !syntaxCanMatchZeroLength(sub) {
				return false
			}
		}
		return true
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			if syntaxCanMatchZeroLength(sub) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func hasNamedCaptureSyntax(src string) bool {
	for i := 0; i+3 < len(src); i++ {
		if src[i] == '(' && src[i+1] == '?' && src[i+2] == '<' && src[i+3] != '=' && src[i+3] != '!' {
			return true
		}
	}
	return false
}

func canonicalRegExpFlags(key regExpCacheKey) string {
	var buf [6]byte
	n := 0
	if key.global {
		buf[n] = 'g'
		n++
	}
	if key.ignoreCase {
		buf[n] = 'i'
		n++
	}
	if key.multiline {
		buf[n] = 'm'
		n++
	}
	if key.dotAll {
		buf[n] = 's'
		n++
	}
	if key.unicode {
		buf[n] = 'u'
		n++
	}
	if key.sticky {
		buf[n] = 'y'
		n++
	}
	return string(buf[:n])
}

func isCleanUTF8ForRE2(s string, unicode bool) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == utf8.RuneError || (r >= 0xD800 && r <= 0xDFFF) {
			return false
		}
		if !unicode && r > 0xFFFF {
			return false
		}
	}
	return true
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
			g.argScratch[0] = targetJSVal
			res, err := g.origExec(thisObj, g.argScratch[:]...)
			g.argScratch[0] = nil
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
		if !key.global && !key.sticky && entry.re2 != nil {
			targetStr := targetJSVal.ToString().String()
			if isASCIIString(targetStr) || isCleanUTF8ForRE2(targetStr, key.unicode) {
				matched := entry.re2.MatchString(targetStr)
				g.checkDeadline()
				return g.vm.ToValue(matched)
			}
		}
		if (!key.global && !key.sticky) || jsToLength(lastIdxVal) == 0 {
			g.argScratch[0] = targetJSVal
			res, err := g.origTest(thisObj, g.argScratch[:]...)
			g.argScratch[0] = nil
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
	execVal := thisObj.Get("exec")
	if _, ok := goja.AssertFunction(execVal); !ok {
		panic(g.vm.NewTypeError("exec is not a function"))
	}
	execObj, _ := execVal.(*goja.Object)

	arg0 := call.Argument(0)
	_, arg0IsObj := arg0.(*goja.Object)
	str := jsToStringChecked(g.vm, arg0)
	strVal := g.vm.ToValue(str)
	replaceVal := call.Argument(1)
	replaceFn, functionalReplace := goja.AssertFunction(replaceVal)
	_, repValIsObj := replaceVal.(*goja.Object)
	argCouldMutate := arg0IsObj || (!functionalReplace && repValIsObj)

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

	if execObj == g.jsExecObj && !argCouldMutate && thisObj != g.regExpProto && isRegExpObject(thisObj) {
		cached := g.resolveReceiver(thisObj)
		key := cached.key
		entry := cached.entry
		if !key.sticky && !entry.hasNamedCaptures && key.global == global && (!global || key.unicode == fullUnicode) {
			canFastPath := true
			if !global {
				if _, isObj := thisObj.Get("lastIndex").(*goja.Object); isObj {
					canFastPath = false
				}
			}
			if canFastPath {
				return g.jsSymbolReplaceFast(
					key, entry, str, strVal, &view, global, fullUnicode,
					replaceFn, functionalReplace, replaceStr, hasDollar,
					repBytes, repUTF16, repNonASCII, maxBytes, maxMatches,
				)
			}
		}
	}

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

func rx2GroupString(str string, ascii, unicode bool, u16 []uint16, runes []rune, start, end int) string {
	switch {
	case ascii:
		return str[start:end]
	case !unicode:
		return string(utf16.Decode(u16[start:end]))
	default:
		return string(runes[start:end])
	}
}

type rx2ReplaceSpan struct {
	start int   // UTF-16 start offset
	end   int   // UTF-16 end offset
	caps  []int // pairs of raw rx2 (start, end), -1 if unmatched
}

func (g *regExpGuard) jsSymbolReplaceFast(
	key regExpCacheKey,
	entry *compiledRegExpEntry,
	str string,
	strVal goja.Value,
	view *jsStringUTF16View,
	global bool,
	fullUnicode bool,
	replaceFn goja.Callable,
	functionalReplace bool,
	replaceStr string,
	hasDollar bool,
	repBytes, repUTF16 int64,
	repNonASCII bool,
	maxBytes, maxMatches int64,
) goja.Value {
	// RE2 fast path: linear-time full-string scan without per-match JS objects.
	// When global && canMatchZeroLen, Go's FindAll skips zero-length matches at
	// prevMatchEnd whereas ES6 Symbol.replace accepts them, so route those to
	// the non-sticky regexp2 sub-path below.
	if entry.isRE2 && entry.re2 != nil && (!global || !entry.canMatchZeroLen) && (view.ascii || isCleanUTF8ForRE2(str, fullUnicode)) {
		g.checkDeadline()
		numSubexp := entry.re2.NumSubexp()
		var matches [][]int
		if !global {
			var loc []int
			if numSubexp == 0 {
				loc = entry.re2.FindStringIndex(str)
			} else {
				loc = entry.re2.FindStringSubmatchIndex(str)
			}
			if loc != nil {
				matches = [][]int{loc}
			}
		} else {
			limit := maxMatches + 1
			if limit > math.MaxInt {
				limit = math.MaxInt
			}
			if numSubexp == 0 {
				matches = entry.re2.FindAllStringIndex(str, int(limit))
			} else {
				matches = entry.re2.FindAllStringSubmatchIndex(str, int(limit))
			}
		}

		if len(matches) == 0 {
			return strVal
		}
		nMatches := int64(len(matches))
		nCaps := int64(numSubexp + 1)
		if nMatches > maxMatches || nMatches > maxBytes/(256+nCaps*32) {
			throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
		}
		if !functionalReplace && !hasDollar {
			if repBytes > 0 && nMatches > maxBytes/repBytes {
				throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
			}
			if (repNonASCII || !view.ascii) && repUTF16 > 0 && nMatches > (maxBytes/2)/repUTF16 {
				throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
			}
		}

		b := newBoundedStringBuilder(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
		nextByte := 0
		if !functionalReplace && !hasDollar {
			for i, m := range matches {
				if i&1023 == 0 {
					g.checkDeadline()
				}
				if m[0] > nextByte {
					b.writeString(str[nextByte:m[0]])
				}
				b.writeString(replaceStr)
				nextByte = m[1]
			}
			if nextByte < len(str) {
				b.writeString(str[nextByte:])
			}
			return g.vm.ToValue(b.String())
		}

		var captures []goja.Value
		if numSubexp > 0 {
			captures = make([]goja.Value, numSubexp)
		}
		var args []goja.Value
		if functionalReplace {
			args = make([]goja.Value, 0, 3+numSubexp)
		}
		lastByteOff, lastU16Pos := 0, 0
		for i, m := range matches {
			if i&1023 == 0 {
				g.checkDeadline()
			}
			mStart, mEnd := m[0], m[1]
			if mStart > nextByte {
				b.writeString(str[nextByte:mStart])
			}
			matched := str[mStart:mEnd]
			for c := 1; c <= numSubexp; c++ {
				cs, ce := m[2*c], m[2*c+1]
				if cs < 0 || ce < 0 {
					captures[c-1] = goja.Undefined()
				} else {
					captures[c-1] = g.vm.ToValue(str[cs:ce])
				}
			}
			if functionalReplace {
				pos := mStart
				if !view.ascii {
					for lastByteOff < mStart {
						r, sz := utf8.DecodeRuneInString(str[lastByteOff:])
						if r > 0xFFFF {
							lastU16Pos += 2
						} else {
							lastU16Pos++
						}
						lastByteOff += sz
					}
					pos = lastU16Pos
				}
				args = args[:0]
				args = append(args, g.vm.ToValue(matched))
				args = append(args, captures...)
				args = append(args, g.vm.ToValue(pos), strVal)
				repVal, err := replaceFn(goja.Undefined(), args...)
				if err != nil {
					rethrowGojaErr(g.vm, err)
				}
				b.writeString(jsToStringChecked(g.vm, repVal))
			} else {
				expandReplacementTemplate(b, replaceStr, matched, str, mStart, captures, nil)
			}
			nextByte = mEnd
		}
		if nextByte < len(str) {
			b.writeString(str[nextByte:])
		}
		return g.vm.ToValue(b.String())
	}

	// Non-sticky regexp2 fast path: jump directly to each match in Go with
	// MatchTimeout enforcement and without allocating per-match JS arrays.
	rx2, rxErr := g.ensureRegexp2NonSticky(key, entry)
	if rx2 == nil {
		panic(g.vm.NewGoError(rxErr))
	}
	var targetCache *cachedRegExpTarget
	if g.budget != nil && g.budget.ctx != nil {
		targetCache = &g.budget.targetCache
	}
	ascii, utf16Len, runes, u16, posMap := prepareRegExpTarget(targetCache, str, fullUnicode)

	var spans []rx2ReplaceSpan
	var bufferedMatchBytes int64
	q := int64(0)
	size := int64(utf16Len)
	iter := 0
	for q <= size {
		if iter&1023 == 0 {
			g.checkDeadline()
		}
		iter++

		var (
			startPos  int
			splitPair bool
			savedRune rune
		)
		if ascii || !fullUnicode {
			startPos = int(q)
		} else if q == size {
			startPos = len(runes)
		} else {
			startPos, splitPair = posMapReverseIndex(posMap, int(q))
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
			break
		}

		mStart := match.Index
		mEnd := match.Index + match.Length
		if !ascii && fullUnicode {
			mStart = posMap[mStart]
			mEnd = posMap[mEnd]
		}

		groups := match.Groups()
		nCaps := int64(len(groups))
		if nCaps < 1 {
			nCaps = 1
		}
		var caps []int
		if len(groups) > 1 {
			caps = make([]int, (len(groups)-1)*2)
			for ci := 1; ci < len(groups); ci++ {
				grp := groups[ci]
				if len(grp.Captures) == 0 {
					caps[(ci-1)*2] = -1
					caps[(ci-1)*2+1] = -1
				} else {
					caps[(ci-1)*2] = grp.Index
					caps[(ci-1)*2+1] = grp.Index + grp.Length
				}
			}
		}
		spans = append(spans, rx2ReplaceSpan{start: mStart, end: mEnd, caps: caps})
		bufferedMatchBytes += 256 + nCaps*32
		if int64(len(spans)) > maxMatches || bufferedMatchBytes > maxBytes {
			throwAllocRangeError(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
		}
		if !functionalReplace && !hasDollar {
			nMatches := int64(len(spans))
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
		if mEnd == mStart {
			q = view.advance(int64(mEnd), fullUnicode)
		} else {
			q = int64(mEnd)
		}
	}

	if len(spans) == 0 {
		return strVal
	}

	b := newBoundedStringBuilder(g.vm, g.rangeErrorCtor, "RegExp.prototype[Symbol.replace]", maxBytes)
	nextSourcePos := 0
	var captures []goja.Value
	var args []goja.Value
	for i, sp := range spans {
		if i&1023 == 0 {
			g.checkDeadline()
		}
		if sp.start > nextSourcePos {
			b.writeString(view.slice(nextSourcePos, sp.start))
		}
		if !functionalReplace && !hasDollar {
			b.writeString(replaceStr)
			nextSourcePos = sp.end
			continue
		}
		matched := view.slice(sp.start, sp.end)
		nCaptures := len(sp.caps) / 2
		if nCaptures > 0 {
			if cap(captures) < nCaptures {
				captures = make([]goja.Value, nCaptures)
			} else {
				captures = captures[:nCaptures]
			}
			for ci := 0; ci < nCaptures; ci++ {
				gs, ge := sp.caps[ci*2], sp.caps[ci*2+1]
				if gs < 0 || ge < 0 {
					captures[ci] = goja.Undefined()
				} else {
					captures[ci] = g.vm.ToValue(rx2GroupString(str, ascii, fullUnicode, u16, runes, gs, ge))
				}
			}
		} else {
			captures = captures[:0]
		}
		if functionalReplace {
			args = args[:0]
			args = append(args, g.vm.ToValue(matched))
			args = append(args, captures...)
			args = append(args, g.vm.ToValue(sp.start), strVal)
			repVal, err := replaceFn(goja.Undefined(), args...)
			if err != nil {
				rethrowGojaErr(g.vm, err)
			}
			b.writeString(jsToStringChecked(g.vm, repVal))
		} else {
			expandReplacementTemplate(b, replaceStr, matched, str, view.byteOffset(sp.start), captures, nil)
		}
		nextSourcePos = sp.end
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
	var protoExecObj *goja.Object
	if species == g.regExpCtor {
		execVal := g.regExpProto.Get("exec")
		if _, ok := goja.AssertFunction(execVal); !ok {
			panic(g.vm.NewTypeError("exec is not a function"))
		}
		protoExecObj, _ = execVal.(*goja.Object)
	}

	str := jsToStringChecked(g.vm, call.Argument(0))
	strVal := g.vm.ToValue(str)
	flagsVal := thisObj.Get("flags")
	flags := ""
	if flagsVal != nil && !goja.IsUndefined(flagsVal) {
		flags = jsToStringChecked(g.vm, flagsVal)
	}
	unicodeMatching := strings.ContainsRune(flags, 'u')

	limArg := call.Argument(1)
	_, limIsObj := limArg.(*goja.Object)
	if species == g.regExpCtor && protoExecObj == g.jsExecObj && !limIsObj && thisObj != g.regExpProto && isRegExpObject(thisObj) {
		cached := g.resolveReceiver(thisObj)
		key := cached.key
		entry := cached.entry
		if flags == canonicalRegExpFlags(key) {
			lim := uint32(math.MaxUint32)
			if limArg != nil && !goja.IsUndefined(limArg) {
				lim = toJSUint32(limArg)
			}
			if lim == 0 {
				return g.vm.NewArray()
			}
			return g.jsSymbolSplitFast(key, entry, str, unicodeMatching, lim)
		}
	}

	newFlags := flags
	if !strings.ContainsRune(flags, 'y') {
		newFlags += "y"
	}

	splitter, err := g.vm.New(species, thisObj, g.vm.ToValue(newFlags))
	if err != nil {
		rethrowGojaErr(g.vm, err)
	}

	lim := uint32(math.MaxUint32)
	if limArg != nil && !goja.IsUndefined(limArg) {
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

func (g *regExpGuard) jsSymbolSplitFast(key regExpCacheKey, entry *compiledRegExpEntry, str string, unicodeMatching bool, lim uint32) goja.Value {
	view := newJSStringUTF16View(str)
	if view.utf16Len == 0 {
		var matched bool
		if entry.isRE2 && entry.re2 != nil {
			matched = entry.re2.MatchString("")
		} else {
			rx2, rxErr := g.ensureRegexp2NonSticky(key, entry)
			if rx2 == nil {
				panic(g.vm.NewGoError(rxErr))
			}
			remaining, ctx, timeoutMsg := g.remainingBudget()
			rx2.MatchTimeout = remaining
			m, err := rx2.FindRunesMatchStartingAt(nil, 0)
			if err != nil {
				g.interruptTimeout(timeoutMsg)
			}
			if ctx != nil && ctx.Err() != nil {
				g.interruptTimeout(timeoutMsg)
			}
			matched = m != nil
		}
		if matched {
			return g.vm.NewArray()
		}
		return g.vm.NewArray("")
	}

	maxBytes := g.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSAllocBytes
	}
	maxElems := maxJSElems(maxBytes)

	// RE2 fast path: single linear-time scan over str with bounded match count.
	if entry.isRE2 && entry.re2 != nil && (view.ascii || isCleanUTF8ForRE2(str, unicodeMatching)) {
		g.checkDeadline()
		matchBound := maxElems + 2
		if int64(lim) < maxElems {
			matchBound = int64(lim) + 2
		}
		if matchBound > math.MaxInt {
			matchBound = math.MaxInt
		}
		numSubexp := entry.re2.NumSubexp()
		var matches [][]int
		if numSubexp == 0 {
			matches = entry.re2.FindAllStringIndex(str, int(matchBound))
		} else {
			matches = entry.re2.FindAllStringSubmatchIndex(str, int(matchBound))
		}

		// Route non-ASCII zero-length matches to the non-sticky regexp2 sub-path
		// so UTF-16 code-unit / surrogate-pair advancement matches ES6 exactly.
		deferToRegexp2 := false
		if !view.ascii {
			for _, m := range matches {
				if m[0] == m[1] {
					deferToRegexp2 = true
					break
				}
			}
		}

		if !deferToRegexp2 {
			capHint := len(matches)*(1+numSubexp) + 1
			if int64(capHint) > int64(lim) {
				capHint = int(lim)
			}
			if int64(capHint) > maxElems {
				capHint = int(maxElems)
			}
			elems := make([]any, 0, capHint)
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

			pByte := 0
			strLen := len(str)
			for mi, m := range matches {
				if mi&1023 == 0 {
					g.checkDeadline()
				}
				mStart, mEnd := m[0], m[1]
				if mStart >= strLen {
					break
				}
				if mEnd == pByte {
					continue
				}
				part := str[pByte:mStart]
				if appendElem(part, int64(len(part))) {
					return g.vm.NewArray(elems...)
				}
				pByte = mEnd
				for c := 1; c <= numSubexp; c++ {
					cs, ce := m[2*c], m[2*c+1]
					if cs < 0 || ce < 0 {
						if appendElem(goja.Undefined(), 0) {
							return g.vm.NewArray(elems...)
						}
					} else {
						capStr := str[cs:ce]
						if appendElem(capStr, int64(len(capStr))) {
							return g.vm.NewArray(elems...)
						}
					}
				}
			}
			tail := str[pByte:]
			appendElem(tail, int64(len(tail)))
			return g.vm.NewArray(elems...)
		}
	}

	// Non-sticky regexp2 fast path: jump directly from match to match in Go
	// without per-character setLastIndex calls.
	rx2, rxErr := g.ensureRegexp2NonSticky(key, entry)
	if rx2 == nil {
		panic(g.vm.NewGoError(rxErr))
	}
	var targetCache *cachedRegExpTarget
	if g.budget != nil && g.budget.ctx != nil {
		targetCache = &g.budget.targetCache
	}
	ascii, utf16Len, runes, u16, posMap := prepareRegExpTarget(targetCache, str, unicodeMatching)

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
	size := int64(utf16Len)
	iter := 0
	for q < size {
		if iter&1023 == 0 {
			g.checkDeadline()
		}
		iter++

		var (
			startPos  int
			splitPair bool
			savedRune rune
		)
		if ascii || !unicodeMatching {
			startPos = int(q)
		} else {
			startPos, splitPair = posMapReverseIndex(posMap, int(q))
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
			break
		}

		mStart := int64(match.Index)
		mEnd := int64(match.Index + match.Length)
		if !ascii && unicodeMatching {
			mStart = int64(posMap[mStart])
			mEnd = int64(posMap[mEnd])
		}
		if mStart >= size {
			break
		}
		q = mStart
		e := mEnd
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
		groups := match.Groups()
		for i := 1; i < len(groups); i++ {
			if i&1023 == 0 {
				g.checkDeadline()
			}
			grp := groups[i]
			if len(grp.Captures) == 0 {
				if appendElem(goja.Undefined(), 0) {
					return g.vm.NewArray(elems...)
				}
				continue
			}
			capStr := rx2GroupString(str, ascii, unicodeMatching, u16, runes, grp.Index, grp.Index+grp.Length)
			if appendElem(capStr, int64(len(capStr))) {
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
