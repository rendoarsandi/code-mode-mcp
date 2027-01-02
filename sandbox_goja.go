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

const maxConsoleFormatBytes = maxCacheBytes + maxTailPreserveBytes

func formatJSVal(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if s, ok := asJSString(v); ok {
		return s
	}
	exported := normalizeExportedResult(v.Export(), 0)
	switch val := exported.(type) {
	case string:
		return val
	case int64, float64, bool:
		return fmt.Sprint(val)
	default:
		if out, ok := marshalCompactNoEscapeBounded(val, maxConsoleFormatBytes); ok {
			return out
		}
		return compactJSONValueToBudget(val, maxConsoleFormatBytes, 0)
	}
}

func formatJSValCompact(v goja.Value) string {
	s, _ := formatJSValCompactBounded(v, nil, maxConsoleFormatBytes)
	return s
}

func formatJSValCompactBounded(v goja.Value, ctx context.Context, maxBytes int) (string, error) {
	if v == nil || goja.IsUndefined(v) {
		return "undefined", nil
	}
	if goja.IsNull(v) {
		return "null", nil
	}
	if s, ok := asJSString(v); ok {
		return s, nil
	}
	exported, err := normalizeExportedResultWithCtx(v.Export(), 0, ctx)
	if err != nil {
		return "", err
	}
	switch val := exported.(type) {
	case string:
		return val, nil
	case int64, float64, bool:
		return fmt.Sprint(val), nil
	default:
		if maxBytes > 0 {
			out, _, _, _ := renderInlineResultForBudgetWithSliceMeta(val, maxBytes)
			if len(out) > maxBytes {
				return compactJSONValueToBudget(val, maxBytes, 0), nil
			}
			return out, nil
		}
		return renderInlineResult(val), nil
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
		_ = proto.DefineDataProperty("count", vm.ToValue(itemCount), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		_ = proto.DefineDataProperty("hits", arr, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	_ = arr.SetPrototype(proto)
}

func toPlainJSArray[T any](vm *goja.Runtime, items []T, fn func(*goja.Runtime, T) goja.Value) *goja.Object {
	if len(items) == 0 {
		return vm.NewArray()
	}
	vals := make([]any, len(items))
	for i, item := range items {
		vals[i] = fn(vm, item)
	}
	return vm.NewArray(vals...)
}

func buildTypedJSArray[T any](vm *goja.Runtime, items []T) *goja.Object {
	switch s := any(items).(type) {
	case []string:
		return toPlainJSArray(vm, s, func(v *goja.Runtime, x string) goja.Value { return v.ToValue(x) })
	case []int:
		return toPlainJSArray(vm, s, func(v *goja.Runtime, x int) goja.Value { return v.ToValue(x) })
	case []grepHit:
		return toPlainJSArray(vm, s, jsGrepHitVal)
	case []grepManyHit:
		return toPlainJSArray(vm, s, jsGrepManyHitVal)
	case []grepManyResult:
		return toPlainJSArray(vm, s, jsGrepManyResultVal)
	case []symHit:
		return toPlainJSArray(vm, s, jsSymHitVal)
	case []symbolInfo:
		return toPlainJSArray(vm, s, jsSymbolInfoVal)
	case []callerEntry:
		return toPlainJSArray(vm, s, func(v *goja.Runtime, x callerEntry) goja.Value { return jsCallerEntryVal(v, &x) })
	case []*callerEntry:
		return toPlainJSArray(vm, s, jsCallerEntryVal)
	case []*grepFnEntry:
		return toPlainJSArray(vm, s, jsGrepFnEntryVal)
	case []readManyResult:
		return toPlainJSArray(vm, s, jsReadManyResultVal)
	case []zipEntryInfo:
		return toPlainJSArray(vm, s, jsZipEntryInfoVal)
	case []zipGrepHit:
		return toPlainJSArray(vm, s, jsZipGrepHitVal)
	case []readFnResult:
		return toPlainJSArray(vm, s, jsReadFnResultVal)
	case []JobSummary:
		return toPlainJSArray(vm, s, jsJobSummaryVal)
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
		return buildTypedJSArray(vm, x)
	case []int:
		return buildTypedJSArray(vm, x)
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
