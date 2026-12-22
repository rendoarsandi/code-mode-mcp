package main

import (
	"context"
	"fmt"
	"math"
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

type jsMarshaler interface {
	toJS(vm *goja.Runtime) goja.Value
}

type exportNormalizer interface {
	exportNormalized(depth int) any
}

type jsSliceArray[T any] struct {
	vm        *goja.Runtime
	items     []T
	cache     []goja.Value
	vals      []goja.Value
	recursive bool
	mutated   bool
}

func (a *jsSliceArray[T]) Len() int {
	if a.mutated {
		return len(a.vals)
	}
	return len(a.items)
}

func (a *jsSliceArray[T]) convertAt(idx int) goja.Value {
	if a.recursive {
		return toJSValue(a.vm, any(a.items[idx]))
	}
	switch p := any(&a.items[idx]).(type) {
	case *string:
		return a.vm.ToValue(*p)
	case *int:
		return a.vm.ToValue(*p)
	case jsMarshaler:
		return p.toJS(a.vm)
	default:
		item := a.items[idx]
		if m, ok := any(item).(jsMarshaler); ok {
			if m == nil {
				return goja.Null()
			}
			return m.toJS(a.vm)
		}
		return a.vm.ToValue(item)
	}
}

func (a *jsSliceArray[T]) Get(idx int) goja.Value {
	if a.mutated {
		if idx < 0 || idx >= len(a.vals) {
			return nil
		}
		if a.vals[idx] == nil {
			return goja.Undefined()
		}
		return a.vals[idx]
	}
	if idx < 0 || idx >= len(a.items) {
		return nil
	}
	if a.cache != nil && a.cache[idx] != nil {
		return a.cache[idx]
	}
	v := a.convertAt(idx)
	if v == nil {
		v = goja.Undefined()
	}
	if _, isObj := v.(*goja.Object); isObj {
		if a.cache == nil {
			a.cache = make([]goja.Value, len(a.items))
		}
		a.cache[idx] = v
	}
	return v
}

func (a *jsSliceArray[T]) materialize() {
	if a.mutated {
		return
	}
	n := len(a.items)
	vals := make([]goja.Value, n)
	for i := range n {
		if a.cache != nil && a.cache[i] != nil {
			vals[i] = a.cache[i]
		} else {
			v := a.convertAt(i)
			if v == nil {
				v = goja.Undefined()
			}
			vals[i] = v
		}
	}
	a.vals = vals
	a.items = nil
	a.cache = nil
	a.mutated = true
}

func (a *jsSliceArray[T]) Set(idx int, val goja.Value) bool {
	if idx < 0 {
		return false
	}
	a.materialize()
	if val == nil {
		val = goja.Undefined()
	}
	if idx >= len(a.vals) {
		grown := make([]goja.Value, idx+1)
		copy(grown, a.vals)
		for i := len(a.vals); i < idx; i++ {
			grown[i] = goja.Undefined()
		}
		a.vals = grown
	}
	a.vals[idx] = val
	return true
}

func (a *jsSliceArray[T]) SetLen(n int) bool {
	if n < 0 {
		return false
	}
	a.materialize()
	cur := len(a.vals)
	if n == cur {
		return true
	}
	if n < cur {
		clear(a.vals[n:cur])
		a.vals = a.vals[:n]
		return true
	}
	grown := make([]goja.Value, n)
	copy(grown, a.vals)
	for i := cur; i < n; i++ {
		grown[i] = goja.Undefined()
	}
	a.vals = grown
	return true
}

func (a *jsSliceArray[T]) exportNormalized(depth int) any {
	if a.mutated {
		out := make([]any, len(a.vals))
		for i, v := range a.vals {
			if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
				out[i] = nil
			} else {
				out[i] = normalizeExportedResult(v.Export(), depth+1)
			}
		}
		return out
	}
	out := make([]any, len(a.items))
	for i, item := range a.items {
		if a.cache != nil && a.cache[i] != nil {
			out[i] = normalizeExportedResult(a.cache[i].Export(), depth+1)
		} else {
			out[i] = normalizeExportedResult(item, depth+1)
		}
	}
	return out
}

func toJSArrayWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	arr := vm.NewDynamicArray(&jsSliceArray[T]{
		vm:    vm,
		items: items,
	})
	if len(props) > 0 {
		proto := vm.CreateObject(arr.Prototype())
		for k, v := range props {
			_ = proto.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		}
		_ = arr.SetPrototype(proto)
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
		return vm.NewDynamicArray(&jsSliceArray[any]{
			vm:        vm,
			items:     x,
			recursive: true,
		})
	case []string:
		return vm.NewDynamicArray(&jsSliceArray[string]{
			vm:    vm,
			items: x,
		})
	default:
		return vm.ToValue(v)
	}
}
