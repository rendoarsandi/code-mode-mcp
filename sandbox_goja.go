package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/dop251/goja"
)

type jsOpts struct {
	obj *goja.Object
}

func (o jsOpts) get(key string) (goja.Value, bool) {
	if o.obj == nil {
		return nil, false
	}
	v := o.obj.Get(key)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	return v, true
}

func (o jsOpts) optString(vm *goja.Runtime, key, sig string) (string, bool) {
	v, ok := o.get(key)
	if !ok {
		return "", false
	}
	s, ok := asJSString(v)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string", sig, key)))
	}
	return s, true
}

func (o jsOpts) optStringAlias(vm *goja.Runtime, sig string, keys ...string) (string, bool) {
	var (
		val   string
		found bool
	)
	for _, k := range keys {
		if s, ok := o.optString(vm, k, sig); ok && !found {
			val = s
			found = true
		}
	}
	return val, found
}

func (o jsOpts) optBool(vm *goja.Runtime, key, sig string) (bool, bool) {
	v, ok := o.get(key)
	if !ok {
		return false, false
	}
	b, ok := asJSBool(v)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a boolean", sig, key)))
	}
	return b, true
}

func (o jsOpts) optBoolAlias(vm *goja.Runtime, sig string, keys ...string) (bool, bool) {
	var (
		val   bool
		found bool
	)
	for _, k := range keys {
		if b, ok := o.optBool(vm, k, sig); ok && !found {
			val = b
			found = true
		}
	}
	return val, found
}

func optJSOptsAlias[T any](o jsOpts, parse func(key string, v goja.Value) T, keys ...string) (T, bool) {
	var (
		val   T
		found bool
	)
	for _, k := range keys {
		v, ok := o.get(k)
		if !ok {
			continue
		}
		parsed := parse(k, v)
		if !found {
			val = parsed
			found = true
		}
	}
	return val, found
}

const maxReportedUnknownOpts = 16

func (o jsOpts) rejectUnknown(vm *goja.Runtime, sig string, allowed ...string) {
	if o.obj == nil {
		return
	}
	if !isPlainObjectHandle(o.obj) {
		panic(vm.NewTypeError(sig + ": opts must be a plain object"))
	}
	keys := o.obj.Keys()
	if len(keys) == 0 {
		return
	}
	var unknown []string
	extraUnknown := 0
	for _, k := range keys {
		if !slices.Contains(allowed, k) {
			if len(unknown) < maxReportedUnknownOpts {
				unknown = append(unknown, k)
			} else {
				extraUnknown++
			}
		}
	}
	if len(unknown) == 0 {
		return
	}
	slices.Sort(unknown)
	quoted := make([]string, len(unknown))
	for i, k := range unknown {
		quoted[i] = strconv.Quote(k)
	}
	noun := "option"
	if len(unknown)+extraUnknown > 1 {
		noun = "options"
	}
	unknownText := strings.Join(quoted, ", ")
	if extraUnknown > 0 {
		unknownText = fmt.Sprintf("%s (+%d more)", unknownText, extraUnknown)
	}
	panic(vm.NewTypeError(fmt.Sprintf("%s: unknown %s %s (valid: %s)", sig, noun, unknownText, strings.Join(allowed, ", "))))
}

func isJSNullish(v goja.Value) bool {
	return v == nil || goja.IsUndefined(v) || goja.IsNull(v)
}

// tryGoja executes fn inside a Goja exception and interrupt boundary.
// Use this when invoking Goja operations (Export, Get, String, etc.) outside vm.RunProgram.
// Unrelated Go panics are re-panicked so they are not silently swallowed.
func tryGoja(vm *goja.Runtime, fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			switch e := r.(type) {
			case *goja.Exception:
				err = e
			case *goja.InterruptedError:
				err = e
			default:
				panic(r)
			}
		}
	}()
	if vm != nil {
		if exc := vm.Try(fn); exc != nil {
			return exc
		}
		return nil
	}
	fn()
	return nil
}

func parseStrictJSInt(v goja.Value) (int, bool) {
	if isJSNullish(v) {
		return 0, false
	}
	if _, ok := v.(*goja.Object); ok {
		return 0, false
	}
	switch n := v.Export().(type) {
	case int:
		return n, true
	case int64:
		if n < int64(math.MinInt) || n > int64(math.MaxInt) {
			return 0, false
		}
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		if n < float64(math.MinInt) || n >= float64(math.MaxInt) {
			if n != float64(math.MaxInt) || int64(math.MaxInt) == math.MaxInt64 {
				return 0, false
			}
		}
		return int(n), true
	default:
		return 0, false
	}
}

func requireJSInt(vm *goja.Runtime, v goja.Value, sig, param string) int {
	n, ok := parseStrictJSInt(v)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a finite integer", sig, param)))
	}
	return n
}

func requireJSPosInt(vm *goja.Runtime, v goja.Value, sig, param string) int {
	n, ok := parseStrictJSInt(v)
	if !ok || n <= 0 {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a positive finite integer", sig, param)))
	}
	return n
}

func optJSPosInt(vm *goja.Runtime, v goja.Value, sig, param string) (int, bool) {
	if isJSNullish(v) {
		return 0, false
	}
	return requireJSPosInt(vm, v, sig, param), true
}

func requireJSNonNegInt(vm *goja.Runtime, v goja.Value, sig, param string) int {
	n, ok := parseStrictJSInt(v)
	if !ok || n < 0 {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a non-negative finite integer", sig, param)))
	}
	return n
}

func optJSNonNegInt(vm *goja.Runtime, v goja.Value, sig, param string) (int, bool) {
	if isJSNullish(v) {
		return 0, false
	}
	return requireJSNonNegInt(vm, v, sig, param), true
}

func (o jsOpts) optInt(key string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	return parseStrictJSInt(v)
}

func (o jsOpts) optIntStrict(vm *goja.Runtime, key, sig string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	return requireJSInt(vm, v, sig, key), true
}

func (o jsOpts) optIntStrictAlias(vm *goja.Runtime, sig string, keys ...string) (int, bool) {
	var (
		val   int
		found bool
	)
	for _, k := range keys {
		if n, ok := o.optIntStrict(vm, k, sig); ok && !found {
			val = n
			found = true
		}
	}
	return val, found
}

func (o jsOpts) optPosInt(vm *goja.Runtime, key, sig string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	return requireJSPosInt(vm, v, sig, key), true
}

func (o jsOpts) optPosIntAlias(vm *goja.Runtime, sig string, keys ...string) (int, bool) {
	var (
		val   int
		found bool
	)
	for _, k := range keys {
		if n, ok := o.optPosInt(vm, k, sig); ok && !found {
			val = n
			found = true
		}
	}
	return val, found
}

func (o jsOpts) optNonNegInt(vm *goja.Runtime, key, sig string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	return requireJSNonNegInt(vm, v, sig, key), true
}

func (o jsOpts) optNonNegIntAlias(vm *goja.Runtime, sig string, keys ...string) (int, bool) {
	var (
		val   int
		found bool
	)
	for _, k := range keys {
		if n, ok := o.optNonNegInt(vm, k, sig); ok && !found {
			val = n
			found = true
		}
	}
	return val, found
}

func hasCustomCallableToString(vm *goja.Runtime, obj *goja.Object) bool {
	if obj == nil {
		return false
	}
	toStringVal := obj.Get("toString")
	if isJSNullish(toStringVal) {
		return false
	}
	if _, callable := goja.AssertFunction(toStringVal); !callable {
		return false
	}
	if vm != nil {
		if proto := vm.NewObject().Prototype(); proto != nil {
			if defaultToString := proto.Get("toString"); !isJSNullish(defaultToString) && toStringVal.StrictEquals(defaultToString) {
				return false
			}
		}
	}
	return true
}

func requireJSStringVal(vm *goja.Runtime, v goja.Value, fnSig, param string) string {
	if isJSNullish(v) {
		panic(vm.NewTypeError(fmt.Sprintf("%s requires %s", fnSig, param)))
	}
	obj, isObj := v.(*goja.Object)
	if !isObj {
		return v.String()
	}
	if isProxyObject(obj) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not a Proxy", fnSig, param)))
	}
	if isTypedArrayExportType(obj.ExportType()) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not a TypedArray", fnSig, param)))
	}
	if obj.ExportType() == gojaArrayBufferType {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not an ArrayBuffer", fnSig, param)))
	}
	switch obj.ClassName() {
	case "Array":
		switch param {
		case "command":
			panic(vm.NewTypeError(fmt.Sprintf("%s takes a single shell command string, not an args array", fnSig)))
		case "content", "replacement":
			panic(vm.NewTypeError(fmt.Sprintf(`%s: %s must be a string, not an array (use .join("\n") for line arrays)`, fnSig, param)))
		default:
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not an array", fnSig, param)))
		}
	case "RegExp":
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not a RegExp", fnSig, param)))
	}
	if _, isFunc := goja.AssertFunction(v); isFunc || obj.ClassName() == "Function" {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not a function", fnSig, param)))
	}
	if !hasCustomCallableToString(vm, obj) {
		switch param {
		case "content", "replacement":
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not an object (use JSON.stringify(...) for objects)", fnSig, param)))
		default:
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string, not an object", fnSig, param)))
		}
	}
	return v.String()
}

func requireJSStringArg(vm *goja.Runtime, call goja.FunctionCall, idx int, fnSig, param string) string {
	var v goja.Value
	if idx >= 0 && idx < len(call.Arguments) {
		v = call.Arguments[idx]
	}
	return requireJSStringVal(vm, v, fnSig, param)
}

func requireJSTrimmedStringVal(vm *goja.Runtime, v goja.Value, fnSig, param string) string {
	s := strings.TrimSpace(requireJSStringVal(vm, v, fnSig, param))
	if s == "" {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s cannot be empty", fnSig, param)))
	}
	return s
}

func requireJSTrimmedStringArg(vm *goja.Runtime, call goja.FunctionCall, idx int, fnSig, param string) string {
	var v goja.Value
	if idx >= 0 && idx < len(call.Arguments) {
		v = call.Arguments[idx]
	}
	return requireJSTrimmedStringVal(vm, v, fnSig, param)
}

func (o jsOpts) optStringSlice(vm *goja.Runtime, ctx context.Context, key, fnSig string) ([]string, bool) {
	v, ok := o.get(key)
	if !ok {
		return nil, false
	}
	return extractStringSlice(vm, ctx, v, fnSig, key), true
}

func (o jsOpts) optStringSliceAlias(vm *goja.Runtime, ctx context.Context, fnSig string, keys ...string) ([]string, bool) {
	var (
		val   []string
		found bool
	)
	for _, k := range keys {
		if ss, ok := o.optStringSlice(vm, ctx, k, fnSig); ok && !found {
			val = ss
			found = true
		}
	}
	return val, found
}

func formatJSVal(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	exported := normalizeExportedResult(v.Export(), 0)
	switch val := exported.(type) {
	case string:
		return val
	case int64, float64, bool:
		return fmt.Sprint(val)
	default:
		return marshalCompactNoEscape(val)
	}
}

func formatJSValCompact(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	exported := normalizeExportedResult(v.Export(), 0)
	switch val := exported.(type) {
	case string:
		return val
	case int64, float64, bool:
		return fmt.Sprint(val)
	default:
		return renderInlineResult(val)
	}
}

const (
	maxJSArrayLen     = 10000
	maxJSArrayInitCap = 64
	maxSHQuoteDepth   = 16
)

func jsArrayLength(vm *goja.Runtime, obj *goja.Object, maxLen int, fnSig string) int {
	lenVal := obj.Get("length")
	if lenVal == nil || goja.IsUndefined(lenVal) || goja.IsNull(lenVal) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: invalid array length", fnSig)))
	}
	f := lenVal.ToFloat()
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f {
		panic(vm.NewTypeError(fmt.Sprintf("%s: invalid array length %v", fnSig, f)))
	}
	if f > float64(maxLen) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: array length %.0f exceeds maximum of %d", fnSig, f, maxLen)))
	}
	return int(f)
}

func boundedSliceCap(n int) int {
	if n <= 0 {
		return 0
	}
	if n > maxJSArrayInitCap {
		return maxJSArrayInitCap
	}
	return n
}

func checkJSLoopCtx(vm *goja.Runtime, ctx context.Context, i int) {
	if ctx != nil && i&255 == 0 {
		if err := ctx.Err(); err != nil {
			panic(vm.NewGoError(err))
		}
	}
}

type jsStringArrayMode uint8

const (
	jsArraySkipNull jsStringArrayMode = iota
	jsArrayTrimSkipBlank
	jsArrayKeepEmpty
)

func extractJSStringArray(vm *goja.Runtime, ctx context.Context, obj *goja.Object, fnSig string, mode jsStringArrayMode) []string {
	n := jsArrayLength(vm, obj, maxJSArrayLen, fnSig)
	out := make([]string, 0, boundedSliceCap(n))
	for i := range n {
		checkJSLoopCtx(vm, ctx, i)
		item := obj.Get(strconv.Itoa(i))
		if item == nil || goja.IsUndefined(item) || goja.IsNull(item) {
			if mode == jsArrayKeepEmpty {
				out = append(out, "")
			}
			continue
		}
		s, ok := asJSString(item)
		if !ok {
			panic(vm.NewTypeError(fmt.Sprintf("%s: item at index %d must be a string", fnSig, i)))
		}
		if mode == jsArrayTrimSkipBlank {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func isJSArray(v goja.Value) (*goja.Object, bool) {
	if isJSNullish(v) {
		return nil, false
	}
	obj, ok := v.(*goja.Object)
	if !ok || obj.ClassName() != "Array" {
		return nil, false
	}
	return obj, true
}

func isPlainObjectHandle(obj *goja.Object) bool {
	if obj == nil || obj.ClassName() != "Object" {
		return false
	}
	// Check ExportType before Prototype so Proxies never fire getPrototypeOf traps.
	if obj.ExportType() != gojaPlainObjectMapType {
		return false
	}
	if proto := obj.Prototype(); proto != nil && proto.Prototype() != nil {
		return false
	}
	return true
}

func isJSPlainObject(v goja.Value) (*goja.Object, bool) {
	if isJSNullish(v) {
		return nil, false
	}
	obj, ok := v.(*goja.Object)
	if !ok || !isPlainObjectHandle(obj) {
		return nil, false
	}
	return obj, true
}

func optJSPlainObject(vm *goja.Runtime, v goja.Value, sig, param string) jsOpts {
	if isJSNullish(v) {
		return jsOpts{}
	}
	obj, ok := isJSPlainObject(v)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a plain object", sig, param)))
	}
	return jsOpts{obj}
}

func isJSRegExp(v goja.Value) bool {
	if isJSNullish(v) {
		return false
	}
	obj, ok := v.(*goja.Object)
	return ok && obj.ClassName() == "RegExp"
}

func rejectJSRegExp(vm *goja.Runtime, v goja.Value, label, param, hint string) {
	if !isJSRegExp(v) {
		return
	}
	msg := fmt.Sprintf("%s: %s must be a literal string, not a RegExp", label, param)
	if hint != "" {
		msg += " (" + hint + ")"
	}
	panic(vm.NewTypeError(msg))
}

func asJSString(v goja.Value) (string, bool) {
	if isJSNullish(v) {
		return "", false
	}
	if _, isObj := v.(*goja.Object); isObj {
		return "", false
	}
	s, ok := v.Export().(string)
	return s, ok
}

func asJSBool(v goja.Value) (bool, bool) {
	if isJSNullish(v) {
		return false, false
	}
	if _, isObj := v.(*goja.Object); isObj {
		return false, false
	}
	b, ok := v.Export().(bool)
	return b, ok
}

func asJSPositiveInt(v goja.Value) (int, bool) {
	if n, ok := parseStrictJSInt(v); ok && n > 0 {
		return n, true
	}
	return 0, false
}

func requireJSArray(vm *goja.Runtime, v goja.Value, fnSig string) *goja.Object {
	arrObj, ok := isJSArray(v)
	if !ok {
		panic(vm.NewTypeError(fnSig + ": first argument must be an array"))
	}
	return arrObj
}

func requireJSStringArray(vm *goja.Runtime, ctx context.Context, v goja.Value, fnSig string) []string {
	arrObj, ok := isJSArray(v)
	if !ok {
		panic(vm.NewTypeError(fnSig + ": first argument must be an array of strings"))
	}
	n := jsArrayLength(vm, arrObj, maxJSArrayLen, fnSig)
	out := make([]string, 0, boundedSliceCap(n))
	for i := range n {
		checkJSLoopCtx(vm, ctx, i)
		item := arrObj.Get(strconv.Itoa(i))
		s, ok := asJSString(item)
		if !ok {
			panic(vm.NewTypeError(fmt.Sprintf("%s: item at index %d must be a string", fnSig, i)))
		}
		out = append(out, s)
	}
	return out
}

func extractStringSlice(vm *goja.Runtime, ctx context.Context, v goja.Value, fnSig, param string) []string {
	if isJSNullish(v) {
		return nil
	}
	label := param
	if label == "" {
		label = "value"
	}
	if arrObj, ok := isJSArray(v); ok {
		n := jsArrayLength(vm, arrObj, maxJSArrayLen, fnSig)
		out := make([]string, 0, boundedSliceCap(n))
		for i := range n {
			checkJSLoopCtx(vm, ctx, i)
			item := arrObj.Get(strconv.Itoa(i))
			if isJSNullish(item) {
				continue
			}
			s, ok := asJSString(item)
			if !ok {
				panic(vm.NewTypeError(fmt.Sprintf("%s: %s[%d] must be a string", fnSig, label, i)))
			}
			out = append(out, s)
		}
		return out
	}
	if s, ok := asJSString(v); ok {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string or array of strings", fnSig, label)))
}

func parseRegexArg(vm *goja.Runtime, arg0 goja.Value, fnSig string) (string, *regexp.Regexp) {
	return parseRegexArgLabeled(vm, arg0, fnSig, "argument 1", "first argument")
}

func parseRegexArgWithLabel(vm *goja.Runtime, arg goja.Value, fnSig, label string) (string, *regexp.Regexp) {
	return parseRegexArgLabeled(vm, arg, fnSig, label, label)
}

func parseRegexArgLabeled(vm *goja.Runtime, arg0 goja.Value, fnSig, nullLabel, typeLabel string) (string, *regexp.Regexp) {
	if arg0 == nil || goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		panic(vm.NewTypeError(fmt.Sprintf("%s requires a string or RegExp as %s", fnSig, nullLabel)))
	}
	var rawPattern string
	if obj, ok := arg0.(*goja.Object); ok {
		if obj.ClassName() == "RegExp" {
			srcVal := obj.Get("source")
			if isJSNullish(srcVal) {
				panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a valid RegExp with a source property", fnSig, typeLabel)))
			}
			src := srcVal.String()
			flags := ""
			if fv := obj.Get("flags"); !isJSNullish(fv) {
				fs, ok := asJSString(fv)
				if !ok {
					panic(vm.NewTypeError(fmt.Sprintf("%s: %s flags must be a string", fnSig, typeLabel)))
				}
				flags = fs
			}
			hasI, hasM := parseRegexFlags(vm, flags, fnSig, typeLabel+" flags")
			prefix := ""
			if hasI {
				prefix += "i"
			}
			if hasM {
				prefix += "m"
			}
			if prefix != "" {
				rawPattern = "(?" + prefix + ")" + src
			} else {
				rawPattern = src
			}
		} else {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string or RegExp", fnSig, typeLabel)))
		}
	} else if _, ok := arg0.Export().(string); ok {
		rawPattern = arg0.String()
	} else {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string or RegExp", fnSig, typeLabel)))
	}
	re, err := regexp.Compile(rawPattern)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%s invalid regex %q: %w", fnSig, rawPattern, err)))
	}
	return rawPattern, re
}

func parseRegexFlags(vm *goja.Runtime, flags, fnSig, optLabel string) (hasI, hasM bool) {
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case 'i':
			if hasI {
				panic(vm.NewTypeError(fmt.Sprintf("%s: duplicate regex flag %q in %s (supported: i, m)", fnSig, "i", optLabel)))
			}
			hasI = true
		case 'm':
			if hasM {
				panic(vm.NewTypeError(fmt.Sprintf("%s: duplicate regex flag %q in %s (supported: i, m)", fnSig, "m", optLabel)))
			}
			hasM = true
		default:
			r, _ := utf8.DecodeRuneInString(flags[i:])
			panic(vm.NewTypeError(fmt.Sprintf("%s: unsupported regex flag %q in %s (supported: i, m)", fnSig, r, optLabel)))
		}
	}
	return hasI, hasM
}

func applyRegexOptFlags(vm *goja.Runtime, rawPattern string, re *regexp.Regexp, ignoreCase bool, flags string, fnSig string) (string, *regexp.Regexp) {
	hasI, hasM := parseRegexFlags(vm, flags, fnSig, "flags option")
	prefix := ""
	if ignoreCase || hasI {
		prefix += "i"
	}
	if hasM {
		prefix += "m"
	}
	if prefix == "" {
		return rawPattern, re
	}
	prefixed := "(?" + prefix + ")" + rawPattern
	compiled, err := regexp.Compile(prefixed)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%s invalid regex %q: %w", fnSig, prefixed, err)))
	}
	return prefixed, compiled
}

const maxDynamicArrayLen = int(defaultMaxJSAllocBytes / 16)

// dynamicArrayUnwrapper is implemented by typedDynamicArray[T] so
// normalizeExportedResultSeen can unwrap unmutated arrays directly to their
// underlying Go slices in O(1), or recursively normalize mutated arrays.
type dynamicArrayUnwrapper interface {
	unwrapExported(depth int, seen map[exportVisitKey]struct{}) any
	exportVisitPtr() uintptr
	isDirty() bool
}

func isDirtyDynamicValue(v goja.Value) bool {
	if v == nil {
		return false
	}
	switch x := v.Export().(type) {
	case dynamicObjectUnwrapper:
		return x.isDirty()
	case dynamicArrayUnwrapper:
		return x.isDirty()
	}
	return false
}

const lazyViewChunkSize = 64

type lazyViewSlabMaker[T any] interface {
	makeVal(vm *goja.Runtime, idx int, total int, item T, intern *jsStringInterner) goja.Value
}

// lazyViewSlab allocates lazy DynamicObject view structs in contiguous
// chunks of up to 64 elements on demand so iterating large result arrays avoids
// per-element Go view heap allocations while keeping array creation O(1) and
// avoiding over-allocation for small arrays or partial tail chunks.
type lazyViewSlab[T any, V any, PV interface {
	*V
	goja.DynamicObject
}] struct {
	chunks   [][]V
	initView func(dst *V, vm *goja.Runtime, item T, intern *jsStringInterner) bool
}

func (s *lazyViewSlab[T, V, PV]) makeVal(vm *goja.Runtime, idx int, total int, item T, intern *jsStringInterner) goja.Value {
	chunkIdx := idx / lazyViewChunkSize
	if s.chunks == nil {
		s.chunks = make([][]V, (total+lazyViewChunkSize-1)/lazyViewChunkSize)
	}
	chunk := s.chunks[chunkIdx]
	if chunk == nil {
		chunkStart := chunkIdx * lazyViewChunkSize
		chunkLen := min(lazyViewChunkSize, total-chunkStart)
		chunk = make([]V, chunkLen)
		s.chunks[chunkIdx] = chunk
	}
	dst := &chunk[idx%lazyViewChunkSize]
	if !s.initView(dst, vm, item, intern) {
		return goja.Null()
	}
	return vm.NewDynamicObject(PV(dst))
}

// typedDynamicArray backs a JS Array directly with a typed Go slice in O(1)
// allocations. Object elements are cached lazily on first Get(idx) so JS object
// identity (arr[0] === arr[0]) and in-place property mutations are preserved,
// while copy-on-write materializes a []goja.Value slice on Set/SetLen so
// mutations never corrupt the backing Go slice.
type typedDynamicArray[T any] struct {
	vm         *goja.Runtime
	items      []T
	toVal      func(vm *goja.Runtime, item T) goja.Value
	newSlab    func() lazyViewSlabMaker[T]
	slab       lazyViewSlabMaker[T]
	strIntern  jsStringInterner
	cached     []goja.Value
	mutated    []goja.Value
	cacheElems bool
	isMutated  bool
}

func newTypedDynamicArrayWithBackend[T any](vm *goja.Runtime, items []T, toVal func(*goja.Runtime, T) goja.Value, cacheElems bool) (*goja.Object, *typedDynamicArray[T]) {
	da := &typedDynamicArray[T]{
		vm:         vm,
		items:      items,
		toVal:      toVal,
		cacheElems: cacheElems,
	}
	return vm.NewDynamicArray(da), da
}

func newTypedDynamicObjectArrayWithBackend[T any](vm *goja.Runtime, items []T, newSlab func() lazyViewSlabMaker[T]) (*goja.Object, *typedDynamicArray[T]) {
	da := &typedDynamicArray[T]{
		vm:         vm,
		items:      items,
		newSlab:    newSlab,
		cacheElems: true,
	}
	return vm.NewDynamicArray(da), da
}

func newTypedDynamicArray[T any](vm *goja.Runtime, items []T, toVal func(*goja.Runtime, T) goja.Value) *goja.Object {
	obj, _ := newTypedDynamicArrayWithBackend(vm, items, toVal, false)
	return obj
}

func newTypedDynamicObjectArray[T any](vm *goja.Runtime, items []T, newSlab func() lazyViewSlabMaker[T]) *goja.Object {
	obj, _ := newTypedDynamicObjectArrayWithBackend(vm, items, newSlab)
	return obj
}

func (a *typedDynamicArray[T]) makeElemVal(idx int, item T) goja.Value {
	if a.newSlab != nil {
		if a.slab == nil {
			a.slab = a.newSlab()
		}
		return a.slab.makeVal(a.vm, idx, len(a.items), item, &a.strIntern)
	}
	return a.toVal(a.vm, item)
}

func (a *typedDynamicArray[T]) exportVisitPtr() uintptr {
	return uintptr(unsafe.Pointer(a))
}

func (a *typedDynamicArray[T]) hasDirtyCachedChild() bool {
	for _, v := range a.cached {
		if isDirtyDynamicValue(v) {
			return true
		}
	}
	return false
}

func (a *typedDynamicArray[T]) isDirty() bool {
	return a.isMutated || a.hasDirtyCachedChild()
}

func (a *typedDynamicArray[T]) Len() int {
	if a.isMutated {
		return len(a.mutated)
	}
	return len(a.items)
}

func (a *typedDynamicArray[T]) Get(idx int) goja.Value {
	if a.isMutated {
		if idx < 0 || idx >= len(a.mutated) {
			return nil
		}
		if v := a.mutated[idx]; v != nil {
			return v
		}
		return goja.Undefined()
	}
	if idx < 0 || idx >= len(a.items) {
		return nil
	}
	if !a.cacheElems {
		return a.makeElemVal(idx, a.items[idx])
	}
	if a.cached == nil {
		a.cached = make([]goja.Value, len(a.items))
	}
	if v := a.cached[idx]; v != nil {
		return v
	}
	v := a.makeElemVal(idx, a.items[idx])
	a.cached[idx] = v
	return v
}

func growDynamicArrayCap(oldCap, needed int) int {
	if needed <= oldCap {
		return oldCap
	}
	newCap := oldCap * 2
	if newCap < 8 {
		newCap = 8
	}
	if newCap < needed {
		newCap = needed
	}
	if newCap > maxDynamicArrayLen {
		newCap = maxDynamicArrayLen
	}
	return newCap
}

func (a *typedDynamicArray[T]) materialize(minCap int) {
	if a.isMutated {
		return
	}
	n := len(a.items)
	capNeeded := n
	if minCap > n {
		capNeeded = growDynamicArrayCap(n, minCap)
	}
	buf := make([]goja.Value, n, capNeeded)
	for i, item := range a.items {
		if a.cached != nil && a.cached[i] != nil {
			buf[i] = a.cached[i]
		} else {
			buf[i] = a.makeElemVal(i, item)
		}
	}
	a.cached = nil
	a.slab = nil
	a.mutated = buf
	a.isMutated = true
}

func (a *typedDynamicArray[T]) Set(idx int, val goja.Value) bool {
	if idx < 0 || idx >= maxDynamicArrayLen {
		return false
	}
	a.materialize(idx + 1)
	if idx >= len(a.mutated) {
		oldLen := len(a.mutated)
		if idx+1 <= cap(a.mutated) {
			a.mutated = a.mutated[:idx+1]
		} else {
			grown := make([]goja.Value, idx+1, growDynamicArrayCap(cap(a.mutated), idx+1))
			copy(grown, a.mutated)
			a.mutated = grown
		}
		for i := oldLen; i < idx; i++ {
			a.mutated[i] = goja.Undefined()
		}
	}
	if val == nil {
		val = goja.Undefined()
	}
	a.mutated[idx] = val
	return true
}

func (a *typedDynamicArray[T]) SetLen(n int) bool {
	if n < 0 || n > maxDynamicArrayLen {
		return false
	}
	a.materialize(n)
	oldLen := len(a.mutated)
	if n < oldLen {
		for i := n; i < oldLen; i++ {
			a.mutated[i] = nil
		}
		a.mutated = a.mutated[:n]
	} else if n > oldLen {
		if n <= cap(a.mutated) {
			a.mutated = a.mutated[:n]
		} else {
			grown := make([]goja.Value, n, growDynamicArrayCap(cap(a.mutated), n))
			copy(grown, a.mutated)
			a.mutated = grown
		}
		for i := oldLen; i < n; i++ {
			a.mutated[i] = goja.Undefined()
		}
	}
	return true
}

func (a *typedDynamicArray[T]) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if !a.isMutated {
		if !a.hasDirtyCachedChild() {
			if len(a.items) == 0 {
				return []T{}
			}
			return a.items
		}
		out := make([]any, len(a.items))
		for i, item := range a.items {
			if a.cached != nil && a.cached[i] != nil {
				out[i] = normalizeExportedResultSeen(a.cached[i].Export(), depth+1, seen)
			} else {
				out[i] = item
			}
		}
		return out
	}
	out := make([]any, len(a.mutated))
	for i, elem := range a.mutated {
		if elem == nil || goja.IsUndefined(elem) || goja.IsNull(elem) {
			out[i] = nil
		} else {
			out[i] = normalizeExportedResultSeen(elem.Export(), depth+1, seen)
		}
	}
	return out
}

// attachArrayProps attaches non-enumerable, non-writable, non-configurable
// metadata properties via a lightweight per-array prototype inheriting from
// Array.prototype. Goja's DynamicArray rejects non-index own string properties,
// so placing metadata on the array's immediate prototype preserves Array.isArray,
// Object.keys, for..in, and JSON.stringify with O(1) overhead.
func attachArrayProps(vm *goja.Runtime, arr *goja.Object, props map[string]any, addGrepAliases bool, itemCount int) {
	if len(props) == 0 && !addGrepAliases {
		return
	}
	proto := vm.CreateObject(arr.Prototype())
	for k, v := range props {
		_ = proto.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	if addGrepAliases {
		_ = proto.DefineDataProperty("count", jsIntVal(vm, itemCount), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		_ = proto.DefineDataProperty("hits", arr, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	_ = arr.SetPrototype(proto)
}

func buildTypedJSArray[T any](vm *goja.Runtime, items []T) *goja.Object {
	switch s := any(items).(type) {
	case []string:
		return newTypedDynamicArray(vm, s, jsStringVal)
	case []int:
		return newTypedDynamicArray(vm, s, jsIntVal)
	case []grepHit:
		return newTypedDynamicObjectArray(vm, s, newGrepHitSlab)
	case []grepManyHit:
		return newTypedDynamicObjectArray(vm, s, newGrepManyHitSlab)
	case []grepManyResult:
		return newTypedDynamicObjectArray(vm, s, newGrepManyResultSlab)
	case []symHit:
		return newTypedDynamicObjectArray(vm, s, newSymHitSlab)
	case []symbolInfo:
		return newTypedDynamicObjectArray(vm, s, newSymbolInfoSlab)
	case []callerEntry:
		return newTypedDynamicObjectArray(vm, s, newCallerEntryValueSlab)
	case []*callerEntry:
		return newTypedDynamicObjectArray(vm, s, newCallerEntrySlab)
	case []*grepFnEntry:
		return newTypedDynamicObjectArray(vm, s, newGrepFnEntrySlab)
	case []readManyResult:
		return newTypedDynamicObjectArray(vm, s, newReadManyResultSlab)
	case []zipEntryInfo:
		return newTypedDynamicObjectArray(vm, s, newZipEntryInfoSlab)
	case []zipGrepHit:
		return newTypedDynamicObjectArray(vm, s, newZipGrepHitSlab)
	case []readFnResult:
		return newTypedDynamicObjectArray(vm, s, newReadFnResultSlab)
	case []JobSummary:
		return newTypedDynamicObjectArray(vm, s, newJobSummarySlab)
	default:
		if len(items) == 0 {
			return vm.NewArray()
		}
		vals := make([]any, len(items))
		for i, item := range items {
			vals[i] = item
		}
		return vm.NewArray(vals...)
	}
}

func toJSArrayObjWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) *goja.Object {
	arr := buildTypedJSArray(vm, items)
	attachArrayProps(vm, arr, props, false, len(items))
	return arr
}

func toJSArrayWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	return toJSArrayObjWithProps(vm, items, props)
}

// toJSGrepArray wraps grep hits as a JS Array with non-enumerable .hits (self-alias) and .count
// so callers mixing up fs.grep (flat Array) and fs.grepMany ({count, hits}) work seamlessly
// without changing JSON.stringify or array iteration.
func toJSGrepArray[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	arr := buildTypedJSArray(vm, items)
	attachArrayProps(vm, arr, props, true, len(items))
	return arr
}

func toJSValue(vm *goja.Runtime, v any) goja.Value {
	switch x := v.(type) {
	case nil:
		return goja.Null()
	case map[string]any:
		obj := vm.NewObject()
		for k, val := range x {
			if err := obj.DefineDataProperty(k, toJSValue(vm, val), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				panic(vm.NewGoError(err))
			}
		}
		return obj
	case map[string]string:
		obj := vm.NewObject()
		for k, val := range x {
			if err := obj.DefineDataProperty(k, vm.ToValue(val), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				panic(vm.NewGoError(err))
			}
		}
		return obj
	case []any:
		if len(x) == 0 {
			return vm.NewArray()
		}
		vals := make([]any, len(x))
		for i, item := range x {
			vals[i] = toJSValue(vm, item)
		}
		return vm.NewArray(vals...)
	case []string:
		return newTypedDynamicArray(vm, x, jsStringVal)
	case []int:
		return newTypedDynamicArray(vm, x, jsIntVal)
	default:
		return vm.ToValue(v)
	}
}

func decodeJSONToJSValue(vm *goja.Runtime, data []byte) (goja.Value, error) {
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	return toJSValue(vm, parsed), nil
}
