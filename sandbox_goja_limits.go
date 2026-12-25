package main

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dop251/goja"
)

// defaultMaxJSAllocBytes caps any single native allocation inside wrapped Goja
// builtins (String.prototype.repeat/padStart/padEnd, Array.prototype.join,
// ArrayBuffer, and TypedArray constructors) to 16 MiB, well below the 64 MiB
// execLedger read quota.
const defaultMaxJSAllocBytes int64 = 16 * 1024 * 1024

var gojaArrayBufferType = reflect.TypeOf(goja.ArrayBuffer{})

type typedArraySpec struct {
	name     string
	elemSize int64
}

var standardTypedArrays = []typedArraySpec{
	{name: "Int8Array", elemSize: 1},
	{name: "Uint8Array", elemSize: 1},
	{name: "Uint8ClampedArray", elemSize: 1},
	{name: "Int16Array", elemSize: 2},
	{name: "Uint16Array", elemSize: 2},
	{name: "Int32Array", elemSize: 4},
	{name: "Uint32Array", elemSize: 4},
	{name: "Float32Array", elemSize: 4},
	{name: "Float64Array", elemSize: 8},
	{name: "BigInt64Array", elemSize: 8},
	{name: "BigUint64Array", elemSize: 8},
}

const maxStandardTypedArrayElemSize int64 = 8

type typedArrayRuntimeMeta struct {
	elemSizes    map[*goja.Object]int64
	ctorNames    map[*goja.Object]string
	lengthGetter goja.Callable
	origIterObj  *goja.Object
}

func captureTypedArrayMeta(vm *goja.Runtime) *typedArrayRuntimeMeta {
	meta := &typedArrayRuntimeMeta{
		elemSizes: make(map[*goja.Object]int64, len(standardTypedArrays)*3),
		ctorNames: make(map[*goja.Object]string, len(standardTypedArrays)*2),
	}

	if u8Val := vm.Get("Uint8Array"); u8Val != nil && !goja.IsUndefined(u8Val) {
		if taCtor := u8Val.ToObject(vm).Prototype(); taCtor != nil {
			if taProtoVal := taCtor.Get("prototype"); taProtoVal != nil && !goja.IsUndefined(taProtoVal) {
				taProtoObj := taProtoVal.ToObject(vm)
				if iterVal := taProtoObj.GetSymbol(goja.SymIterator); iterVal != nil {
					if iterObj, ok := iterVal.(*goja.Object); ok {
						meta.origIterObj = iterObj
					}
				}
				if objCtorVal := vm.Get("Object"); objCtorVal != nil && !goja.IsUndefined(objCtorVal) {
					objCtor := objCtorVal.ToObject(vm)
					if getDesc, ok := goja.AssertFunction(objCtor.Get("getOwnPropertyDescriptor")); ok {
						if descVal, err := getDesc(objCtor, taProtoObj, vm.ToValue("length")); err == nil && descVal != nil && !goja.IsUndefined(descVal) && !goja.IsNull(descVal) {
							if getter, ok := goja.AssertFunction(descVal.ToObject(vm).Get("get")); ok {
								meta.lengthGetter = getter
							}
						}
					}
				}
			}
		}
	}

	for _, spec := range standardTypedArrays {
		origVal := vm.Get(spec.name)
		if origVal == nil || goja.IsUndefined(origVal) {
			continue
		}
		origObj := origVal.ToObject(vm)
		meta.elemSizes[origObj] = spec.elemSize
		meta.ctorNames[origObj] = spec.name
		if protoVal := origObj.Get("prototype"); protoVal != nil && !goja.IsUndefined(protoVal) && !goja.IsNull(protoVal) {
			meta.elemSizes[protoVal.ToObject(vm)] = spec.elemSize
		}
	}

	return meta
}

func (m *typedArrayRuntimeMeta) nativeTypedArrayLength(obj *goja.Object) (int64, bool) {
	if m == nil || m.lengthGetter == nil || obj == nil {
		return 0, false
	}
	v, err := m.lengthGetter(obj)
	if err != nil {
		return 0, false
	}
	return toJSLength(v), true
}

func (m *typedArrayRuntimeMeta) resolveElemSizeAndName(thisObj *goja.Object) (int64, string) {
	builtinName := "TypedArray.from"
	if thisObj == nil {
		return maxStandardTypedArrayElemSize, builtinName
	}

	if m != nil {
		if name, ok := m.ctorNames[thisObj]; ok && name != "" {
			builtinName = name + ".from"
		}
		// Walk the constructor's [[Prototype]] chain first (handles intrinsic ctors & ES6 subclasses).
		for cur, depth := thisObj, 0; cur != nil && depth < 64; cur, depth = cur.Prototype(), depth+1 {
			if elemSize, ok := m.elemSizes[cur]; ok {
				if builtinName == "TypedArray.from" {
					if name, ok := m.ctorNames[cur]; ok && name != "" {
						builtinName = name + ".from"
					}
				}
				return elemSize, builtinName
			}
		}
		// Fall back to walking thisObj.prototype's [[Prototype]] chain.
		if protoVal := thisObj.Get("prototype"); protoVal != nil {
			if protoObj, ok := protoVal.(*goja.Object); ok {
				for cur, depth := protoObj, 0; cur != nil && depth < 64; cur, depth = cur.Prototype(), depth+1 {
					if elemSize, ok := m.elemSizes[cur]; ok {
						return elemSize, builtinName
					}
				}
			}
		}
	}

	return maxStandardTypedArrayElemSize, builtinName
}

// installBuiltinAllocLimits wraps allocation-heavy Goja builtins with
// pre-allocation byte caps so a single JS call cannot exhaust process memory
// or bypass timeoutMs inside native Go code.
func installBuiltinAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}

	// Capture intrinsics in closures before any user script runs.
	rangeErrorCtor := vm.Get("RangeError")
	var reflectConstruct goja.Callable
	if reflectObj := vm.Get("Reflect"); reflectObj != nil && !goja.IsUndefined(reflectObj) {
		if rc, ok := goja.AssertFunction(reflectObj.ToObject(vm).Get("construct")); ok {
			reflectConstruct = rc
		}
	}
	taMeta := captureTypedArrayMeta(vm)

	wrapStringProtoAllocBuiltins(vm, rangeErrorCtor, maxBytes)
	wrapArrayProtoJoin(vm, rangeErrorCtor, maxBytes, budget)
	wrapArrayBufferCtor(vm, rangeErrorCtor, reflectConstruct, maxBytes)
	wrapTypedArrayFrom(vm, rangeErrorCtor, taMeta, maxBytes, budget)
	for _, spec := range standardTypedArrays {
		wrapTypedArrayCtor(vm, rangeErrorCtor, reflectConstruct, taMeta, spec.name, spec.elemSize, maxBytes, budget)
	}
}

func throwAllocRangeError(vm *goja.Runtime, rangeErrorCtor goja.Value, builtin string, maxBytes int64) {
	msg := fmt.Sprintf("%s allocation exceeds limit of %d bytes", builtin, maxBytes)
	if rangeErrorCtor != nil && !goja.IsUndefined(rangeErrorCtor) {
		if errObj, err := vm.New(rangeErrorCtor, vm.ToValue(msg)); err == nil && errObj != nil {
			panic(errObj)
		}
	}
	panic(vm.NewGoError(fmt.Errorf("RangeError: %s", msg)))
}

func rethrowGojaErr(vm *goja.Runtime, err error) {
	if ex, ok := err.(*goja.Exception); ok {
		panic(ex.Value())
	}
	panic(vm.NewGoError(err))
}

func jsToStringChecked(vm *goja.Runtime, v goja.Value) string {
	if _, isSym := v.(*goja.Symbol); isSym {
		panic(vm.NewTypeError("Cannot convert a Symbol value to a string"))
	}
	return v.String()
}

func toJSLength(v goja.Value) int64 {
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

func stringUTF16Stats(s string) (utf16Len int64, nonASCII bool) {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			nonASCII = true
			break
		}
	}
	if !nonASCII {
		return int64(len(s)), false
	}
	var units int64
	for _, r := range s {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units, true
}

func jsStringAllocBytes(s string) (bytes int64, utf16Len int64, nonASCII bool) {
	utf16Len, nonASCII = stringUTF16Stats(s)
	bytes = int64(len(s))
	if nonASCII && utf16Len*2 > bytes {
		bytes = utf16Len * 2
	}
	return bytes, utf16Len, nonASCII
}

func defineHardenedProp(obj *goja.Object, name string, val goja.Value) {
	_ = obj.DefineDataProperty(name, val, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
}

func wrapStringProtoAllocBuiltins(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64) {
	strCtor := vm.Get("String")
	if strCtor == nil || goja.IsUndefined(strCtor) {
		return
	}
	strProtoVal := strCtor.ToObject(vm).Get("prototype")
	if strProtoVal == nil || goja.IsUndefined(strProtoVal) {
		return
	}
	strProto := strProtoVal.ToObject(vm)

	if origRepeat, ok := goja.AssertFunction(strProto.Get("repeat")); ok {
		defineHardenedProp(strProto, "repeat", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origRepeat(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			s := jsToStringChecked(vm, call.This)
			n := call.Argument(0).ToFloat()
			if math.IsNaN(n) {
				return vm.ToValue("")
			}
			if math.IsInf(n, 1) || math.IsInf(n, -1) || n < 0 {
				if n < 0 && math.Trunc(n) == 0 {
					return vm.ToValue("")
				}
				res, err := origRepeat(vm.ToValue(s), vm.ToValue(n))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			count := math.Trunc(n)
			if count == 0 || len(s) == 0 {
				return vm.ToValue("")
			}
			unitBytes, _, _ := jsStringAllocBytes(s)
			if unitBytes > 0 && count > float64(maxBytes/unitBytes) {
				throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.repeat", maxBytes)
			}
			res, err := origRepeat(vm.ToValue(s), vm.ToValue(int64(count)))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	wrapPad := func(methodName, fullName string) {
		origPad, ok := goja.AssertFunction(strProto.Get(methodName))
		if !ok {
			return
		}
		defineHardenedProp(strProto, methodName, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origPad(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			s := jsToStringChecked(vm, call.This)
			targetLen := toJSLength(call.Argument(0))
			strUTF16Len, strNonASCII := stringUTF16Stats(s)
			if targetLen <= strUTF16Len {
				return vm.ToValue(s)
			}

			filler := " "
			if arg1 := call.Argument(1); arg1 != nil && !goja.IsUndefined(arg1) {
				filler = jsToStringChecked(vm, arg1)
				if len(filler) == 0 {
					return vm.ToValue(s)
				}
			}

			fillerUTF16Len, fillerNonASCII := stringUTF16Stats(filler)
			if !strNonASCII && !fillerNonASCII {
				if targetLen > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, fullName, maxBytes)
				}
			} else {
				// Goja stores non-ASCII strings as []uint16 (2 bytes per UTF-16 code unit).
				if targetLen > maxBytes/2 {
					throwAllocRangeError(vm, rangeErrorCtor, fullName, maxBytes)
				}
				// Also bound UTF-8 representation length.
				remaining := targetLen - strUTF16Len
				fillerBytes := int64(len(filler))
				fullReps := remaining / fillerUTF16Len
				remUnits := remaining % fillerUTF16Len
				var remBytes int64
				if remUnits > 0 {
					remBytes = fillerBytes
				}
				if fillerBytes > 0 && fullReps > (maxBytes-int64(len(s))-remBytes)/fillerBytes {
					throwAllocRangeError(vm, rangeErrorCtor, fullName, maxBytes)
				}
			}

			res, err := origPad(vm.ToValue(s), vm.ToValue(targetLen), vm.ToValue(filler))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	wrapPad("padStart", "String.prototype.padStart")
	wrapPad("padEnd", "String.prototype.padEnd")
}

func wrapArrayProtoJoin(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	arrCtor := vm.Get("Array")
	if arrCtor == nil || goja.IsUndefined(arrCtor) {
		return
	}
	arrProtoVal := arrCtor.ToObject(vm).Get("prototype")
	if arrProtoVal == nil || goja.IsUndefined(arrProtoVal) {
		return
	}
	arrProto := arrProtoVal.ToObject(vm)

	origJoin, ok := goja.AssertFunction(arrProto.Get("join"))
	if !ok {
		return
	}
	activeJoin := make(map[*goja.Object]struct{})
	defineHardenedProp(arrProto, "join", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if isJSNullish(call.This) {
			res, err := origJoin(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}

		o := call.This.ToObject(vm)
		if _, seen := activeJoin[o]; seen {
			return vm.ToValue("")
		}
		activeJoin[o] = struct{}{}
		defer delete(activeJoin, o)

		l := toJSLength(o.Get("length"))

		sep := ","
		if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
			sep = jsToStringChecked(vm, call.Arguments[0])
		}
		if l == 0 {
			return vm.ToValue("")
		}

		sepUTF8 := int64(len(sep))
		if l > 1 && sepUTF8 > 0 && l-1 > maxBytes/sepUTF8 {
			throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
		}
		if l > maxBytes {
			throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
		}

		sepUTF16, sepNonASCII := stringUTF16Stats(sep)
		hasNonASCII := l > 1 && sepUTF8 > 0 && sepNonASCII
		if hasNonASCII && l > 1 && sepUTF16 > 0 && l-1 > (maxBytes/2)/sepUTF16 {
			throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
		}

		var sb strings.Builder
		var totalUTF8 int64
		var totalUTF16 int64
		for i := int64(0); i < l; i++ {
			if i&4095 == 0 {
				budget.checkDeadline(vm)
			}
			if i > 0 && sepUTF8 > 0 {
				if sepUTF8 > maxBytes-totalUTF8 {
					throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
				}
				totalUTF8 += sepUTF8
				totalUTF16 += sepUTF16
				if hasNonASCII && totalUTF16 > maxBytes/2 {
					throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
				}
				sb.WriteString(sep)
			}
			el := o.Get(strconv.FormatInt(i, 10))
			if el == nil || goja.IsUndefined(el) || goja.IsNull(el) {
				continue
			}
			es := jsToStringChecked(vm, el)
			if len(es) == 0 {
				continue
			}
			if int64(len(es)) > maxBytes-totalUTF8 {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
			}
			u16, nonASCII := stringUTF16Stats(es)
			if nonASCII {
				hasNonASCII = true
			}
			totalUTF8 += int64(len(es))
			totalUTF16 += u16
			if hasNonASCII && totalUTF16 > maxBytes/2 {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
			}
			sb.WriteString(es)
		}

		return vm.ToValue(sb.String())
	}))
}

func constructWithTarget(vm *goja.Runtime, reflectConstruct goja.Callable, target, proxyObj, newTarget *goja.Object, args []goja.Value) *goja.Object {
	if newTarget == nil || newTarget == proxyObj || reflectConstruct == nil {
		obj, err := vm.New(target, args...)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return obj
	}
	anyArgs := make([]any, len(args))
	for i, a := range args {
		anyArgs[i] = a
	}
	res, err := reflectConstruct(goja.Undefined(), target, vm.NewArray(anyArgs...), newTarget)
	if err != nil {
		rethrowGojaErr(vm, err)
	}
	return res.ToObject(vm)
}

func validateByteLengthArg(vm *goja.Runtime, rangeErrorCtor goja.Value, builtin string, arg goja.Value, elemSize, maxBytes int64) (coerced goja.Value, replaced bool) {
	if arg == nil || goja.IsUndefined(arg) {
		return nil, false
	}
	n := arg.ToFloat()
	if math.IsNaN(n) {
		return vm.ToValue(0), true
	}
	trunc := math.Trunc(n)
	if trunc == 0 {
		return vm.ToValue(0), true
	}
	if trunc < 0 {
		return vm.ToValue(n), true
	}
	maxElems := maxBytes / elemSize
	if math.IsInf(n, 1) || trunc > float64(maxElems) {
		throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
	}
	return vm.ToValue(int64(trunc)), true
}

func makeHasInstanceTrap(vm *goja.Runtime, origObj *goja.Object) goja.Value {
	origHasInstance, ok := goja.AssertFunction(origObj.GetSymbol(goja.SymHasInstance))
	if !ok {
		return nil
	}
	return vm.ToValue(func(call goja.FunctionCall) goja.Value {
		res, err := origHasInstance(origObj, call.Argument(0))
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return res
	})
}

func wrapArrayBufferCtor(vm *goja.Runtime, rangeErrorCtor goja.Value, reflectConstruct goja.Callable, maxBytes int64) {
	origVal := vm.Get("ArrayBuffer")
	if origVal == nil || goja.IsUndefined(origVal) {
		return
	}
	origObj := origVal.ToObject(vm)
	hasInstanceFn := makeHasInstanceTrap(vm, origObj)

	var proxyObj *goja.Object
	proxy := vm.NewProxy(origObj, &goja.ProxyTrapConfig{
		GetSym: func(target *goja.Object, property *goja.Symbol, receiver goja.Value) goja.Value {
			if property == goja.SymHasInstance && hasInstanceFn != nil {
				return hasInstanceFn
			}
			return target.GetSymbol(property)
		},
		Construct: func(target *goja.Object, argumentsList []goja.Value, newTarget *goja.Object) *goja.Object {
			args := argumentsList
			if len(args) > 0 {
				if coerced, replaced := validateByteLengthArg(vm, rangeErrorCtor, "ArrayBuffer", args[0], 1, maxBytes); replaced {
					args = make([]goja.Value, len(argumentsList))
					copy(args, argumentsList)
					args[0] = coerced
				}
			}
			return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, args)
		},
	})
	proxyVal := vm.ToValue(proxy)
	proxyObj = proxyVal.ToObject(vm)

	defineHardenedProp(vm.GlobalObject(), "ArrayBuffer", proxyVal)
	if protoVal := origObj.Get("prototype"); protoVal != nil && !goja.IsUndefined(protoVal) {
		defineHardenedProp(protoVal.ToObject(vm), "constructor", proxyVal)
	}
}

func closeJSIterator(vm *goja.Runtime, iterObj *goja.Object) {
	if iterObj == nil {
		return
	}
	err := tryGoja(vm, func() {
		retVal := iterObj.Get("return")
		if isJSNullish(retVal) {
			return
		}
		if retFn, ok := goja.AssertFunction(retVal); ok {
			if _, callErr := retFn(iterObj); callErr != nil {
				if intr, ok := callErr.(*goja.InterruptedError); ok {
					panic(intr)
				}
			}
		}
	})
	if intr, ok := err.(*goja.InterruptedError); ok {
		panic(intr)
	}
}

func safeJSValueDesc(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if obj, ok := v.(*goja.Object); ok {
		if cn := obj.ClassName(); cn != "" {
			return "[object " + cn + "]"
		}
		return "[object Object]"
	}
	return v.String()
}

func getJSIteratorMethod(vm *goja.Runtime, srcObj *goja.Object) (goja.Callable, *goja.Object) {
	iterVal := srcObj.GetSymbol(goja.SymIterator)
	if isJSNullish(iterVal) {
		return nil, nil
	}
	iterFn, ok := goja.AssertFunction(iterVal)
	if !ok {
		panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(iterVal)))
	}
	iterObj, _ := iterVal.(*goja.Object)
	return iterFn, iterObj
}

func materializeBoundedIterable(vm *goja.Runtime, rangeErrorCtor goja.Value, builtin string, srcObj *goja.Object, iterFn goja.Callable, maxElems, maxBytes int64, budget *vmRegExpBudget) []goja.Value {
	iterVal, err := iterFn(srcObj)
	if err != nil {
		rethrowGojaErr(vm, err)
	}
	iterObj, ok := iterVal.(*goja.Object)
	if !ok {
		panic(vm.NewTypeError("Result of the Symbol.iterator method is not an object"))
	}
	nextFn, ok := goja.AssertFunction(iterObj.Get("next"))
	if !ok {
		panic(vm.NewTypeError("iterator.next is not a function"))
	}

	// Bound intermediate []goja.Value slice memory (16 bytes/slot on 64-bit Go)
	// so narrow TypedArrays (e.g. Uint8Array) cannot amplify 16 MiB into 256+ MiB.
	// Keep a small floor (1024 elems = 16 KiB) so tiny unit-test byte caps still work.
	iterCap := min(maxElems, max(int64(1024), maxBytes/16))
	var values []goja.Value
	for step := int64(0); ; step++ {
		if step&4095 == 0 {
			budget.checkDeadline(vm)
		}
		stepVal, err := nextFn(iterObj)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		stepObj, ok := stepVal.(*goja.Object)
		if !ok {
			panic(vm.NewTypeError("Iterator result is not an object"))
		}
		doneVal := stepObj.Get("done")
		if doneVal != nil && doneVal.ToBoolean() {
			break
		}
		if int64(len(values)) >= iterCap {
			closeJSIterator(vm, iterObj)
			throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
		}
		val := stepObj.Get("value")
		if val == nil {
			val = goja.Undefined()
		}
		values = append(values, val)
	}
	return values
}

func populateTypedArrayFromSlice(vm *goja.Runtime, taObj *goja.Object, values []goja.Value, mapFc goja.Callable, thisArg goja.Value, budget *vmRegExpBudget) {
	for i, val := range values {
		if i&4095 == 0 {
			budget.checkDeadline(vm)
		}
		if val == nil {
			val = goja.Undefined()
		}
		if mapFc != nil {
			mapped, err := mapFc(thisArg, val, vm.ToValue(int64(i)))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			val = mapped
		}
		if err := taObj.Set(strconv.FormatInt(int64(i), 10), val); err != nil {
			rethrowGojaErr(vm, err)
		}
	}
}

func populateTypedArrayFromArrayLike(vm *goja.Runtime, taObj, srcObj *goja.Object, length int64, mapFc goja.Callable, thisArg goja.Value, budget *vmRegExpBudget) {
	for i := int64(0); i < length; i++ {
		if i&4095 == 0 {
			budget.checkDeadline(vm)
		}
		idxKey := strconv.FormatInt(i, 10)
		val := srcObj.Get(idxKey)
		if val == nil {
			val = goja.Undefined()
		}
		if mapFc != nil {
			mapped, err := mapFc(thisArg, val, vm.ToValue(i))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			val = mapped
		}
		if err := taObj.Set(idxKey, val); err != nil {
			rethrowGojaErr(vm, err)
		}
	}
}

func createTypedArrayFromCtor(vm *goja.Runtime, ctorObj *goja.Object, taMeta *typedArrayRuntimeMeta, length int64) *goja.Object {
	taObj, err := vm.New(ctorObj, vm.ToValue(length))
	if err != nil {
		rethrowGojaErr(vm, err)
	}
	if taObj == nil {
		panic(vm.NewTypeError("Invalid TypedArray"))
	}
	taLen, isTA := taMeta.nativeTypedArrayLength(taObj)
	if !isTA {
		panic(vm.NewTypeError("Invalid TypedArray: %s", safeJSValueDesc(taObj)))
	}
	if taLen < length {
		panic(vm.NewTypeError("Derived TypedArray constructor created an array which was too small"))
	}
	return taObj
}

func materializeTypedArrayObject(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	taMeta *typedArrayRuntimeMeta,
	builtin string,
	srcObj *goja.Object,
	maxElems, maxBytes int64,
	mapFc goja.Callable,
	thisArg goja.Value,
	budget *vmRegExpBudget,
	alloc func(length int64) *goja.Object,
) *goja.Object {
	if iterFn, iterObj := getJSIteratorMethod(vm, srcObj); iterFn != nil {
		// Fast-reject native TypedArrays with unmodified intrinsic iterator before iterating.
		if taMeta != nil && iterObj != nil && iterObj == taMeta.origIterObj {
			if taLen, isTA := taMeta.nativeTypedArrayLength(srcObj); isTA && taLen > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
			}
		}
		values := materializeBoundedIterable(vm, rangeErrorCtor, builtin, srcObj, iterFn, maxElems, maxBytes, budget)
		taObj := alloc(int64(len(values)))
		populateTypedArrayFromSlice(vm, taObj, values, mapFc, thisArg, budget)
		return taObj
	}

	length := toJSLength(srcObj.Get("length"))
	if length > maxElems {
		throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
	}
	taObj := alloc(length)
	populateTypedArrayFromArrayLike(vm, taObj, srcObj, length, mapFc, thisArg, budget)
	return taObj
}

func wrapTypedArrayFrom(vm *goja.Runtime, rangeErrorCtor goja.Value, taMeta *typedArrayRuntimeMeta, maxBytes int64, budget *vmRegExpBudget) {
	u8Val := vm.Get("Uint8Array")
	if u8Val == nil || goja.IsUndefined(u8Val) {
		return
	}
	taProto := u8Val.ToObject(vm).Prototype()
	if taProto == nil {
		return
	}
	origFrom, ok := goja.AssertFunction(taProto.Get("from"))
	if !ok {
		return
	}
	defineHardenedProp(taProto, "from", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if isJSNullish(call.This) || len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
			res, err := origFrom(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}

		thisObj := call.This.ToObject(vm)
		if _, isCtor := goja.AssertConstructor(thisObj); !isCtor {
			panic(vm.NewTypeError("%s is not a constructor", safeJSValueDesc(thisObj)))
		}
		var mapFc goja.Callable
		if mapArg := call.Argument(1); mapArg != nil && !goja.IsUndefined(mapArg) {
			fn, ok := goja.AssertFunction(mapArg)
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(mapArg)))
			}
			mapFc = fn
		}
		thisArg := call.Argument(2)
		if thisArg == nil {
			thisArg = goja.Undefined()
		}

		srcObj := call.Arguments[0].ToObject(vm)
		elemSize, builtinName := taMeta.resolveElemSizeAndName(thisObj)
		maxElems := maxBytes / elemSize

		// Fast path: unmodified intrinsic TypedArray source with no mapFn avoids
		// intermediate []goja.Value materialization while preserving BigInt checks.
		if mapFc == nil && taMeta != nil {
			if _, iterObj := getJSIteratorMethod(vm, srcObj); iterObj != nil && iterObj == taMeta.origIterObj {
				if taLen, isTA := taMeta.nativeTypedArrayLength(srcObj); isTA {
					if taLen > maxElems {
						throwAllocRangeError(vm, rangeErrorCtor, builtinName, maxBytes)
					}
					res, err := origFrom(thisObj, srcObj)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
			}
		}

		return materializeTypedArrayObject(
			vm, rangeErrorCtor, taMeta, builtinName, srcObj, maxElems, maxBytes, mapFc, thisArg, budget,
			func(length int64) *goja.Object {
				return createTypedArrayFromCtor(vm, thisObj, taMeta, length)
			},
		)
	}))
}

func wrapTypedArrayCtor(vm *goja.Runtime, rangeErrorCtor goja.Value, reflectConstruct goja.Callable, taMeta *typedArrayRuntimeMeta, name string, elemSize, maxBytes int64, budget *vmRegExpBudget) {
	origVal := vm.Get(name)
	if origVal == nil || goja.IsUndefined(origVal) {
		return
	}
	origObj := origVal.ToObject(vm)
	hasInstanceFn := makeHasInstanceTrap(vm, origObj)
	maxElems := maxBytes / elemSize

	var proxyObj *goja.Object
	proxy := vm.NewProxy(origObj, &goja.ProxyTrapConfig{
		GetSym: func(target *goja.Object, property *goja.Symbol, receiver goja.Value) goja.Value {
			if property == goja.SymHasInstance && hasInstanceFn != nil {
				return hasInstanceFn
			}
			return target.GetSymbol(property)
		},
		Construct: func(target *goja.Object, argumentsList []goja.Value, newTarget *goja.Object) *goja.Object {
			args := argumentsList
			if len(args) > 0 && args[0] != nil && !goja.IsUndefined(args[0]) {
				if argObj, isObj := args[0].(*goja.Object); isObj {
					// Fast path 1: TypedArray view over an existing ArrayBuffer allocates no backing buffer.
					if argObj.ExportType() == gojaArrayBufferType {
						return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, args)
					}
					// Fast path 2: Native TypedArray has an immutable internal length and preserves BigInt mixing checks.
					if taLen, isTA := taMeta.nativeTypedArrayLength(argObj); isTA {
						if taLen > maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, name, maxBytes)
						}
						return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, args)
					}
					// All other objects (arrays, array-likes, iterables, proxies) go through bounded materialization.
					return materializeTypedArrayObject(
						vm, rangeErrorCtor, taMeta, name, argObj, maxElems, maxBytes, nil, goja.Undefined(), budget,
						func(length int64) *goja.Object {
							return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, []goja.Value{vm.ToValue(length)})
						},
					)
				}
				if coerced, replaced := validateByteLengthArg(vm, rangeErrorCtor, name, args[0], elemSize, maxBytes); replaced {
					args = make([]goja.Value, len(argumentsList))
					copy(args, argumentsList)
					args[0] = coerced
				}
			}
			return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, args)
		},
	})
	proxyVal := vm.ToValue(proxy)
	proxyObj = proxyVal.ToObject(vm)

	if taMeta != nil {
		taMeta.elemSizes[proxyObj] = elemSize
		taMeta.ctorNames[proxyObj] = name
	}

	defineHardenedProp(vm.GlobalObject(), name, proxyVal)
	if protoVal := origObj.Get("prototype"); protoVal != nil && !goja.IsUndefined(protoVal) {
		defineHardenedProp(protoVal.ToObject(vm), "constructor", proxyVal)
	}
}
