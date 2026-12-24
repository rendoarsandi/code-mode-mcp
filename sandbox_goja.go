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
	"sync"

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

func isJSNullish(v goja.Value) bool {
	return v == nil || goja.IsUndefined(v) || goja.IsNull(v)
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

func (o jsOpts) optPosInt(key string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	if n, ok := parseStrictJSInt(v); ok && n > 0 {
		return n, true
	}
	return 0, false
}

func requireJSStringVal(vm *goja.Runtime, v goja.Value, fnSig, param string) string {
	if isJSNullish(v) {
		panic(vm.NewTypeError(fmt.Sprintf("%s requires %s", fnSig, param)))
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

func isJSPlainObject(v goja.Value) (*goja.Object, bool) {
	if isJSNullish(v) {
		return nil, false
	}
	obj, ok := v.(*goja.Object)
	if !ok || obj.ClassName() != "Object" {
		return nil, false
	}
	return obj, true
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

func applyRegexOptFlags(vm *goja.Runtime, rawPattern string, re *regexp.Regexp, ignoreCase bool, flags string, fnSig string) (string, *regexp.Regexp) {
	prefix := ""
	if ignoreCase || strings.Contains(flags, "i") {
		prefix += "i"
	}
	if strings.Contains(flags, "m") {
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

type structJSONField struct {
	name      string
	fieldIdx  int   // >= 0 for direct top-level struct fields; -1 for promoted embedded fields
	index     []int // used when fieldIdx < 0
	omitempty bool
	kind      reflect.Kind
}

type structJSONPlan struct {
	fields []structJSONField
}

var structJSONPlanCache sync.Map // map[reflect.Type]*structJSONPlan

func getStructJSONPlan(t reflect.Type) *structJSONPlan {
	if cached, ok := structJSONPlanCache.Load(t); ok {
		return cached.(*structJSONPlan)
	}
	plan := buildStructJSONPlan(t)
	actual, _ := structJSONPlanCache.LoadOrStore(t, plan)
	return actual.(*structJSONPlan)
}

func parseJSONFieldTag(f reflect.StructField) (name string, omitEmpty bool, skip bool) {
	tag := f.Tag.Get("json")
	rawName, opts, hasComma := strings.Cut(tag, ",")
	if rawName == "-" && !hasComma {
		return "", false, true
	}
	name = rawName
	for opts != "" {
		var opt string
		opt, opts, _ = strings.Cut(opts, ",")
		if opt == "omitempty" {
			omitEmpty = true
			break
		}
	}
	return name, omitEmpty, false
}

func buildStructJSONPlan(root reflect.Type) *structJSONPlan {
	type queueItem struct {
		typ   reflect.Type
		index []int
	}
	visited := map[reflect.Type]bool{root: true}
	current := []queueItem{{typ: root}}
	seenNames := make(map[string]bool)
	var fields []structJSONField

	for len(current) > 0 {
		var next []queueItem
		for _, item := range current {
			t := item.typ
			for i := range t.NumField() {
				sf := t.Field(i)
				isUnexported := !sf.IsExported()
				if isUnexported && !sf.Anonymous {
					continue
				}
				tagName, omitEmpty, skip := parseJSONFieldTag(sf)
				if skip {
					continue
				}
				idx := make([]int, len(item.index)+1)
				copy(idx, item.index)
				idx[len(item.index)] = i

				ft := sf.Type
				if sf.Anonymous && tagName == "" {
					if ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					if ft.Kind() == reflect.Struct {
						if !visited[ft] {
							visited[ft] = true
							next = append(next, queueItem{typ: ft, index: idx})
						}
						continue
					}
				}
				if isUnexported {
					continue
				}
				if tagName == "" {
					tagName = sf.Name
				}
				if seenNames[tagName] {
					continue
				}
				seenNames[tagName] = true
				f := structJSONField{
					name:      tagName,
					fieldIdx:  -1,
					omitempty: omitEmpty,
					kind:      sf.Type.Kind(),
				}
				if len(idx) == 1 {
					f.fieldIdx = idx[0]
				} else {
					f.index = idx
				}
				fields = append(fields, f)
			}
		}
		current = next
	}
	return &structJSONPlan{fields: fields}
}

func fieldByIndexSafe(v reflect.Value, index []int) (reflect.Value, bool) {
	for _, i := range index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v, true
}

func isEmptyJSONValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	}
	return false
}

func structValueToJSObject(vm *goja.Runtime, rv reflect.Value, plan *structJSONPlan) *goja.Object {
	obj := vm.NewObject()
	for i := range plan.fields {
		f := &plan.fields[i]
		var fv reflect.Value
		if f.fieldIdx >= 0 {
			fv = rv.Field(f.fieldIdx)
		} else {
			var ok bool
			fv, ok = fieldByIndexSafe(rv, f.index)
			if !ok {
				continue
			}
		}
		if f.omitempty && isEmptyJSONValue(fv) {
			continue
		}
		switch f.kind {
		case reflect.String:
			_ = obj.Set(f.name, fv.String())
		case reflect.Bool:
			_ = obj.Set(f.name, fv.Bool())
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			_ = obj.Set(f.name, fv.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			_ = obj.Set(f.name, fv.Uint())
		case reflect.Float32, reflect.Float64:
			_ = obj.Set(f.name, fv.Float())
		default:
			_ = obj.Set(f.name, reflectToJSJSONValue(vm, fv))
		}
	}
	return obj
}

func reflectToJSJSONValue(vm *goja.Runtime, rv reflect.Value) goja.Value {
	if !rv.IsValid() {
		return goja.Null()
	}
	switch rv.Kind() {
	case reflect.Interface, reflect.Pointer:
		if rv.IsNil() {
			return goja.Null()
		}
		return reflectToJSJSONValue(vm, rv.Elem())
	case reflect.Struct:
		return structValueToJSObject(vm, rv, getStructJSONPlan(rv.Type()))
	case reflect.Slice:
		if rv.IsNil() {
			return goja.Null()
		}
		return sliceOrArrayToJSArray(vm, rv)
	case reflect.Array:
		return sliceOrArrayToJSArray(vm, rv)
	case reflect.Map:
		if rv.IsNil() {
			return goja.Null()
		}
		if rv.Type().Key().Kind() == reflect.String {
			obj := vm.NewObject()
			iter := rv.MapRange()
			for iter.Next() {
				_ = obj.Set(iter.Key().String(), reflectToJSJSONValue(vm, iter.Value()))
			}
			return obj
		}
		return vm.ToValue(rv.Interface())
	case reflect.String:
		return vm.ToValue(rv.String())
	case reflect.Bool:
		return vm.ToValue(rv.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return vm.ToValue(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return vm.ToValue(rv.Uint())
	case reflect.Float32, reflect.Float64:
		return vm.ToValue(rv.Float())
	default:
		return vm.ToValue(rv.Interface())
	}
}

func sliceOrArrayToJSArray(vm *goja.Runtime, rv reflect.Value) *goja.Object {
	n := rv.Len()
	if n == 0 {
		return vm.NewArray()
	}
	vals := make([]any, n)
	elemType := rv.Type().Elem()
	switch elemType.Kind() {
	case reflect.Struct:
		plan := getStructJSONPlan(elemType)
		for i := range n {
			vals[i] = structValueToJSObject(vm, rv.Index(i), plan)
		}
	case reflect.Pointer:
		if elemType.Elem().Kind() == reflect.Struct {
			plan := getStructJSONPlan(elemType.Elem())
			for i := range n {
				el := rv.Index(i)
				if el.IsNil() {
					vals[i] = goja.Null()
				} else {
					vals[i] = structValueToJSObject(vm, el.Elem(), plan)
				}
			}
		} else {
			for i := range n {
				vals[i] = reflectToJSJSONValue(vm, rv.Index(i))
			}
		}
	case reflect.String:
		for i := range n {
			vals[i] = rv.Index(i).String()
		}
	case reflect.Bool:
		for i := range n {
			vals[i] = rv.Index(i).Bool()
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		for i := range n {
			vals[i] = rv.Index(i).Int()
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		for i := range n {
			vals[i] = rv.Index(i).Uint()
		}
	case reflect.Float32, reflect.Float64:
		for i := range n {
			vals[i] = rv.Index(i).Float()
		}
	default:
		for i := range n {
			vals[i] = reflectToJSJSONValue(vm, rv.Index(i))
		}
	}
	return vm.NewArray(vals...)
}

// toJSJSONValue converts a Go value into a native Goja value honoring json
// struct tags (including omitempty and "-") recursively for structs, pointers,
// slices, arrays, and maps.
func toJSJSONValue(vm *goja.Runtime, v any) goja.Value {
	if v == nil {
		return goja.Null()
	}
	switch x := v.(type) {
	case goja.Value:
		return x
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return vm.ToValue(x)
	default:
		return reflectToJSJSONValue(vm, reflect.ValueOf(v))
	}
}

func toJSArrayWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	var arr *goja.Object
	if len(items) == 0 {
		arr = vm.NewArray()
	} else {
		elemType := reflect.TypeFor[T]()
		switch elemType.Kind() {
		case reflect.Struct:
			plan := getStructJSONPlan(elemType)
			vals := make([]any, len(items))
			rv := reflect.ValueOf(items)
			for i := range len(items) {
				vals[i] = structValueToJSObject(vm, rv.Index(i), plan)
			}
			arr = vm.NewArray(vals...)
		case reflect.Pointer:
			vals := make([]any, len(items))
			rv := reflect.ValueOf(items)
			if elemType.Elem().Kind() == reflect.Struct {
				plan := getStructJSONPlan(elemType.Elem())
				for i := range len(items) {
					el := rv.Index(i)
					if el.IsNil() {
						vals[i] = goja.Null()
					} else {
						vals[i] = structValueToJSObject(vm, el.Elem(), plan)
					}
				}
			} else {
				for i := range len(items) {
					vals[i] = reflectToJSJSONValue(vm, rv.Index(i))
				}
			}
			arr = vm.NewArray(vals...)
		case reflect.Interface, reflect.Slice, reflect.Array, reflect.Map:
			vals := make([]any, len(items))
			for i, item := range items {
				vals[i] = toJSJSONValue(vm, item)
			}
			arr = vm.NewArray(vals...)
		default:
			vals := make([]any, len(items))
			for i, item := range items {
				vals[i] = item
			}
			arr = vm.NewArray(vals...)
		}
	}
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
		vals := make([]any, len(x))
		for i, item := range x {
			vals[i] = item
		}
		return vm.NewArray(vals...)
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
