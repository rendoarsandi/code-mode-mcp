package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"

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

func (o jsOpts) optString(key string) (string, bool) {
	v, ok := o.get(key)
	if !ok {
		return "", false
	}
	return v.String(), true
}

func (o jsOpts) optBool(key string) (bool, bool) {
	v, ok := o.get(key)
	if !ok {
		return false, false
	}
	return v.ToBoolean(), true
}

func (o jsOpts) optBoolDefined(key string) (bool, bool) {
	if o.obj == nil {
		return false, false
	}
	v := o.obj.Get(key)
	if v == nil || goja.IsUndefined(v) {
		return false, false
	}
	return v.ToBoolean(), true
}

func (o jsOpts) optInt(key string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	return int(v.ToInteger()), true
}

func (o jsOpts) optPosInt(key string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	if n := int(v.ToInteger()); n > 0 {
		return n, true
	}
	return 0, false
}

func (o jsOpts) optStringSlice(vm *goja.Runtime, ctx context.Context, key, fnSig string) ([]string, bool) {
	v, ok := o.get(key)
	if !ok {
		return nil, false
	}
	return extractStringSlice(vm, ctx, v, fnSig), true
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
		s := item.String()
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

func extractStringSlice(vm *goja.Runtime, ctx context.Context, v goja.Value, fnSig string) []string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	if obj, ok := v.(*goja.Object); ok {
		if obj.ClassName() == "Array" {
			return extractJSStringArray(vm, ctx, obj, fnSig, jsArraySkipNull)
		}
		return nil
	}
	if s, ok := v.Export().(string); ok && s != "" {
		return []string{s}
	}
	return nil
}

func parseRegexArg(vm *goja.Runtime, arg0 goja.Value, fnSig string) (string, *regexp.Regexp) {
	if arg0 == nil || goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		panic(vm.NewTypeError(fnSig + " requires a string or RegExp as argument 1"))
	}
	var rawPattern string
	if obj, ok := arg0.(*goja.Object); ok {
		if obj.ClassName() == "RegExp" {
			src := obj.Get("source").String()
			flags := ""
			if fv := obj.Get("flags"); fv != nil && !goja.IsUndefined(fv) {
				flags = fv.String()
			}
			prefix := ""
			if strings.Contains(flags, "i") {
				prefix += "i"
			}
			if strings.Contains(flags, "m") {
				prefix += "m"
			}
			if prefix != "" {
				rawPattern = "(?" + prefix + ")" + src
			} else {
				rawPattern = src
			}
		} else {
			panic(vm.NewTypeError(fnSig + ": first argument must be a string or RegExp"))
		}
	} else if _, ok := arg0.Export().(string); ok {
		rawPattern = arg0.String()
	} else {
		panic(vm.NewTypeError(fnSig + ": first argument must be a string or RegExp"))
	}
	re, err := regexp.Compile(rawPattern)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%s invalid regex %q: %w", fnSig, rawPattern, err)))
	}
	return rawPattern, re
}

type jsStringKeys []string

func (k jsStringKeys) Get(string) goja.Value      { return nil }
func (k jsStringKeys) Set(string, goja.Value) bool { return false }
func (k jsStringKeys) Has(string) bool            { return false }
func (k jsStringKeys) Delete(string) bool         { return false }
func (k jsStringKeys) Keys() []string             { return k }

// newJSStringArray constructs a standard Goja Array populated with strs without
// intermediate []any boxing or per-element runtime.convTstring allocations by
// delegating to Goja's built-in Object.keys on a DynamicObject whose Keys()
// returns strs directly (Goja calls newStringValue + newArrayValues internally).
func newJSStringArray(vm *goja.Runtime, strs []string) *goja.Object {
	if objCtor, ok := vm.Get("Object").(*goja.Object); ok && objCtor != nil {
		if keysFn, ok := goja.AssertFunction(objCtor.Get("keys")); ok {
			if res, err := keysFn(objCtor, vm.NewDynamicObject(jsStringKeys(strs))); err == nil {
				if arr, ok := res.(*goja.Object); ok && arr != nil && arr.ClassName() == "Array" {
					if lenVal := arr.Get("length"); lenVal != nil && lenVal.ToInteger() == int64(len(strs)) {
						return arr
					}
				}
			}
		}
	}
	// Fallback if Object.keys was overridden or unavailable.
	vals := make([]any, len(strs))
	for i, s := range strs {
		vals[i] = s
	}
	return vm.NewArray(vals...)
}

type jsExportableSlice interface {
	exportSlice() any
}

// jsDynamicStringArray backs a Goja Array directly with a []string without eager
// boxing or intermediate []any allocation. Mutations lazily materialize []goja.Value
// so arbitrary JS element assignments and length changes preserve full Array semantics.
type jsDynamicStringArray struct {
	vm    *goja.Runtime
	items []string
	vals  []goja.Value
}

func (a *jsDynamicStringArray) Len() int {
	if a.vals != nil {
		return len(a.vals)
	}
	return len(a.items)
}

func (a *jsDynamicStringArray) Get(idx int) goja.Value {
	if idx < 0 {
		return nil
	}
	if a.vals != nil {
		if idx >= len(a.vals) {
			return nil
		}
		return a.vals[idx]
	}
	if idx >= len(a.items) {
		return nil
	}
	return a.vm.ToValue(a.items[idx])
}

func (a *jsDynamicStringArray) materialize(minLen int) {
	n := len(a.items)
	if minLen > n {
		n = minLen
	}
	vals := make([]goja.Value, n)
	for i, s := range a.items {
		vals[i] = a.vm.ToValue(s)
	}
	a.vals = vals
	a.items = nil
}

func (a *jsDynamicStringArray) Set(idx int, val goja.Value) bool {
	if idx < 0 {
		return false
	}
	if a.vals == nil {
		a.materialize(idx + 1)
	} else if idx >= len(a.vals) {
		grown := make([]goja.Value, idx+1)
		copy(grown, a.vals)
		a.vals = grown
	}
	a.vals[idx] = val
	return true
}

func (a *jsDynamicStringArray) SetLen(n int) bool {
	if n < 0 {
		return false
	}
	if a.vals == nil {
		if n <= len(a.items) {
			a.items = a.items[:n]
			return true
		}
		a.materialize(n)
		return true
	}
	if n <= len(a.vals) {
		clear(a.vals[n:])
		a.vals = a.vals[:n]
		return true
	}
	grown := make([]goja.Value, n)
	copy(grown, a.vals)
	a.vals = grown
	return true
}

func (a *jsDynamicStringArray) exportSlice() any {
	if a.vals == nil {
		out := make([]any, len(a.items))
		for i, s := range a.items {
			out[i] = s
		}
		return out
	}
	out := make([]any, len(a.vals))
	for i, v := range a.vals {
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			out[i] = nil
		} else {
			out[i] = normalizeExportedResult(v.Export(), 0)
		}
	}
	return out
}

func (a *jsDynamicStringArray) MarshalJSON() ([]byte, error) {
	if a.vals == nil {
		return json.Marshal(a.items)
	}
	return json.Marshal(a.exportSlice())
}

func toJSArrayWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	n := len(items)
	if n == 0 {
		arr := vm.NewArray()
		for k, v := range props {
			_ = arr.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		}
		return arr
	}

	if strs, ok := any(items).([]string); ok {
		if len(props) == 0 {
			return vm.NewDynamicArray(&jsDynamicStringArray{vm: vm, items: strs})
		}
		arr := newJSStringArray(vm, strs)
		for k, v := range props {
			_ = arr.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		}
		return arr
	}

	vals := make([]any, n)
	if reflect.TypeFor[T]().Kind() == reflect.Struct {
		for i := range items {
			vals[i] = &items[i]
		}
	} else {
		for i, item := range items {
			vals[i] = item
		}
	}
	arr := vm.NewArray(vals...)
	for k, v := range props {
		_ = arr.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	return arr
}

func toJSValue(vm *goja.Runtime, v any) goja.Value {
	switch x := v.(type) {
	case nil:
		return goja.Null()
	case map[string]any:
		obj := vm.NewObject()
		for k, val := range x {
			_ = obj.Set(k, toJSValue(vm, val))
		}
		return obj
	case map[string]string:
		obj := vm.NewObject()
		for k, val := range x {
			_ = obj.Set(k, val)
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
		if len(x) == 0 {
			return vm.NewArray()
		}
		return vm.NewDynamicArray(&jsDynamicStringArray{vm: vm, items: x})
	default:
		return vm.ToValue(v)
	}
}
