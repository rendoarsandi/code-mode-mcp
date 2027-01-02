package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dop251/goja"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// defaultMaxJSAllocBytes caps any single native allocation inside wrapped Goja
// builtins (String.prototype.repeat/padStart/padEnd/concat/replace/replaceAll/split/
// normalize/toUpperCase/toLowerCase/toLocaleUpperCase/toLocaleLowerCase,
// Array.from, Array.prototype.join/toLocaleString/fill/concat/flat/slice/splice/map/flatMap/
// filter/copyWithin/reverse/sort/toReversed/toSorted/toSpliced/with/indexOf/lastIndexOf/
// includes/forEach/some/every/reduce/reduceRight/unshift/shift, %TypedArray%.prototype.join/
// toLocaleString, Object.keys/values/entries/getOwnPropertyNames/getOwnPropertyDescriptors/
// assign/fromEntries, Reflect.apply/construct/ownKeys, JSON.stringify, JSON.parse,
// encodeURIComponent, encodeURI, escape, ArrayBuffer, and TypedArray constructors) to
// 16 MiB, well below the 64 MiB execLedger read quota.
const defaultMaxJSAllocBytes int64 = 16 * 1024 * 1024

const (
	objectKeysCostPerEntry        int64 = 16
	objectEntriesCostPerEntry     int64 = 48
	objectAssignCostPerEntry      int64 = 64
	objectDescriptorsCostPerEntry int64 = 128
)

// maxJSApplyArgs caps the argument list length accepted by Function.prototype.apply,
// Reflect.apply, and Reflect.construct so []goja.Value expansion stays well within
// defaultMaxJSAllocBytes and completes in milliseconds (matching V8/SpiderMonkey
// practical call-frame limits).
const maxJSApplyArgs int64 = 131072

// maxFlatRecursionDepth caps recursive nesting depth in Array.prototype.flat so
// cyclic arrays (e.g. a = []; a.push(a); a.flat(Infinity)) fail cleanly with
// RangeError instead of exhausting the Go call stack.
const maxFlatRecursionDepth = 512

// nativeArrayFastPathMaxLen caps the length of native Array / DynamicArray
// receivers delegated directly to Goja's built-in Array.prototype methods so
// no single native call exceeds one 4096-iteration deadline-polling quantum.
const nativeArrayFastPathMaxLen int64 = 4096

const (
	maxProxyUnwrapDepth    = 64
	maxTrackedProxyTargets = 16384
)

var (
	gojaPlainObjectMapType = reflect.TypeOf((map[string]any)(nil))
	gojaArrayBufferType    = reflect.TypeOf(goja.ArrayBuffer{})
	gojaProxyType        = reflect.TypeOf(goja.Proxy{})
	gojaBytesSliceType   = reflect.TypeOf(([]byte)(nil))
	gojaInt8SliceType    = reflect.TypeOf(([]int8)(nil))
	gojaUint16SliceType  = reflect.TypeOf(([]uint16)(nil))
	gojaInt16SliceType   = reflect.TypeOf(([]int16)(nil))
	gojaUint32SliceType  = reflect.TypeOf(([]uint32)(nil))
	gojaInt32SliceType   = reflect.TypeOf(([]int32)(nil))
	gojaFloat32SliceType = reflect.TypeOf(([]float32)(nil))
	gojaFloat64SliceType = reflect.TypeOf(([]float64)(nil))
	gojaInt64SliceType   = reflect.TypeOf(([]int64)(nil))
	gojaUint64SliceType  = reflect.TypeOf(([]uint64)(nil))
	bigIntPtrType        = reflect.TypeOf((*big.Int)(nil))
	smallIntKeys        = func() [4096]string {
		var keys [4096]string
		for i := range keys {
			keys[i] = strconv.Itoa(i)
		}
		return keys
	}()
)

func intKey(i int64) string {
	if i >= 0 && i < int64(len(smallIntKeys)) {
		return smallIntKeys[i]
	}
	return strconv.FormatInt(i, 10)
}

func maxJSElems(maxBytes int64) int64 {
	elems := maxBytes / 16
	if elems < 1 {
		return 1
	}
	return elems
}

func maxApplyArgs(maxBytes int64) int64 {
	return min(maxJSElems(maxBytes), maxJSApplyArgs)
}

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
	elemSizes         map[*goja.Object]int64
	ctorNames         map[*goja.Object]string
	defaultCtors      map[string]*goja.Object
	elemSizeByName    map[string]int64
	lengthGetter      goja.Callable
	bufferGetter      goja.Callable
	byteOffsetGetter  goja.Callable
	toStringTagGetter goja.Callable
	origIterObj       *goja.Object
}

func captureTypedArrayMeta(vm *goja.Runtime) *typedArrayRuntimeMeta {
	meta := &typedArrayRuntimeMeta{
		elemSizes:      make(map[*goja.Object]int64, len(standardTypedArrays)*3),
		ctorNames:      make(map[*goja.Object]string, len(standardTypedArrays)*2),
		defaultCtors:   make(map[string]*goja.Object, len(standardTypedArrays)),
		elemSizeByName: make(map[string]int64, len(standardTypedArrays)),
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
						extractGetter := func(prop goja.Value) goja.Callable {
							if descVal, err := getDesc(objCtor, taProtoObj, prop); err == nil && descVal != nil && !goja.IsUndefined(descVal) && !goja.IsNull(descVal) {
								if getter, ok := goja.AssertFunction(descVal.ToObject(vm).Get("get")); ok {
									return getter
								}
							}
							return nil
						}
						meta.lengthGetter = extractGetter(vm.ToValue("length"))
						meta.bufferGetter = extractGetter(vm.ToValue("buffer"))
						meta.byteOffsetGetter = extractGetter(vm.ToValue("byteOffset"))
						meta.toStringTagGetter = extractGetter(goja.SymToStringTag)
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
		meta.defaultCtors[spec.name] = origObj
		meta.elemSizeByName[spec.name] = spec.elemSize
		if protoVal := origObj.Get("prototype"); protoVal != nil && !goja.IsUndefined(protoVal) && !goja.IsNull(protoVal) {
			meta.elemSizes[protoVal.ToObject(vm)] = spec.elemSize
		}
	}

	return meta
}

func (m *typedArrayRuntimeMeta) nativeTypedArrayLength(obj *goja.Object) (int64, bool) {
	if m == nil || m.lengthGetter == nil || obj == nil || !isTypedArrayExportType(obj.ExportType()) {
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

// installBaselineAllocLimits installs the mandatory baseline allocation caps
// (String.prototype and Array.prototype) without eagerly materializing unused
// intrinsics such as JSON, ArrayBuffer, TypedArrays, or Reflect.
func lazyTAMetaGetter(budget *vmRegExpBudget) func() *typedArrayRuntimeMeta {
	return func() *typedArrayRuntimeMeta {
		if budget != nil {
			return budget.taMeta
		}
		return nil
	}
}

func installBaselineAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	getTAMeta := lazyTAMetaGetter(budget)
	wrapStringProtoAllocBuiltins(vm, rangeErrorCtor, maxBytes, budget)
	wrapStringStaticConstructors(vm, rangeErrorCtor, maxBytes, budget)
	wrapStringProtoIterator(vm, rangeErrorCtor, maxBytes, budget)
	wrapArrayProtoJoin(vm, rangeErrorCtor, maxBytes, budget)
	captureToLocaleStringIntrinsics(vm, budget)
	wrapArrayProtoToLocaleString(vm, rangeErrorCtor, maxBytes, budget)
	wrapArrayProtoAllocBuiltins(vm, rangeErrorCtor, maxBytes, budget)
	wrapArrayProtoIterators(vm, rangeErrorCtor, maxBytes, budget)
	wrapArrayFrom(vm, rangeErrorCtor, getTAMeta, maxBytes, budget)
	wrapGlobalURIEncodeBuiltins(vm, rangeErrorCtor, maxBytes, budget)
	wrapFunctionProtoApply(vm, rangeErrorCtor, getTAMeta, maxBytes, budget)
	installObjectIntrospectionLimits(vm, maxBytes, budget, "")
}

// installJSONAllocLimits installs the JSON.stringify and JSON.parse allocation caps on demand.
func installJSONAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	wrapJSONStringify(vm, rangeErrorCtor, maxBytes, budget)
	wrapJSONParse(vm, rangeErrorCtor, maxBytes, budget)
}

// installTypedArrayAllocLimits installs the %TypedArray%.prototype.join,
// ArrayBuffer, %TypedArray%.from, and all 11 standardTypedArrays constructor
// allocation caps on demand.
func installTypedArrayAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	reflectConstruct := budget.ensureReflectConstruct(vm)
	taMeta := captureTypedArrayMeta(vm)
	if budget != nil {
		budget.taMeta = taMeta
	}
	wrapTypedArrayProtoJoin(vm, rangeErrorCtor, taMeta, maxBytes, budget)
	wrapTypedArrayProtoToLocaleString(vm, rangeErrorCtor, taMeta, maxBytes, budget)
	wrapTypedArrayProtoIterators(vm, rangeErrorCtor, taMeta, maxBytes, budget)
	wrapTypedArrayProtoAllocBuiltins(vm, rangeErrorCtor, taMeta, maxBytes, budget)
	wrapArrayBufferCtor(vm, rangeErrorCtor, reflectConstruct, maxBytes)
	wrapTypedArrayFrom(vm, rangeErrorCtor, taMeta, maxBytes, budget)
	for _, spec := range standardTypedArrays {
		wrapTypedArrayCtor(vm, rangeErrorCtor, reflectConstruct, taMeta, spec.name, spec.elemSize, maxBytes, budget)
	}
}

// installReflectAllocLimits installs Reflect.apply, Reflect.construct, and
// Reflect.ownKeys allocation caps on demand while reusing the unwrapped
// intrinsic Reflect.construct and Reflect.ownKeys.
func installReflectAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	reflectConstruct := budget.ensureReflectConstruct(vm)
	wrapReflectApplyAndConstruct(vm, rangeErrorCtor, reflectConstruct, lazyTAMetaGetter(budget), maxBytes, budget)
	installProxyTrackingLimits(vm, maxBytes, budget)
	installReflectOwnKeysLimit(vm, maxBytes, budget, "")
}

// installBuiltinAllocLimits wraps allocation-heavy Goja builtins with
// pre-allocation byte caps so a single JS call cannot exhaust process memory
// or bypass timeoutMs inside native Go code.
func installBuiltinAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	if budget == nil {
		budget = newVMRegExpBudget()
		budget.maxAllocBytes = maxBytes
	}
	installBaselineAllocLimits(vm, maxBytes, budget)
	installJSONAllocLimits(vm, maxBytes, budget)
	installTypedArrayAllocLimits(vm, maxBytes, budget)
	installReflectAllocLimits(vm, maxBytes, budget)
	installProxyTrackingLimits(vm, maxBytes, budget)
	installCollectionAllocLimits(vm, maxBytes, budget)
	if budget.bigIntHelperName != "" || budget.bigIntDone {
		installBigIntAllocLimits(vm, maxBytes, budget)
	} else {
		installBigIntBuiltinLimits(vm, maxBytes, budget)
	}
}

func throwRangeError(vm *goja.Runtime, rangeErrorCtor goja.Value, msg string) {
	if rangeErrorCtor != nil && !goja.IsUndefined(rangeErrorCtor) {
		if errObj, err := vm.New(rangeErrorCtor, vm.ToValue(msg)); err == nil && errObj != nil {
			panic(errObj)
		}
	}
	panic(vm.NewGoError(fmt.Errorf("RangeError: %s", msg)))
}

func throwAllocRangeError(vm *goja.Runtime, rangeErrorCtor goja.Value, builtin string, maxBytes int64) {
	msg := fmt.Sprintf("%s allocation exceeds limit of %d bytes", builtin, maxBytes)
	throwRangeError(vm, rangeErrorCtor, msg)
}

func throwSyntaxError(vm *goja.Runtime, syntaxErrorCtor goja.Value, msg string) {
	if syntaxErrorCtor != nil && !goja.IsUndefined(syntaxErrorCtor) {
		if errObj, err := vm.New(syntaxErrorCtor, vm.ToValue(msg)); err == nil && errObj != nil {
			panic(errObj)
		}
	}
	panic(vm.NewGoError(fmt.Errorf("SyntaxError: %s", msg)))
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

// jsToStringValueChecked coerces v to a JS primitive String value once,
// rejecting Symbol values (including objects whose toPrimitive yields a Symbol)
// with TypeError while preserving lone UTF-16 surrogates in the returned value.
func jsToStringValueChecked(vm *goja.Runtime, v goja.Value) goja.Value {
	if v == nil {
		v = goja.Undefined()
	}
	if _, isSym := v.(*goja.Symbol); isSym {
		panic(vm.NewTypeError("Cannot convert a Symbol value to a string"))
	}
	strVal := v.ToString()
	if _, isSym := strVal.(*goja.Symbol); isSym {
		panic(vm.NewTypeError("Cannot convert a Symbol value to a string"))
	}
	return strVal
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
	i := 0
	for i+8 <= len(s) {
		if (s[i]|s[i+1]|s[i+2]|s[i+3]|s[i+4]|s[i+5]|s[i+6]|s[i+7])&0x80 != 0 {
			nonASCII = true
			break
		}
		i += 8
	}
	if !nonASCII {
		for ; i < len(s); i++ {
			if s[i] >= utf8.RuneSelf {
				nonASCII = true
				break
			}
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

const boundedBuilderSlabSize = 64 * 1024

type boundedStringBuilder struct {
	vm             *goja.Runtime
	rangeErrorCtor goja.Value
	builtin        string
	maxBytes       int64
	slabs          [][]byte
	cur            []byte
	totalUTF8      int64
	checkedUTF8    int64
	checkedSlabIdx int
	checkedSlabOff int
	totalUTF16     int64
	hasNonASCII    bool
}

func newBoundedStringBuilder(vm *goja.Runtime, rangeErrorCtor goja.Value, builtin string, maxBytes int64) *boundedStringBuilder {
	return &boundedStringBuilder{
		vm:             vm,
		rangeErrorCtor: rangeErrorCtor,
		builtin:        builtin,
		maxBytes:       maxBytes,
	}
}

func (b *boundedStringBuilder) flushSlab(minCap int) {
	if len(b.cur) > 0 {
		b.slabs = append(b.slabs, b.cur)
	}
	sz := boundedBuilderSlabSize
	if minCap > sz {
		sz = minCap
	}
	b.cur = make([]byte, 0, sz)
}

func (b *boundedStringBuilder) writeString(s string) {
	if len(s) == 0 {
		return
	}
	n := int64(len(s))
	if n > b.maxBytes-b.totalUTF8 {
		throwAllocRangeError(b.vm, b.rangeErrorCtor, b.builtin, b.maxBytes)
	}
	b.totalUTF8 += n
	if b.cur == nil {
		capSz := len(s)
		if capSz < 256 {
			capSz = 256
		}
		b.cur = make([]byte, 0, capSz)
	} else if len(b.cur)+len(s) > cap(b.cur) {
		b.flushSlab(len(s))
	}
	b.cur = append(b.cur, s...)
	// For any valid UTF-8 string, utf16Len <= len(s), so utf16Bytes = 2*utf16Len <= 2*totalUTF8.
	// Thus UTF-16 representation can only exceed maxBytes when totalUTF8 > maxBytes/2.
	if b.totalUTF8 > b.maxBytes/2 {
		b.checkUTF16Bound()
	}
}

func (b *boundedStringBuilder) writeBytes(p []byte) {
	if len(p) == 0 {
		return
	}
	n := int64(len(p))
	if n > b.maxBytes-b.totalUTF8 {
		throwAllocRangeError(b.vm, b.rangeErrorCtor, b.builtin, b.maxBytes)
	}
	b.totalUTF8 += n
	if b.cur == nil {
		capSz := len(p)
		if capSz < 256 {
			capSz = 256
		}
		b.cur = make([]byte, 0, capSz)
	} else if len(b.cur)+len(p) > cap(b.cur) {
		b.flushSlab(len(p))
	}
	b.cur = append(b.cur, p...)
	if b.totalUTF8 > b.maxBytes/2 {
		b.checkUTF16Bound()
	}
}

func (b *boundedStringBuilder) writeASCIIByte(c byte) {
	if 1 > b.maxBytes-b.totalUTF8 {
		throwAllocRangeError(b.vm, b.rangeErrorCtor, b.builtin, b.maxBytes)
	}
	b.totalUTF8++
	if b.cur == nil {
		b.cur = make([]byte, 0, 256)
	} else if len(b.cur) >= cap(b.cur) {
		b.flushSlab(boundedBuilderSlabSize)
	}
	b.cur = append(b.cur, c)
	if b.totalUTF8 > b.maxBytes/2 {
		if b.checkedUTF8 == b.totalUTF8-1 {
			b.checkedUTF8 = b.totalUTF8
			b.checkedSlabIdx = len(b.slabs)
			b.checkedSlabOff = len(b.cur)
			b.totalUTF16++
			if b.hasNonASCII && b.totalUTF16 > b.maxBytes/2 {
				throwAllocRangeError(b.vm, b.rangeErrorCtor, b.builtin, b.maxBytes)
			}
		} else {
			b.checkUTF16Bound()
		}
	}
}

func bytesUTF16Stats(b []byte) (utf16Len int64, nonASCII bool) {
	for i := 0; i < len(b); i++ {
		if b[i] >= utf8.RuneSelf {
			nonASCII = true
			break
		}
	}
	if !nonASCII {
		return int64(len(b)), false
	}
	var units int64
	for len(b) > 0 {
		r, sz := utf8.DecodeRune(b)
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
		b = b[sz:]
	}
	return units, true
}

func (b *boundedStringBuilder) checkUTF16Bound() {
	scanChunk := func(chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		u16, nonASCII := bytesUTF16Stats(chunk)
		if nonASCII {
			b.hasNonASCII = true
		}
		b.totalUTF16 += u16
		b.checkedUTF8 += int64(len(chunk))
		if b.hasNonASCII && b.totalUTF16 > b.maxBytes/2 {
			throwAllocRangeError(b.vm, b.rangeErrorCtor, b.builtin, b.maxBytes)
		}
	}
	for b.checkedSlabIdx < len(b.slabs) {
		slab := b.slabs[b.checkedSlabIdx]
		scanChunk(slab[b.checkedSlabOff:])
		b.checkedSlabIdx++
		b.checkedSlabOff = 0
	}
	if b.checkedSlabOff < len(b.cur) {
		scanChunk(b.cur[b.checkedSlabOff:])
		b.checkedSlabOff = len(b.cur)
	}
}

func (b *boundedStringBuilder) String() string {
	if b.totalUTF8 == 0 {
		return ""
	}
	if len(b.slabs) == 0 {
		return string(b.cur)
	}
	var sb strings.Builder
	sb.Grow(int(b.totalUTF8))
	for _, slab := range b.slabs {
		sb.Write(slab)
	}
	sb.Write(b.cur)
	return sb.String()
}

func toJSIntegerOrInfinity(v goja.Value) (val int64, inf int) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0, 0
	}
	f := v.ToFloat()
	if math.IsNaN(f) || f == 0 {
		return 0, 0
	}
	if math.IsInf(f, 1) {
		return 0, 1
	}
	if math.IsInf(f, -1) {
		return 0, -1
	}
	t := math.Trunc(f)
	if t >= float64(maxJSSafeInt) {
		return maxJSSafeInt, 0
	}
	if t <= -float64(maxJSSafeInt) {
		return -maxJSSafeInt, 0
	}
	return int64(t), 0
}

func toJSUint32(v goja.Value) uint32 {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0
	}
	f := v.ToFloat()
	if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
		return 0
	}
	t := math.Mod(math.Trunc(f), 4294967296.0)
	if t < 0 {
		t += 4294967296.0
	}
	return uint32(t)
}

func getSymbolMethod(vm *goja.Runtime, v goja.Value, sym *goja.Symbol) (goja.Callable, bool) {
	if isJSNullish(v) {
		return nil, false
	}
	m := v.ToObject(vm).GetSymbol(sym)
	if isJSNullish(m) {
		return nil, false
	}
	fn, ok := goja.AssertFunction(m)
	if !ok {
		panic(vm.NewTypeError("Property is not a function"))
	}
	return fn, true
}

func isRegExpObject(v goja.Value) bool {
	obj, ok := v.(*goja.Object)
	if !ok {
		return false
	}
	matcher := obj.GetSymbol(goja.SymMatch)
	if matcher != nil && !goja.IsUndefined(matcher) {
		return matcher.ToBoolean()
	}
	return obj.ClassName() == "RegExp"
}

// expandReplacementTemplate implements ES GetSubstitution writing directly into
// a boundedStringBuilder so $-substitution expansion cannot bypass maxBytes.
func expandReplacementTemplate(
	b *boundedStringBuilder,
	template string,
	matched string,
	str string,
	posByte int,
	captures []goja.Value,
	namedCaptures goja.Value,
) {
	if !strings.ContainsRune(template, '$') {
		b.writeString(template)
		return
	}
	n := len(template)
	i := 0
	for i < n {
		dollar := strings.IndexByte(template[i:], '$')
		if dollar < 0 {
			b.writeString(template[i:])
			return
		}
		if dollar > 0 {
			b.writeString(template[i : i+dollar])
		}
		i += dollar
		if i+1 >= n {
			b.writeASCIIByte('$')
			return
		}
		next := template[i+1]
		switch next {
		case '$':
			b.writeASCIIByte('$')
			i += 2
		case '&':
			b.writeString(matched)
			i += 2
		case '`':
			if posByte > 0 {
				if posByte > len(str) {
					posByte = len(str)
				}
				b.writeString(str[:posByte])
			}
			i += 2
		case '\'':
			tailPos := posByte + len(matched)
			if tailPos < len(str) {
				b.writeString(str[tailPos:])
			}
			i += 2
		case '<':
			if namedCaptures == nil || goja.IsUndefined(namedCaptures) {
				b.writeString("$<")
				i += 2
				continue
			}
			closeIdx := strings.IndexByte(template[i+2:], '>')
			if closeIdx < 0 {
				b.writeString("$<")
				i += 2
				continue
			}
			groupName := template[i+2 : i+2+closeIdx]
			if groupVal := namedCaptures.ToObject(b.vm).Get(groupName); groupVal != nil && !goja.IsUndefined(groupVal) {
				b.writeString(jsToStringChecked(b.vm, groupVal))
			}
			i += 2 + closeIdx + 1
		default:
			if len(captures) > 0 && next >= '0' && next <= '9' {
				d1 := int(next - '0')
				consumed := 2
				idx := d1
				if i+2 < n && template[i+2] >= '0' && template[i+2] <= '9' {
					d2 := d1*10 + int(template[i+2]-'0')
					if d2 >= 1 && d2 <= len(captures) {
						idx = d2
						consumed = 3
					}
				}
				if idx >= 1 && idx <= len(captures) {
					capVal := captures[idx-1]
					if capVal != nil && !goja.IsUndefined(capVal) {
						b.writeString(jsToStringChecked(b.vm, capVal))
					}
					i += consumed
					continue
				}
			}
			b.writeASCIIByte('$')
			i++
		}
	}
}

func byteOffsetToUTF16Pos(s string, byteOff int) int {
	if byteOff <= 0 {
		return 0
	}
	if byteOff > len(s) {
		byteOff = len(s)
	}
	u16, _ := stringUTF16Stats(s[:byteOff])
	return int(u16)
}

const boundedTransformChunkSize = 32 * 1024

var gojaLowerFixupPattern = []byte{0xCD, 0x85, 0xCF, 0x82} // U+0345 + U+03C2

// gojaLowerFixup reproduces Goja's toLower workaround for (!U+03B1, U+0345, U+03C2) -> U+03C3
// across streaming chunk boundaries without materializing a full []rune slice.
type gojaLowerFixup struct {
	prev2 rune
	prev1 rune
}

func newGojaLowerFixup() *gojaLowerFixup {
	return &gojaLowerFixup{prev2: -1, prev1: -1}
}

func (f *gojaLowerFixup) apply(p []byte) {
	if len(p) == 0 {
		return
	}
	if f.prev2 != 0x03b1 && f.prev1 == 0x0345 && len(p) >= 2 && p[0] == 0xCF && p[1] == 0x82 {
		p[1] = 0x83
	}
	off := 0
	for {
		rel := bytes.Index(p[off:], gojaLowerFixupPattern)
		if rel < 0 {
			break
		}
		idx := off + rel
		precededByAlpha := false
		if idx == 0 {
			precededByAlpha = f.prev1 == 0x03b1
		} else if idx >= 2 && p[idx-2] == 0xCE && p[idx-1] == 0xB1 {
			precededByAlpha = true
		}
		if !precededByAlpha {
			p[idx+3] = 0x83
		}
		off = idx + 4
	}
	r1, sz1 := utf8.DecodeLastRune(p)
	if sz1 < len(p) {
		r2, _ := utf8.DecodeLastRune(p[:len(p)-sz1])
		f.prev2 = r2
		f.prev1 = r1
	} else {
		f.prev2 = f.prev1
		f.prev1 = r1
	}
}

// classifyUndLowerRune returns how rune r affects golang.org/x/text/cases's
// undLowerCaser inter-word state:
//   - 1: resets to inter-word (NotCasedAndNotCaseIgnorable)
//   - -1: enters mid-word (Cased)
//   - 0: preserves current inter-word state (CaseIgnorable and not Cased)
func classifyUndLowerRune(caser cases.Caser, r rune) int {
	if r < utf8.RuneSelf {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return -1
		}
		// ASCII case-ignorable runes per Unicode DerivedCoreProperties:
		// '\'' (0x27), '.' (0x2E), ':' (0x3A), '^' (0x5E), '`' (0x60)
		if r == '\'' || r == '.' || r == ':' || r == '^' || r == '`' {
			return 0
		}
		return 1
	}
	var src [16]byte
	var dst [32]byte
	src[0] = 'a'
	n := utf8.EncodeRune(src[1:], r)
	src[1+n] = 0xCE
	src[2+n] = 0xA3 // U+03A3 (Σ)
	nDst, _, _ := caser.Transform(dst[:], src[:3+n], true)
	if nDst >= 2 && dst[nDst-2] == 0xCF && dst[nDst-1] == 0x83 { // σ
		return 1
	}
	nDst, _, _ = caser.Transform(dst[:], src[1:3+n], true)
	if nDst >= 2 && dst[nDst-2] == 0xCF && dst[nDst-1] == 0x82 { // ς
		return -1
	}
	return 0
}

func updateUndLowerInterWord(caser cases.Caser, consumed []byte, interWord bool) bool {
	for len(consumed) > 0 {
		r, sz := utf8.DecodeLastRune(consumed)
		consumed = consumed[:len(consumed)-sz]
		switch classifyUndLowerRune(caser, r) {
		case 1:
			return true
		case -1:
			return false
		}
	}
	return interWord
}

// runBoundedTransform streams s through tr into a boundedStringBuilder, checking
// budget.checkDeadline(vm) on every chunk and failing closed with RangeError as
// soon as output UTF-8 or UTF-16 bytes exceed maxBytes.
func runBoundedTransform(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	builtin string,
	maxBytes int64,
	budget *vmRegExpBudget,
	tr transform.Transformer,
	s string,
	postChunk func([]byte),
	trackLowerInterWord bool,
) string {
	b := newBoundedStringBuilder(vm, rangeErrorCtor, builtin, maxBytes)
	inCap := boundedTransformChunkSize
	if len(s) < inCap {
		inCap = len(s)
	}
	if inCap < 256 {
		inCap = 256
	}
	// Reserve 1 leading byte so toLower can prepend 'a' to carry mid-word state
	// across chunk boundaries (working around undLowerCaser's stateless Transform).
	inBuf := make([]byte, inCap+1)
	outCap := boundedTransformChunkSize
	if maxBytes+64 < int64(outCap) {
		outCap = int(maxBytes) + 64
	}
	if outCap < norm.MaxTransformChunkSize {
		outCap = norm.MaxTransformChunkSize
	}
	outBuf := make([]byte, outCap)

	inStart, inEnd := 1, 1
	sPos := 0
	interWord := true
	var lowerCaser cases.Caser
	if trackLowerInterWord {
		lowerCaser, _ = tr.(cases.Caser)
	}

	for {
		budget.checkDeadline(vm)

		if sPos < len(s) && (inStart > 1 || inEnd < len(inBuf)) {
			if inStart > 1 {
				copy(inBuf[1:], inBuf[inStart:inEnd])
				inEnd -= inStart - 1
				inStart = 1
			}
			n := copy(inBuf[inEnd:], s[sPos:])
			inEnd += n
			sPos += n
		}
		atEOF := sPos == len(s)

		var srcSlice []byte
		prepended := false
		if trackLowerInterWord && !interWord && inStart < inEnd {
			inBuf[inStart-1] = 'a'
			srcSlice = inBuf[inStart-1 : inEnd]
			prepended = true
		} else {
			srcSlice = inBuf[inStart:inEnd]
		}

		nDst, nSrc, err := tr.Transform(outBuf, srcSlice, atEOF)
		realNDst := nDst
		if prepended {
			if nSrc > 0 {
				nSrc--
				if nDst > 0 {
					realNDst = nDst - 1
					chunk := outBuf[1:nDst]
					if postChunk != nil {
						postChunk(chunk)
					}
					b.writeBytes(chunk)
				}
			}
		} else if nDst > 0 {
			chunk := outBuf[:nDst]
			if postChunk != nil {
				postChunk(chunk)
			}
			b.writeBytes(chunk)
		}
		if trackLowerInterWord && nSrc > 0 {
			interWord = updateUndLowerInterWord(lowerCaser, inBuf[inStart:inStart+nSrc], interWord)
		}
		inStart += nSrc

		if err == nil {
			if inStart == inEnd && atEOF {
				break
			}
			continue
		}
		if err == transform.ErrShortDst {
			if realNDst == 0 && nSrc == 0 {
				if int64(len(outBuf)) > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
				}
				nextCap := int64(len(outBuf)) * 2
				if nextCap > maxBytes+64 {
					nextCap = maxBytes + 64
				}
				outBuf = make([]byte, int(nextCap))
			}
			continue
		}
		if err == transform.ErrShortSrc {
			if atEOF {
				break
			}
			if nSrc == 0 && inStart == 1 && inEnd == len(inBuf) {
				// For toLower Case_Ignorable lookahead (e.g. Sigma + repeated apostrophes),
				// buffered bytes emit >= 1 output byte each, so exceeding maxBytes - totalUTF8
				// guarantees the final output exceeds maxBytes; fail closed before unbounded growth.
				maxLookahead := maxBytes - b.totalUTF8 + 64
				if !trackLowerInterWord {
					maxLookahead = max(maxBytes*2+64, int64(boundedTransformChunkSize))
				}
				if int64(inEnd-1) > maxLookahead {
					throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
				}
				rem := len(s) - sPos
				nextCap := (len(inBuf)-1)*2 + 1
				if nextCap > inEnd+rem {
					nextCap = inEnd + rem
				}
				if int64(nextCap-1) > maxLookahead+1 {
					nextCap = int(maxLookahead) + 2
				}
				grown := make([]byte, nextCap)
				copy(grown[1:], inBuf[1:inEnd])
				inBuf = grown
			}
			continue
		}
		rethrowGojaErr(vm, err)
	}
	return b.String()
}

func wrapStringProtoAllocBuiltins(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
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

	if origConcat, ok := goja.AssertFunction(strProto.Get("concat")); ok {
		defineHardenedProp(strProto, "concat", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origConcat(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			s := jsToStringChecked(vm, call.This)
			if len(call.Arguments) == 0 {
				return vm.ToValue(s)
			}
			totalUTF8 := int64(len(s))
			if totalUTF8 > maxBytes {
				throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.concat", maxBytes)
			}
			parts := make([]string, len(call.Arguments))
			for i, arg := range call.Arguments {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				as := jsToStringChecked(vm, arg)
				n := int64(len(as))
				if n > maxBytes-totalUTF8 {
					throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.concat", maxBytes)
				}
				totalUTF8 += n
				parts[i] = as
			}
			if totalUTF8 > maxBytes/2 {
				totalUTF16, hasNonASCII := stringUTF16Stats(s)
				for i, p := range parts {
					if i&4095 == 0 {
						budget.checkDeadline(vm)
					}
					u16, nonASCII := stringUTF16Stats(p)
					if nonASCII {
						hasNonASCII = true
					}
					totalUTF16 += u16
					if hasNonASCII && totalUTF16 > maxBytes/2 {
						throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.concat", maxBytes)
					}
				}
			}
			var sb strings.Builder
			sb.Grow(int(totalUTF8))
			sb.WriteString(s)
			for i, p := range parts {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				sb.WriteString(p)
			}
			return vm.ToValue(sb.String())
		}))
	}

	if origReplace, ok := goja.AssertFunction(strProto.Get("replace")); ok {
		defineHardenedProp(strProto, "replace", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origReplace(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			searchVal := call.Argument(0)
			replaceVal := call.Argument(1)
			if replacer, ok := getSymbolMethod(vm, searchVal, goja.SymReplace); ok {
				res, err := replacer(searchVal, call.This, replaceVal)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			str := jsToStringChecked(vm, call.This)
			searchStr := jsToStringChecked(vm, searchVal)
			fn, isFunc := goja.AssertFunction(replaceVal)
			var replaceStr string
			if !isFunc {
				replaceStr = jsToStringChecked(vm, replaceVal)
			}

			idx := strings.Index(str, searchStr)
			if idx < 0 {
				return vm.ToValue(str)
			}
			b := newBoundedStringBuilder(vm, rangeErrorCtor, "String.prototype.replace", maxBytes)
			b.writeString(str[:idx])
			if isFunc {
				posUTF16 := byteOffsetToUTF16Pos(str, idx)
				repVal, err := fn(goja.Undefined(), vm.ToValue(searchStr), vm.ToValue(posUTF16), vm.ToValue(str))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				b.writeString(jsToStringChecked(vm, repVal))
			} else {
				expandReplacementTemplate(b, replaceStr, searchStr, str, idx, nil, nil)
			}
			b.writeString(str[idx+len(searchStr):])
			return vm.ToValue(b.String())
		}))
	}

	if origReplaceAll, ok := goja.AssertFunction(strProto.Get("replaceAll")); ok {
		defineHardenedProp(strProto, "replaceAll", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origReplaceAll(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			searchVal := call.Argument(0)
			replaceVal := call.Argument(1)
			if !isJSNullish(searchVal) {
				if isRegExpObject(searchVal) {
					flagsVal := searchVal.ToObject(vm).Get("flags")
					if isJSNullish(flagsVal) {
						panic(vm.NewTypeError("String.prototype.replaceAll called with a non-global RegExp argument"))
					}
					if !strings.ContainsRune(jsToStringChecked(vm, flagsVal), 'g') {
						panic(vm.NewTypeError("String.prototype.replaceAll called with a non-global RegExp argument"))
					}
				}
				if replacer, ok := getSymbolMethod(vm, searchVal, goja.SymReplace); ok {
					res, err := replacer(searchVal, call.This, replaceVal)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
			}

			str := jsToStringChecked(vm, call.This)
			searchStr := jsToStringChecked(vm, searchVal)
			fn, isFunc := goja.AssertFunction(replaceVal)
			var replaceStr string
			if !isFunc {
				replaceStr = jsToStringChecked(vm, replaceVal)
			}

			if len(searchStr) == 0 && !isFunc && int64(len(str)) <= 4096 && int64(len(replaceStr)) <= 4096 && int64(len(str)+1)*int64(len(replaceStr))+int64(len(str)) <= maxBytes {
				res, err := origReplaceAll(vm.ToValue(str), vm.ToValue(""), vm.ToValue(replaceStr))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			b := newBoundedStringBuilder(vm, rangeErrorCtor, "String.prototype.replaceAll", maxBytes)
			if len(searchStr) == 0 {
				strUTF16, nonASCII := stringUTF16Stats(str)
				matches := strUTF16 + 1
				if !isFunc && !strings.ContainsRune(replaceStr, '$') {
					repBytes, repUTF16, repNonASCII := jsStringAllocBytes(replaceStr)
					if repBytes > 0 && matches > maxBytes/repBytes {
						throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.replaceAll", maxBytes)
					}
					if (nonASCII || repNonASCII) && repUTF16 > 0 && matches > (maxBytes/2)/repUTF16 {
						throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.replaceAll", maxBytes)
					}
				}
				emitRep := func(bytePos, utf16Pos int) {
					if isFunc {
						repVal, err := fn(goja.Undefined(), vm.ToValue(""), vm.ToValue(utf16Pos), vm.ToValue(str))
						if err != nil {
							rethrowGojaErr(vm, err)
						}
						b.writeString(jsToStringChecked(vm, repVal))
					} else {
						expandReplacementTemplate(b, replaceStr, "", str, bytePos, nil, nil)
					}
				}
				if !nonASCII {
					for i := 0; i <= len(str); i++ {
						if i&1023 == 0 {
							budget.checkDeadline(vm)
						}
						emitRep(i, i)
						if i < len(str) {
							b.writeASCIIByte(str[i])
						}
					}
				} else {
					utf16Pos := 0
					bytePos := 0
					for _, r := range str {
						if utf16Pos&1023 == 0 {
							budget.checkDeadline(vm)
						}
						if r > 0xFFFF {
							r1, r2 := utf16.EncodeRune(r)
							emitRep(bytePos, utf16Pos)
							b.writeString(string(utf16.Decode([]uint16{uint16(r1)})))
							utf16Pos++
							emitRep(bytePos, utf16Pos)
							b.writeString(string(utf16.Decode([]uint16{uint16(r2)})))
							utf16Pos++
						} else {
							emitRep(bytePos, utf16Pos)
							b.writeString(string(r))
							utf16Pos++
						}
						bytePos += utf8.RuneLen(r)
					}
					emitRep(len(str), utf16Pos)
				}
				return vm.ToValue(b.String())
			}

			// Fast pre-check for literal non-empty string replacements without $-substitutions.
			if !isFunc && !strings.ContainsRune(replaceStr, '$') {
				count := int64(strings.Count(str, searchStr))
				if count == 0 {
					return vm.ToValue(str)
				}
				outUTF8 := int64(len(str)) + count*(int64(len(replaceStr))-int64(len(searchStr)))
				if outUTF8 > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.replaceAll", maxBytes)
				}
				strU16, strNonASCII := stringUTF16Stats(str)
				repU16, repNonASCII := stringUTF16Stats(replaceStr)
				if strNonASCII || repNonASCII {
					searchU16, _ := stringUTF16Stats(searchStr)
					outU16 := strU16 + count*(repU16-searchU16)
					if outU16 > maxBytes/2 {
						throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.replaceAll", maxBytes)
					}
				}
			}

			pos := 0
			lastBytePos := 0
			lastUTF16Pos := int64(0)
			iter := 0
			for {
				if iter&1023 == 0 {
					budget.checkDeadline(vm)
				}
				iter++
				rel := strings.Index(str[pos:], searchStr)
				if rel < 0 {
					b.writeString(str[pos:])
					break
				}
				matchByte := pos + rel
				b.writeString(str[pos:matchByte])
				if isFunc {
					if matchByte > lastBytePos {
						deltaU16, _ := stringUTF16Stats(str[lastBytePos:matchByte])
						lastUTF16Pos += deltaU16
						lastBytePos = matchByte
					}
					repVal, err := fn(goja.Undefined(), vm.ToValue(searchStr), vm.ToValue(lastUTF16Pos), vm.ToValue(str))
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					b.writeString(jsToStringChecked(vm, repVal))
				} else {
					expandReplacementTemplate(b, replaceStr, searchStr, str, matchByte, nil, nil)
				}
				pos = matchByte + len(searchStr)
			}
			return vm.ToValue(b.String())
		}))
	}

	if origSplit, ok := goja.AssertFunction(strProto.Get("split")); ok {
		maxElems := maxJSElems(maxBytes)
		defineHardenedProp(strProto, "split", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origSplit(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			sepVal := call.Argument(0)
			limVal := call.Argument(1)
			if splitter, ok := getSymbolMethod(vm, sepVal, goja.SymSplit); ok {
				res, err := splitter(sepVal, call.This, limVal)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			str := jsToStringChecked(vm, call.This)
			lim := uint32(math.MaxUint32)
			if limVal != nil && !goja.IsUndefined(limVal) {
				lim = toJSUint32(limVal)
			}
			if sepVal == nil || goja.IsUndefined(sepVal) {
				if lim == 0 {
					return vm.NewArray()
				}
				return vm.NewArray(str)
			}
			sep := jsToStringChecked(vm, sepVal)
			if lim == 0 {
				return vm.NewArray()
			}
			if len(sep) == 0 {
				// Fast pre-check: for any UTF-8 string, utf16Len >= len(str)/3 (and <= len(str)).
				if int64(lim) > maxElems && int64(len(str))/3 > maxElems {
					throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
				}
				if int64(lim) > maxElems && int64(len(str)) > maxElems {
					// Count UTF-16 units with early exit once maxElems is exceeded.
					var units int64
					for i := 0; i < len(str); {
						if str[i] < utf8.RuneSelf {
							units++
							i++
						} else {
							r, sz := utf8.DecodeRuneInString(str[i:])
							if r > 0xFFFF {
								units += 2
							} else {
								units++
							}
							i += sz
						}
						if units > maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
						}
					}
				}
				if int64(len(str)) <= 16384 && int64(len(str)) <= maxElems {
					res, err := origSplit(vm.ToValue(str), vm.ToValue(""), vm.ToValue(lim))
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				if len(str) == 0 {
					return vm.NewArray()
				}
				// Stream up to min(lim, maxElems) code units lazily without allocating []rune/[]uint16 for the whole string.
				var elems []any
				var count int64
				for bi := 0; bi < len(str) && count < int64(lim); {
					if count&4095 == 0 {
						budget.checkDeadline(vm)
					}
					if str[bi] < utf8.RuneSelf {
						if count >= maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
						}
						elems = append(elems, str[bi:bi+1])
						count++
						bi++
					} else {
						r, sz := utf8.DecodeRuneInString(str[bi:])
						if r > 0xFFFF {
							r1, r2 := utf16.EncodeRune(r)
							if count >= maxElems {
								throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
							}
							elems = append(elems, string(utf16.Decode([]uint16{uint16(r1)})))
							count++
							if count < int64(lim) {
								if count >= maxElems {
									throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
								}
								elems = append(elems, string(utf16.Decode([]uint16{uint16(r2)})))
								count++
							}
						} else {
							if count >= maxElems {
								throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
							}
							elems = append(elems, str[bi:bi+sz])
							count++
						}
						bi += sz
					}
				}
				return vm.NewArray(elems...)
			}
			if len(str) == 0 {
				return vm.NewArray("")
			}
			// Fast path: for a non-empty literal separator, total output bytes <= len(str)
			// and element count <= min(lim, len(str)/len(sep)+1). Delegate directly to
			// native origSplit when provably within both caps to avoid boxing into []any.
			if int64(len(str)) <= maxBytes && (int64(lim) <= maxElems || int64(len(str))/int64(len(sep))+1 <= maxElems) {
				budget.checkDeadline(vm)
				res, err := origSplit(vm.ToValue(str), vm.ToValue(sep), vm.ToValue(lim))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			var elems []any
			var totalBytes int64
			pos := 0
			iter := 0
			for {
				if iter&4095 == 0 {
					budget.checkDeadline(vm)
				}
				iter++
				rel := strings.Index(str[pos:], sep)
				var part string
				done := false
				if rel < 0 {
					part = str[pos:]
					done = true
				} else {
					part = str[pos : pos+rel]
					pos += rel + len(sep)
				}
				if int64(len(elems)) >= maxElems {
					throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
				}
				totalBytes += int64(len(part))
				if totalBytes > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, "String.prototype.split", maxBytes)
				}
				elems = append(elems, part)
				if uint32(len(elems)) >= lim || done {
					break
				}
			}
			return vm.NewArray(elems...)
		}))
	}

	if origNormalize, ok := goja.AssertFunction(strProto.Get("normalize")); ok {
		defineHardenedProp(strProto, "normalize", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origNormalize(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			s := jsToStringChecked(vm, call.This)
			form := "NFC"
			if formArg := call.Argument(0); formArg != nil && !goja.IsUndefined(formArg) {
				form = jsToStringChecked(vm, formArg)
			}
			var f norm.Form
			switch form {
			case "NFC":
				f = norm.NFC
			case "NFD":
				f = norm.NFD
			case "NFKC":
				f = norm.NFKC
			case "NFKD":
				f = norm.NFKD
			default:
				res, err := origNormalize(vm.ToValue(""), vm.ToValue(form))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			if isASCIIString(s) {
				return vm.ToValue(s)
			}
			// Worst-case Unicode normalization expansion is 18 UTF-16 code units
			// (36 UTF-16 bytes) per input code unit (e.g. U+FDFA in NFKD/NFKC).
			if int64(len(s)) <= maxBytes/36 && int64(len(s)) <= 16384 {
				recv := vm.ToValue(s)
				if _, isObj := call.This.(*goja.Object); !isObj {
					if _, isStr := call.This.Export().(string); isStr {
						recv = call.This
					}
				}
				res, err := origNormalize(recv, vm.ToValue(form))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			out := runBoundedTransform(vm, rangeErrorCtor, "String.prototype.normalize", maxBytes, budget, f, s, nil, false)
			return vm.ToValue(out)
		}))
	}

	wrapCaseMethod := func(methodName, fullName string, toUpper bool) {
		origFn, ok := goja.AssertFunction(strProto.Get(methodName))
		if !ok {
			return
		}
		defineHardenedProp(strProto, methodName, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origFn(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			s := jsToStringChecked(vm, call.This)
			if len(s) == 0 {
				return vm.ToValue("")
			}
			if isASCIIString(s) {
				if int64(len(s)) > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, fullName, maxBytes)
				}
				budget.checkDeadline(vm)
				res, err := origFn(vm.ToValue(s))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			// Worst-case Unicode SpecialCasing expansion is 3x UTF-16 code units
			// (6 UTF-16 bytes per input code unit, e.g. U+0390 -> 3 runes).
			if int64(len(s)) <= maxBytes/6 && int64(len(s)) <= 16384 {
				recv := vm.ToValue(s)
				if _, isObj := call.This.(*goja.Object); !isObj {
					if _, isStr := call.This.Export().(string); isStr {
						recv = call.This
					}
				}
				res, err := origFn(recv)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			var tr transform.Transformer
			var postChunk func([]byte)
			if toUpper {
				tr = cases.Upper(language.Und)
			} else {
				tr = cases.Lower(language.Und)
				fixup := newGojaLowerFixup()
				postChunk = fixup.apply
			}
			out := runBoundedTransform(vm, rangeErrorCtor, fullName, maxBytes, budget, tr, s, postChunk, !toUpper)
			return vm.ToValue(out)
		}))
	}

	wrapCaseMethod("toUpperCase", "String.prototype.toUpperCase", true)
	wrapCaseMethod("toLowerCase", "String.prototype.toLowerCase", false)
	wrapCaseMethod("toLocaleUpperCase", "String.prototype.toLocaleUpperCase", true)
	wrapCaseMethod("toLocaleLowerCase", "String.prototype.toLocaleLowerCase", false)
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
		if sepNonASCII && l > 1 && sepUTF16 > 0 && l-1 > (maxBytes/2)/sepUTF16 {
			throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
		}

		b := newBoundedStringBuilder(vm, rangeErrorCtor, "Array.prototype.join", maxBytes)
		for i := int64(0); i < l; i++ {
			if i&4095 == 0 {
				budget.checkDeadline(vm)
			}
			if i > 0 && sepUTF8 > 0 {
				b.writeString(sep)
			}
			el := o.Get(intKey(i))
			if el == nil || goja.IsUndefined(el) || goja.IsNull(el) {
				continue
			}
			b.writeString(jsToStringChecked(vm, el))
		}

		return vm.ToValue(b.String())
	}))
}

func invokeToLocaleString(vm *goja.Runtime, el goja.Value, args []goja.Value) string {
	elObj := el.ToObject(vm)
	fn, ok := goja.AssertFunction(elObj.Get("toLocaleString"))
	if !ok {
		panic(vm.NewTypeError("Property 'toLocaleString' of object %s is not a function", safeJSValueDesc(el)))
	}
	res, err := fn(el, args...)
	if err != nil {
		rethrowGojaErr(vm, err)
	}
	if res == nil {
		res = goja.Undefined()
	}
	return jsToStringChecked(vm, res)
}

func captureToLocaleStringIntrinsics(vm *goja.Runtime, budget *vmRegExpBudget) {
	if vm == nil || budget == nil {
		return
	}
	if budget.numProto == nil {
		if numCtor := vm.Get("Number"); numCtor != nil && !goja.IsUndefined(numCtor) {
			if p := numCtor.ToObject(vm).Get("prototype"); p != nil && !goja.IsUndefined(p) {
				budget.numProto = p.ToObject(vm)
				budget.origNumToLocale = budget.numProto.Get("toLocaleString")
			}
		}
	}
	if budget.bigIntProto == nil {
		if bigIntCtor := vm.Get("BigInt"); bigIntCtor != nil && !goja.IsUndefined(bigIntCtor) {
			if p := bigIntCtor.ToObject(vm).Get("prototype"); p != nil && !goja.IsUndefined(p) {
				budget.bigIntProto = p.ToObject(vm)
				budget.origBigIntToLocale = budget.bigIntProto.Get("toLocaleString")
			}
		}
	}
}

func wrapArrayProtoToLocaleString(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	arrCtor := vm.Get("Array")
	if arrCtor == nil || goja.IsUndefined(arrCtor) {
		return
	}
	arrProtoVal := arrCtor.ToObject(vm).Get("prototype")
	if arrProtoVal == nil || goja.IsUndefined(arrProtoVal) {
		return
	}
	arrProto := arrProtoVal.ToObject(vm)

	origToLocaleString, ok := goja.AssertFunction(arrProto.Get("toLocaleString"))
	if !ok {
		return
	}
	activeToLocaleString := make(map[*goja.Object]struct{})
	defineHardenedProp(arrProto, "toLocaleString", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if isJSNullish(call.This) {
			res, err := origToLocaleString(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}

		o := call.This.ToObject(vm)
		if _, seen := activeToLocaleString[o]; seen {
			return vm.ToValue("")
		}
		activeToLocaleString[o] = struct{}{}
		defer delete(activeToLocaleString, o)

		l := toJSLength(o.Get("length"))
		if l == 0 {
			return vm.ToValue("")
		}
		if l > maxBytes {
			throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.toLocaleString", maxBytes)
		}

		b := newBoundedStringBuilder(vm, rangeErrorCtor, "Array.prototype.toLocaleString", maxBytes)
		for i := int64(0); i < l; i++ {
			if i&4095 == 0 {
				budget.checkDeadline(vm)
			}
			if i > 0 {
				b.writeASCIIByte(',')
			}
			el := o.Get(intKey(i))
			if el == nil || goja.IsUndefined(el) || goja.IsNull(el) {
				continue
			}
			b.writeString(invokeToLocaleString(vm, el, call.Arguments))
		}

		return vm.ToValue(b.String())
	}))
}

func isArrayValue(isArrayFn goja.Callable, v goja.Value) bool {
	if isArrayFn == nil || v == nil {
		return false
	}
	res, err := isArrayFn(goja.Undefined(), v)
	if err != nil {
		return false
	}
	return res.ToBoolean()
}

func hasJSProperty(vm *goja.Runtime, reflectHas goja.Callable, obj *goja.Object, key string) bool {
	if reflectHas != nil {
		res, err := reflectHas(goja.Undefined(), obj, vm.ToValue(key))
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return res.ToBoolean()
	}
	return obj.Get(key) != nil
}

func arraySpeciesCreateWithLen(vm *goja.Runtime, origArrayCtor goja.Value, isArrayFn goja.Callable, origObj *goja.Object, length int64) (*goja.Object, bool) {
	if !isArrayValue(isArrayFn, origObj) {
		return vm.NewArray(), true
	}
	ctor := origObj.Get("constructor")
	if ctor == nil || goja.IsUndefined(ctor) || ctor == origArrayCtor {
		return vm.NewArray(), true
	}
	if ctorObj, ok := ctor.(*goja.Object); ok {
		species := ctorObj.GetSymbol(goja.SymSpecies)
		if species == nil || goja.IsUndefined(species) || goja.IsNull(species) || species == origArrayCtor {
			return vm.NewArray(), true
		}
		res, err := vm.New(species, vm.ToValue(length))
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return res, false
	}
	if !goja.IsUndefined(ctor) {
		panic(vm.NewTypeError("constructor is not an object"))
	}
	return vm.NewArray(), true
}

func arraySpeciesCreate(vm *goja.Runtime, origArrayCtor goja.Value, isArrayFn goja.Callable, origObj *goja.Object) *goja.Object {
	res, _ := arraySpeciesCreateWithLen(vm, origArrayCtor, isArrayFn, origObj, 0)
	return res
}

const strCompareChunkBytes = 64 * 1024

func isLongJSString(v goja.Value) bool {
	if s, ok := asJSString(v); ok {
		return len(s) > 256
	}
	return false
}

func compareUTF16WithDeadline(vm *goja.Runtime, budget *vmRegExpBudget, a, b string) int {
	minLen := min(len(a), len(b))
	off := 0
	for off+strCompareChunkBytes <= minLen {
		budget.checkDeadline(vm)
		if a[off:off+strCompareChunkBytes] != b[off:off+strCompareChunkBytes] {
			break
		}
		off += strCompareChunkBytes
	}
	if off > 0 && off < minLen {
		// Rewind at most 3 bytes so a[off:] and b[off:] both start on a UTF-8 rune boundary.
		for off > 0 && !utf8.RuneStart(a[off]) {
			off--
		}
	}
	for off < minLen && a[off] < utf8.RuneSelf && a[off] == b[off] {
		off++
	}
	return compareUTF16(a[off:], b[off:])
}

func strictEqualsWithDeadline(vm *goja.Runtime, budget *vmRegExpBudget, a, b goja.Value, useSameValueZero bool) bool {
	if sa, okA := asJSString(a); okA {
		sb, okB := asJSString(b)
		if !okB {
			return false
		}
		if len(sa) != len(sb) {
			return false
		}
		if len(sa) <= strCompareChunkBytes {
			return sa == sb
		}
		for off := 0; off < len(sa); off += strCompareChunkBytes {
			budget.checkDeadline(vm)
			end := min(off+strCompareChunkBytes, len(sa))
			if sa[off:end] != sb[off:end] {
				return false
			}
		}
		return true
	}
	if useSameValueZero {
		return sameValueZero(a, b)
	}
	return a.StrictEquals(b)
}

func compareUTF16(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		ra, sa := utf8.DecodeRuneInString(a)
		rb, sb := utf8.DecodeRuneInString(b)
		if ra != rb {
			var ua1, ua2, ub1, ub2 rune
			if ra > 0xFFFF {
				ua1, ua2 = utf16.EncodeRune(ra)
			} else {
				ua1 = ra
			}
			if rb > 0xFFFF {
				ub1, ub2 = utf16.EncodeRune(rb)
			} else {
				ub1 = rb
			}
			if ua1 != ub1 {
				if ua1 < ub1 {
					return -1
				}
				return 1
			}
			if ua2 < ub2 {
				return -1
			}
			return 1
		}
		a = a[sa:]
		b = b[sb:]
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

func wrapArrayFrom(vm *goja.Runtime, rangeErrorCtor goja.Value, getTAMeta func() *typedArrayRuntimeMeta, maxBytes int64, budget *vmRegExpBudget) {
	arrCtor := vm.Get("Array")
	if arrCtor == nil || goja.IsUndefined(arrCtor) {
		return
	}
	arrCtorObj := arrCtor.ToObject(vm)
	origFrom, ok := goja.AssertFunction(arrCtorObj.Get("from"))
	if !ok {
		return
	}
	isArrayFn, _ := goja.AssertFunction(arrCtorObj.Get("isArray"))
	var origArrayIterObj *goja.Object
	if budget != nil && budget.origArrayIterObj != nil {
		origArrayIterObj = budget.origArrayIterObj
	} else if arrProtoVal := arrCtorObj.Get("prototype"); arrProtoVal != nil && !goja.IsUndefined(arrProtoVal) {
		if iterVal := arrProtoVal.ToObject(vm).GetSymbol(goja.SymIterator); iterVal != nil {
			origArrayIterObj, _ = iterVal.(*goja.Object)
		}
	}
	maxElems := maxJSElems(maxBytes)

	defineHardenedProp(arrCtorObj, "from", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
			res, err := origFrom(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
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

		var customCtor goja.Value
		if !isJSNullish(call.This) && call.This != arrCtor {
			if _, isCtor := goja.AssertConstructor(call.This); isCtor {
				customCtor = call.This
			}
		}

		srcObj := call.Arguments[0].ToObject(vm)
		if iterFn, iterObj := getJSIteratorMethod(vm, srcObj); iterFn != nil {
			if mapFc == nil && customCtor == nil {
				if length, ok := isBoundedPlainArrayIterable(srcObj, iterObj, origArrayIterObj, maxElems); ok {
					budget.checkDeadline(vm)
					plainElems := make([]any, 0, length)
					var k int64
					for k = 0; k < length; k++ {
						val := srcObj.Get(intKey(k))
						if val == nil {
							val = goja.Undefined()
						}
						plainElems = append(plainElems, val)
					}
					for k < toJSLength(srcObj.Get("length")) {
						if k&4095 == 0 {
							budget.checkDeadline(vm)
						}
						if k >= maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, "Array.from", maxBytes)
						}
						val := srcObj.Get(intKey(k))
						if val == nil {
							val = goja.Undefined()
						}
						plainElems = append(plainElems, val)
						k++
					}
					return vm.NewArray(plainElems...)
				}
			}
			// Fast-reject unmodified intrinsic Array (when unmapped) and TypedArray sources.
			if mapFc == nil && origArrayIterObj != nil && iterObj == origArrayIterObj && isArrayValue(isArrayFn, srcObj) {
				if toJSLength(srcObj.Get("length")) > maxElems {
					throwAllocRangeError(vm, rangeErrorCtor, "Array.from", maxBytes)
				}
			}
			if taMeta := getTAMeta(); taMeta != nil && iterObj != nil && iterObj == taMeta.origIterObj {
				if taLen, isTA := taMeta.nativeTypedArrayLength(srcObj); isTA && taLen > maxElems {
					throwAllocRangeError(vm, rangeErrorCtor, "Array.from", maxBytes)
				}
			}

			var resObj *goja.Object
			var plainElems []any
			if customCtor != nil {
				obj, err := vm.New(customCtor)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				resObj = obj
			}

			iterVal, err := iterFn(srcObj)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			jsIterObj, ok := iterVal.(*goja.Object)
			if !ok {
				panic(vm.NewTypeError("Result of the Symbol.iterator method is not an object"))
			}
			nextFn, ok := goja.AssertFunction(jsIterObj.Get("next"))
			if !ok {
				panic(vm.NewTypeError("iterator.next is not a function"))
			}

			var k int64
			for ; ; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				stepVal, err := nextFn(jsIterObj)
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
				if k >= maxElems {
					closeJSIterator(vm, jsIterObj)
					throwAllocRangeError(vm, rangeErrorCtor, "Array.from", maxBytes)
				}
				val := stepObj.Get("value")
				if val == nil {
					val = goja.Undefined()
				}
				if mapFc != nil {
					mapped, err := mapFc(thisArg, val, vm.ToValue(k))
					if err != nil {
						closeJSIterator(vm, jsIterObj)
						rethrowGojaErr(vm, err)
					}
					val = mapped
				}
				if resObj == nil {
					plainElems = append(plainElems, val)
				} else {
					if err := resObj.DefineDataProperty(intKey(k), val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
						closeJSIterator(vm, jsIterObj)
						rethrowGojaErr(vm, err)
					}
				}
			}

			if resObj == nil {
				return vm.NewArray(plainElems...)
			}
			if err := resObj.Set("length", k); err != nil {
				rethrowGojaErr(vm, err)
			}
			return resObj
		}

		// Array-like path.
		length := toJSLength(srcObj.Get("length"))
		if length > maxElems {
			throwAllocRangeError(vm, rangeErrorCtor, "Array.from", maxBytes)
		}

		var resObj *goja.Object
		var plainElems []any
		if customCtor != nil {
			obj, err := vm.New(customCtor, vm.ToValue(length))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			resObj = obj
		} else {
			initCap := length
			if initCap > 4096 {
				initCap = 4096
			}
			plainElems = make([]any, 0, initCap)
		}

		for k := int64(0); k < length; k++ {
			if k&4095 == 0 {
				budget.checkDeadline(vm)
			}
			val := srcObj.Get(intKey(k))
			if val == nil {
				val = goja.Undefined()
			}
			if mapFc != nil {
				mapped, err := mapFc(thisArg, val, vm.ToValue(k))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				val = mapped
			}
			if resObj == nil {
				plainElems = append(plainElems, val)
			} else {
				if err := resObj.DefineDataProperty(intKey(k), val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
		}

		if resObj == nil {
			return vm.NewArray(plainElems...)
		}
		if err := resObj.Set("length", length); err != nil {
			rethrowGojaErr(vm, err)
		}
		return resObj
	}))
}

func clampRelativeIndex(idx int64, inf int, length int64) int64 {
	if inf < 0 {
		return 0
	}
	if inf > 0 {
		return length
	}
	if idx < 0 {
		res := length + idx
		if res < 0 {
			return 0
		}
		return res
	}
	if idx > length {
		return length
	}
	return idx
}

func wrapArrayProtoAllocBuiltins(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	arrCtor := vm.Get("Array")
	if arrCtor == nil || goja.IsUndefined(arrCtor) {
		return
	}
	arrCtorObj := arrCtor.ToObject(vm)
	isArrayFn, _ := goja.AssertFunction(arrCtorObj.Get("isArray"))
	// Defer Reflect.has lookup so baseline VM init does not eagerly materialize
	// Reflect. ensureHardening pre-populates budget.reflectHas whenever a script
	// references Reflect or dynamic global access, so tampering cannot occur.
	var localReflectHas goja.Callable
	var localReflectHasDone bool
	getReflectHas := func() goja.Callable {
		if budget != nil {
			return budget.ensureReflectHas(vm)
		}
		if !localReflectHasDone {
			localReflectHasDone = true
			if reflectObj := vm.Get("Reflect"); reflectObj != nil && !goja.IsUndefined(reflectObj) {
				localReflectHas, _ = goja.AssertFunction(reflectObj.ToObject(vm).Get("has"))
			}
		}
		return localReflectHas
	}
	arrProtoVal := arrCtorObj.Get("prototype")
	if arrProtoVal == nil || goja.IsUndefined(arrProtoVal) {
		return
	}
	arrProto := arrProtoVal.ToObject(vm)
	maxElems := maxJSElems(maxBytes)
	fastPathMaxLen := min(maxElems, nativeArrayFastPathMaxLen)
	jsZeroVal := vm.ToValue(0)
	callNative := func(fn goja.Callable, call goja.FunctionCall) goja.Value {
		budget.checkDeadline(vm)
		res, err := fn(call.This, call.Arguments...)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return res
	}
	// canDelegateNativeArray matches Goja's *arrayObject and *dynamicArray
	// (including typedDynamicArray[T]) and excludes Proxy (ClassName "Object" or
	// "Function") and plain array-like objects whose length getter could mutate.
	canDelegateNativeArray := func(o *goja.Object, l int64) bool {
		return o.ClassName() == "Array" && l <= fastPathMaxLen
	}

	if origFill, ok := goja.AssertFunction(arrProto.Get("fill")); ok {
		defineHardenedProp(arrProto, "fill", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origFill(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origFill, call)
			}

			var k int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[1])
				k = clampRelativeIndex(relStart, inf, l)
			}
			final := l
			if len(call.Arguments) > 2 && call.Arguments[2] != nil && !goja.IsUndefined(call.Arguments[2]) {
				relEnd, inf := toJSIntegerOrInfinity(call.Arguments[2])
				final = clampRelativeIndex(relEnd, inf, l)
			}
			if k >= final {
				return o
			}
			if final-k > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.fill", maxBytes)
			}

			val := call.Argument(0)
			for cur := k; cur < final; cur++ {
				if (cur-k)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if err := o.Set(intKey(cur), val); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return o
		}))
	}

	if origConcat, ok := goja.AssertFunction(arrProto.Get("concat")); ok {
		isConcatSpreadable := func(v goja.Value) (*goja.Object, bool) {
			obj, ok := v.(*goja.Object)
			if !ok {
				return nil, false
			}
			sp := obj.GetSymbol(goja.SymIsConcatSpreadable)
			if sp != nil && !goja.IsUndefined(sp) {
				return obj, sp.ToBoolean()
			}
			return obj, isArrayValue(isArrayFn, obj)
		}

		defineHardenedProp(arrProto, "concat", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origConcat(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			res, usePlainSlice := arraySpeciesCreateWithLen(vm, arrCtor, isArrayFn, o, 0)
			reflectHas := getReflectHas()
			var plainElems []any
			var n int64
			flushPlain := func() {
				if !usePlainSlice {
					return
				}
				for idx, ev := range plainElems {
					if err := res.DefineDataProperty(intKey(int64(idx)), ev.(goja.Value), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
				plainElems = nil
				usePlainSlice = false
			}
			appendItem := func(v goja.Value) {
				obj, spread := isConcatSpreadable(v)
				if !spread {
					if 1 > maxElems-n {
						throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.concat", maxBytes)
					}
					if usePlainSlice {
						plainElems = append(plainElems, v)
					} else if err := res.DefineDataProperty(intKey(n), v, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
						rethrowGojaErr(vm, err)
					}
					n++
					return
				}
				l := toJSLength(obj.Get("length"))
				if l > maxElems-n {
					throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.concat", maxBytes)
				}
				objIsPlainArr := obj.ClassName() == "Array"
				for k := int64(0); k < l; k++ {
					if k&4095 == 0 {
						budget.checkDeadline(vm)
					}
					p := intKey(k)
					if objIsPlainArr {
						sub := obj.Get(p)
						if sub == nil {
							flushPlain()
						} else if usePlainSlice {
							plainElems = append(plainElems, sub)
						} else if err := res.DefineDataProperty(intKey(n), sub, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else if hasJSProperty(vm, reflectHas, obj, p) {
						sub := obj.Get(p)
						if usePlainSlice {
							plainElems = append(plainElems, sub)
						} else if err := res.DefineDataProperty(intKey(n), sub, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else {
						flushPlain()
					}
					n++
				}
			}
			appendItem(o)
			for i, arg := range call.Arguments {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				appendItem(arg)
			}
			if usePlainSlice {
				return vm.NewArray(plainElems...)
			}
			if err := res.Set("length", n); err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	if origFlat, ok := goja.AssertFunction(arrProto.Get("flat")); ok {
		defineHardenedProp(arrProto, "flat", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origFlat(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			sourceLen := toJSLength(o.Get("length"))

			depthNum := int64(1)
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				d, inf := toJSIntegerOrInfinity(call.Arguments[0])
				if inf > 0 {
					depthNum = math.MaxInt64
				} else if inf < 0 || d < 0 {
					depthNum = 0
				} else {
					depthNum = d
				}
			}

			// Fast-path plain Array species into a Go []any slice to avoid per-element
			// JS property definition overhead on valid medium arrays.
			resObj := arraySpeciesCreate(vm, arrCtor, isArrayFn, o)
			reflectHas := getReflectHas()
			usePlainSlice := resObj.ClassName() == "Array" && resObj.Get("constructor") == arrCtor
			var plainElems []any
			var targetIndex int64
			var ticks int64

			var flatten func(source *goja.Object, sLen, depth int64, recDepth int)
			flatten = func(source *goja.Object, sLen, depth int64, recDepth int) {
				if recDepth > maxFlatRecursionDepth {
					throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.flat", maxBytes)
				}
				srcIsPlainArr := source.ClassName() == "Array"
				for i := int64(0); i < sLen; i++ {
					if ticks&4095 == 0 {
						budget.checkDeadline(vm)
					}
					ticks++
					p := intKey(i)
					var el goja.Value
					if srcIsPlainArr {
						el = source.Get(p)
						if el == nil {
							continue
						}
					} else {
						if !hasJSProperty(vm, reflectHas, source, p) {
							continue
						}
						el = source.Get(p)
					}
					if depth > 0 && isArrayValue(isArrayFn, el) {
						subObj := el.ToObject(vm)
						subLen := toJSLength(subObj.Get("length"))
						flatten(subObj, subLen, depth-1, recDepth+1)
					} else {
						if targetIndex >= maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.flat", maxBytes)
						}
						if usePlainSlice {
							plainElems = append(plainElems, el)
						} else {
							if err := resObj.DefineDataProperty(intKey(targetIndex), el, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
								rethrowGojaErr(vm, err)
							}
						}
						targetIndex++
					}
				}
			}

			flatten(o, sourceLen, depthNum, 0)
			if usePlainSlice {
				return vm.NewArray(plainElems...)
			}
			return resObj
		}))
	}

	if origSlice, ok := goja.AssertFunction(arrProto.Get("slice")); ok {
		defineHardenedProp(arrProto, "slice", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origSlice(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origSlice, call)
			}
			reflectHas := getReflectHas()

			var k int64
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[0])
				k = clampRelativeIndex(relStart, inf, l)
			}
			final := l
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				relEnd, inf := toJSIntegerOrInfinity(call.Arguments[1])
				final = clampRelativeIndex(relEnd, inf, l)
			}
			count := final - k
			if count < 0 {
				count = 0
			}
			if count > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.slice", maxBytes)
			}

			resObj, _ := arraySpeciesCreateWithLen(vm, arrCtor, isArrayFn, o, count)
			var n int64
			for cur := k; cur < final; cur++ {
				if n&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(cur)
				if hasJSProperty(vm, reflectHas, o, pk) {
					val := o.Get(pk)
					if err := resObj.DefineDataProperty(intKey(n), val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
				n++
			}
			if err := resObj.Set("length", n); err != nil {
				rethrowGojaErr(vm, err)
			}
			return resObj
		}))
	}

	if origSplice, ok := goja.AssertFunction(arrProto.Get("splice")); ok {
		defineHardenedProp(arrProto, "splice", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origSplice(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			var fastInsertCount int64
			if len(call.Arguments) > 2 {
				fastInsertCount = int64(len(call.Arguments) - 2)
			}
			if canDelegateNativeArray(o, l) && fastInsertCount <= fastPathMaxLen-l {
				return callNative(origSplice, call)
			}
			reflectHas := getReflectHas()

			var actualStart int64
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[0])
				actualStart = clampRelativeIndex(relStart, inf, l)
			}

			var insertCount, actualDeleteCount int64
			switch len(call.Arguments) {
			case 0:
				insertCount = 0
				actualDeleteCount = 0
			case 1:
				insertCount = 0
				actualDeleteCount = l - actualStart
			default:
				insertCount = int64(len(call.Arguments) - 2)
				dc, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf < 0 || dc <= 0 {
					actualDeleteCount = 0
				} else if inf > 0 || dc > l-actualStart {
					actualDeleteCount = l - actualStart
				} else {
					actualDeleteCount = dc
				}
			}

			newLen := l - actualDeleteCount + insertCount
			shiftCount := l - actualStart - actualDeleteCount
			if actualDeleteCount > maxElems || insertCount > maxElems || newLen > maxElems || (insertCount != actualDeleteCount && shiftCount > maxElems) {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.splice", maxBytes)
			}

			resObj, _ := arraySpeciesCreateWithLen(vm, arrCtor, isArrayFn, o, actualDeleteCount)
			for k := int64(0); k < actualDeleteCount; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				from := intKey(actualStart + k)
				if hasJSProperty(vm, reflectHas, o, from) {
					val := o.Get(from)
					if err := resObj.DefineDataProperty(intKey(k), val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
			if err := resObj.Set("length", actualDeleteCount); err != nil {
				rethrowGojaErr(vm, err)
			}

			if insertCount < actualDeleteCount {
				for k := actualStart; k < l-actualDeleteCount; k++ {
					if (k-actualStart)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					from := intKey(k + actualDeleteCount)
					to := intKey(k + insertCount)
					if hasJSProperty(vm, reflectHas, o, from) {
						if err := o.Set(to, o.Get(from)); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else {
						if err := o.Delete(to); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
				}
				for k := l; k > newLen; k-- {
					if (l-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					if err := o.Delete(intKey(k - 1)); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			} else if insertCount > actualDeleteCount {
				for k := l - actualDeleteCount; k > actualStart; k-- {
					if (l-actualDeleteCount-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					from := intKey(k + actualDeleteCount - 1)
					to := intKey(k + insertCount - 1)
					if hasJSProperty(vm, reflectHas, o, from) {
						if err := o.Set(to, o.Get(from)); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else {
						if err := o.Delete(to); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
				}
			}

			for i := int64(0); i < insertCount; i++ {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if err := o.Set(intKey(actualStart+i), call.Arguments[2+i]); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			if err := o.Set("length", newLen); err != nil {
				rethrowGojaErr(vm, err)
			}
			return resObj
		}))
	}

	if origMap, ok := goja.AssertFunction(arrProto.Get("map")); ok {
		defineHardenedProp(arrProto, "map", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origMap(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origMap, call)
			}
			reflectHas := getReflectHas()
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.map", maxBytes)
			}

			resObj, isDefaultArray := arraySpeciesCreateWithLen(vm, arrCtor, isArrayFn, o, l)
			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				mapped, err := cb(thisArg, kVal, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if err := resObj.DefineDataProperty(pk, mapped, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			if isDefaultArray {
				if err := resObj.Set("length", l); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return resObj
		}))
	}

	if origFlatMap, ok := goja.AssertFunction(arrProto.Get("flatMap")); ok {
		defineHardenedProp(arrProto, "flatMap", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origFlatMap(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			reflectHas := getReflectHas()
			o := call.This.ToObject(vm)
			sourceLen := toJSLength(o.Get("length"))
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if sourceLen > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.flatMap", maxBytes)
			}

			resObj, isDefaultArray := arraySpeciesCreateWithLen(vm, arrCtor, isArrayFn, o, 0)
			oIsPlainArr := o.ClassName() == "Array"
			var plainElems []any
			var targetIndex int64
			var ticks int64

			for k := int64(0); k < sourceLen; k++ {
				if ticks&4095 == 0 {
					budget.checkDeadline(vm)
				}
				ticks++
				pk := intKey(k)
				var el goja.Value
				if oIsPlainArr {
					el = o.Get(pk)
					if el == nil {
						continue
					}
				} else {
					if !hasJSProperty(vm, reflectHas, o, pk) {
						continue
					}
					el = o.Get(pk)
				}
				mapped, err := cb(thisArg, el, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if isArrayValue(isArrayFn, mapped) {
					subObj := mapped.ToObject(vm)
					subIsPlainArr := subObj.ClassName() == "Array"
					subLen := toJSLength(subObj.Get("length"))
					if subLen > maxElems {
						throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.flatMap", maxBytes)
					}
					for j := int64(0); j < subLen; j++ {
						if ticks&4095 == 0 {
							budget.checkDeadline(vm)
						}
						ticks++
						pj := intKey(j)
						var subEl goja.Value
						if subIsPlainArr {
							subEl = subObj.Get(pj)
							if subEl == nil {
								continue
							}
						} else {
							if !hasJSProperty(vm, reflectHas, subObj, pj) {
								continue
							}
							subEl = subObj.Get(pj)
						}
						if targetIndex >= maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.flatMap", maxBytes)
						}
						if isDefaultArray {
							plainElems = append(plainElems, subEl)
						} else {
							if err := resObj.DefineDataProperty(intKey(targetIndex), subEl, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
								rethrowGojaErr(vm, err)
							}
						}
						targetIndex++
					}
				} else {
					if targetIndex >= maxElems {
						throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.flatMap", maxBytes)
					}
					if isDefaultArray {
						plainElems = append(plainElems, mapped)
					} else {
						if err := resObj.DefineDataProperty(intKey(targetIndex), mapped, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
					targetIndex++
				}
			}

			if isDefaultArray {
				return vm.NewArray(plainElems...)
			}
			return resObj
		}))
	}

	if origFilter, ok := goja.AssertFunction(arrProto.Get("filter")); ok {
		defineHardenedProp(arrProto, "filter", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origFilter(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origFilter, call)
			}
			reflectHas := getReflectHas()
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.filter", maxBytes)
			}

			resObj, isDefaultArray := arraySpeciesCreateWithLen(vm, arrCtor, isArrayFn, o, 0)
			var plainElems []any
			var to int64

			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				selected, err := cb(thisArg, kVal, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if selected != nil && selected.ToBoolean() {
					if isDefaultArray {
						plainElems = append(plainElems, kVal)
					} else {
						if err := resObj.DefineDataProperty(intKey(to), kVal, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
					to++
				}
			}

			if isDefaultArray {
				return vm.NewArray(plainElems...)
			}
			return resObj
		}))
	}

	if origCopyWithin, ok := goja.AssertFunction(arrProto.Get("copyWithin")); ok {
		defineHardenedProp(arrProto, "copyWithin", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origCopyWithin(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origCopyWithin, call)
			}
			reflectHas := getReflectHas()

			var to int64
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				relTarget, inf := toJSIntegerOrInfinity(call.Arguments[0])
				to = clampRelativeIndex(relTarget, inf, l)
			}
			var from int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[1])
				from = clampRelativeIndex(relStart, inf, l)
			}
			final := l
			if len(call.Arguments) > 2 && call.Arguments[2] != nil && !goja.IsUndefined(call.Arguments[2]) {
				relEnd, inf := toJSIntegerOrInfinity(call.Arguments[2])
				final = clampRelativeIndex(relEnd, inf, l)
			}

			count := final - from
			if l-to < count {
				count = l - to
			}
			if count > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.copyWithin", maxBytes)
			}
			if count <= 0 {
				return o
			}

			direction := int64(1)
			if from < to && to < from+count {
				direction = -1
				from += count - 1
				to += count - 1
			}
			for copied := int64(0); copied < count; copied++ {
				if copied&4095 == 0 {
					budget.checkDeadline(vm)
				}
				fromKey := intKey(from)
				toKey := intKey(to)
				if hasJSProperty(vm, reflectHas, o, fromKey) {
					if err := o.Set(toKey, o.Get(fromKey)); err != nil {
						rethrowGojaErr(vm, err)
					}
				} else {
					if err := o.Delete(toKey); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
				from += direction
				to += direction
			}
			return o
		}))
	}

	if origReverse, ok := goja.AssertFunction(arrProto.Get("reverse")); ok {
		defineHardenedProp(arrProto, "reverse", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origReverse(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origReverse, call)
			}
			reflectHas := getReflectHas()
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.reverse", maxBytes)
			}

			middle := l / 2
			for lower := int64(0); lower < middle; lower++ {
				if lower&4095 == 0 {
					budget.checkDeadline(vm)
				}
				upper := l - lower - 1
				lowerP := intKey(lower)
				upperP := intKey(upper)

				lowerExists := hasJSProperty(vm, reflectHas, o, lowerP)
				var lowerVal goja.Value
				if lowerExists {
					lowerVal = o.Get(lowerP)
				}
				upperExists := hasJSProperty(vm, reflectHas, o, upperP)
				var upperVal goja.Value
				if upperExists {
					upperVal = o.Get(upperP)
				}

				switch {
				case lowerExists && upperExists:
					if err := o.Set(lowerP, upperVal); err != nil {
						rethrowGojaErr(vm, err)
					}
					if err := o.Set(upperP, lowerVal); err != nil {
						rethrowGojaErr(vm, err)
					}
				case !lowerExists && upperExists:
					if err := o.Set(lowerP, upperVal); err != nil {
						rethrowGojaErr(vm, err)
					}
					if err := o.Delete(upperP); err != nil {
						rethrowGojaErr(vm, err)
					}
				case lowerExists && !upperExists:
					if err := o.Delete(lowerP); err != nil {
						rethrowGojaErr(vm, err)
					}
					if err := o.Set(upperP, lowerVal); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
			return o
		}))
	}

	if origSort, ok := goja.AssertFunction(arrProto.Get("sort")); ok {
		defineHardenedProp(arrProto, "sort", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origSort(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			reflectHas := getReflectHas()
			var cmpFn goja.Callable
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				fn, ok := goja.AssertFunction(call.Arguments[0])
				if !ok {
					panic(vm.NewTypeError("The comparison function must be either a function or undefined"))
				}
				cmpFn = fn
			}

			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.sort", maxBytes)
			}
			if l <= 1 {
				return o
			}

			var items []goja.Value
			var undefCount int64
			for k := int64(0); k < l; k++ {
				if k&255 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				val := o.Get(pk)
				if val == nil || goja.IsUndefined(val) {
					undefCount++
					continue
				}
				items = append(items, val)
			}

			if len(items) > 1 {
				sort.SliceStable(items, func(i, j int) bool {
					budget.checkDeadline(vm)
					if cmpFn != nil {
						v, err := cmpFn(goja.Undefined(), items[i], items[j])
						if err != nil {
							rethrowGojaErr(vm, err)
						}
						f := v.ToFloat()
						if math.IsNaN(f) || f == 0 {
							return false
						}
						return f < 0
					}
					sx := jsToStringChecked(vm, items[i])
					sy := jsToStringChecked(vm, items[j])
					return compareUTF16WithDeadline(vm, budget, sx, sy) < 0
				})
			}

			itemCount := int64(len(items))
			for i := int64(0); i < itemCount; i++ {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if err := o.Set(intKey(i), items[i]); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			for i := itemCount; i < itemCount+undefCount; i++ {
				if (i-itemCount)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if err := o.Set(intKey(i), goja.Undefined()); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			for i := itemCount + undefCount; i < l; i++ {
				if (i-itemCount-undefCount)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if err := o.Delete(intKey(i)); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return o
		}))
	}

	if origIndexOf, ok := goja.AssertFunction(arrProto.Get("indexOf")); ok {
		defineHardenedProp(arrProto, "indexOf", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origIndexOf(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			searchElem := call.Argument(0)
			if searchElem == nil {
				searchElem = goja.Undefined()
			}
			if canDelegateNativeArray(o, l) && !isLongJSString(searchElem) {
				return callNative(origIndexOf, call)
			}
			if l == 0 {
				return vm.ToValue(-1)
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.indexOf", maxBytes)
			}

			var k int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				n, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf > 0 {
					return vm.ToValue(-1)
				}
				if inf < 0 {
					k = 0
				} else if n >= 0 {
					if n >= l {
						return vm.ToValue(-1)
					}
					k = n
				} else {
					k = l + n
					if k < 0 {
						k = 0
					}
				}
			}

			reflectHas := getReflectHas()
			for cur := k; cur < l; cur++ {
				if (cur-k)&255 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(cur)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				el := o.Get(pk)
				if el == nil {
					el = goja.Undefined()
				}
				if strictEqualsWithDeadline(vm, budget, searchElem, el, false) {
					return vm.ToValue(cur)
				}
			}
			return vm.ToValue(-1)
		}))
	}

	if origLastIndexOf, ok := goja.AssertFunction(arrProto.Get("lastIndexOf")); ok {
		defineHardenedProp(arrProto, "lastIndexOf", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origLastIndexOf(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			searchElem := call.Argument(0)
			if searchElem == nil {
				searchElem = goja.Undefined()
			}
			if canDelegateNativeArray(o, l) && !isLongJSString(searchElem) {
				return callNative(origLastIndexOf, call)
			}
			if l == 0 {
				return vm.ToValue(-1)
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.lastIndexOf", maxBytes)
			}

			k := l - 1
			if len(call.Arguments) >= 2 {
				n, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf < 0 {
					return vm.ToValue(-1)
				}
				if inf > 0 || n >= l-1 {
					k = l - 1
				} else if n >= 0 {
					k = n
				} else {
					k = l + n
				}
			}
			if k < 0 {
				return vm.ToValue(-1)
			}

			reflectHas := getReflectHas()
			for cur := k; cur >= 0; cur-- {
				if (k-cur)&255 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(cur)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				el := o.Get(pk)
				if el == nil {
					el = goja.Undefined()
				}
				if strictEqualsWithDeadline(vm, budget, searchElem, el, false) {
					return vm.ToValue(cur)
				}
			}
			return vm.ToValue(-1)
		}))
	}

	if origIncludes, ok := goja.AssertFunction(arrProto.Get("includes")); ok {
		defineHardenedProp(arrProto, "includes", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origIncludes(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			searchElem := call.Argument(0)
			if searchElem == nil {
				searchElem = goja.Undefined()
			}
			// Goja's native Array.prototype.includes mishandles -0 in SameValueZero,
			// and long-string searches need chunked deadline checks.
			if canDelegateNativeArray(o, l) && !isLongJSString(searchElem) && !searchElem.StrictEquals(jsZeroVal) {
				return callNative(origIncludes, call)
			}
			if l == 0 {
				return vm.ToValue(false)
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.includes", maxBytes)
			}

			var k int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				n, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf > 0 {
					return vm.ToValue(false)
				}
				if inf < 0 {
					k = 0
				} else if n >= 0 {
					if n >= l {
						return vm.ToValue(false)
					}
					k = n
				} else {
					k = l + n
					if k < 0 {
						k = 0
					}
				}
			}

			for cur := k; cur < l; cur++ {
				if (cur-k)&255 == 0 {
					budget.checkDeadline(vm)
				}
				el := o.Get(intKey(cur))
				if strictEqualsWithDeadline(vm, budget, searchElem, el, true) {
					return vm.ToValue(true)
				}
			}
			return vm.ToValue(false)
		}))
	}

	if origForEach, ok := goja.AssertFunction(arrProto.Get("forEach")); ok {
		defineHardenedProp(arrProto, "forEach", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origForEach(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origForEach, call)
			}
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.forEach", maxBytes)
			}
			if l == 0 {
				return goja.Undefined()
			}

			reflectHas := getReflectHas()
			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				if kVal == nil {
					kVal = goja.Undefined()
				}
				if _, err := cb(thisArg, kVal, vm.ToValue(k), o); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return goja.Undefined()
		}))
	}

	if origSome, ok := goja.AssertFunction(arrProto.Get("some")); ok {
		defineHardenedProp(arrProto, "some", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origSome(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origSome, call)
			}
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.some", maxBytes)
			}
			if l == 0 {
				return vm.ToValue(false)
			}

			reflectHas := getReflectHas()
			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				if kVal == nil {
					kVal = goja.Undefined()
				}
				testResult, err := cb(thisArg, kVal, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if testResult != nil && testResult.ToBoolean() {
					return vm.ToValue(true)
				}
			}
			return vm.ToValue(false)
		}))
	}

	if origEvery, ok := goja.AssertFunction(arrProto.Get("every")); ok {
		defineHardenedProp(arrProto, "every", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origEvery(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origEvery, call)
			}
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.every", maxBytes)
			}
			if l == 0 {
				return vm.ToValue(true)
			}

			reflectHas := getReflectHas()
			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				if kVal == nil {
					kVal = goja.Undefined()
				}
				testResult, err := cb(thisArg, kVal, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if testResult == nil || !testResult.ToBoolean() {
					return vm.ToValue(false)
				}
			}
			return vm.ToValue(true)
		}))
	}

	if origReduce, ok := goja.AssertFunction(arrProto.Get("reduce")); ok {
		defineHardenedProp(arrProto, "reduce", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origReduce(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origReduce, call)
			}
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			hasInitial := len(call.Arguments) >= 2
			if l == 0 && !hasInitial {
				panic(vm.NewTypeError("Reduce of empty array with no initial value"))
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.reduce", maxBytes)
			}

			var k int64
			var acc goja.Value
			reflectHas := getReflectHas()
			if hasInitial {
				acc = call.Arguments[1]
				if acc == nil {
					acc = goja.Undefined()
				}
			} else {
				kPresent := false
				for !kPresent && k < l {
					if k&4095 == 0 {
						budget.checkDeadline(vm)
					}
					pk := intKey(k)
					if hasJSProperty(vm, reflectHas, o, pk) {
						kPresent = true
						acc = o.Get(pk)
						if acc == nil {
							acc = goja.Undefined()
						}
					}
					k++
				}
				if !kPresent {
					panic(vm.NewTypeError("Reduce of empty array with no initial value"))
				}
			}

			for ; k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				if kVal == nil {
					kVal = goja.Undefined()
				}
				next, err := cb(goja.Undefined(), acc, kVal, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if next == nil {
					next = goja.Undefined()
				}
				acc = next
			}
			return acc
		}))
	}

	if origReduceRight, ok := goja.AssertFunction(arrProto.Get("reduceRight")); ok {
		defineHardenedProp(arrProto, "reduceRight", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origReduceRight(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origReduceRight, call)
			}
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			hasInitial := len(call.Arguments) >= 2
			if l == 0 && !hasInitial {
				panic(vm.NewTypeError("Reduce of empty array with no initial value"))
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.reduceRight", maxBytes)
			}

			k := l - 1
			var acc goja.Value
			reflectHas := getReflectHas()
			if hasInitial {
				acc = call.Arguments[1]
				if acc == nil {
					acc = goja.Undefined()
				}
			} else {
				kPresent := false
				for !kPresent && k >= 0 {
					if (l-1-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					pk := intKey(k)
					if hasJSProperty(vm, reflectHas, o, pk) {
						kPresent = true
						acc = o.Get(pk)
						if acc == nil {
							acc = goja.Undefined()
						}
					}
					k--
				}
				if !kPresent {
					panic(vm.NewTypeError("Reduce of empty array with no initial value"))
				}
			}

			for ; k >= 0; k-- {
				if (l-1-k)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				pk := intKey(k)
				if !hasJSProperty(vm, reflectHas, o, pk) {
					continue
				}
				kVal := o.Get(pk)
				if kVal == nil {
					kVal = goja.Undefined()
				}
				next, err := cb(goja.Undefined(), acc, kVal, vm.ToValue(k), o)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if next == nil {
					next = goja.Undefined()
				}
				acc = next
			}
			return acc
		}))
	}

	if origUnshift, ok := goja.AssertFunction(arrProto.Get("unshift")); ok {
		defineHardenedProp(arrProto, "unshift", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origUnshift(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			argCount := int64(len(call.Arguments))
			if canDelegateNativeArray(o, l) && argCount <= fastPathMaxLen-l {
				return callNative(origUnshift, call)
			}
			if l > maxElems || argCount > maxElems-l {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.unshift", maxBytes)
			}

			if argCount > 0 {
				reflectHas := getReflectHas()
				for k := l; k > 0; k-- {
					if (l-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					from := intKey(k - 1)
					to := intKey(k + argCount - 1)
					if hasJSProperty(vm, reflectHas, o, from) {
						val := o.Get(from)
						if val == nil {
							val = goja.Undefined()
						}
						if err := o.Set(to, val); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else {
						if err := o.Delete(to); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
				}
				for j := int64(0); j < argCount; j++ {
					if j&4095 == 0 {
						budget.checkDeadline(vm)
					}
					if err := o.Set(intKey(j), call.Arguments[j]); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}

			newLen := l + argCount
			if err := o.Set("length", newLen); err != nil {
				rethrowGojaErr(vm, err)
			}
			return vm.ToValue(newLen)
		}))
	}

	if origShift, ok := goja.AssertFunction(arrProto.Get("shift")); ok {
		defineHardenedProp(arrProto, "shift", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origShift(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if canDelegateNativeArray(o, l) {
				return callNative(origShift, call)
			}
			if l == 0 {
				if err := o.Set("length", int64(0)); err != nil {
					rethrowGojaErr(vm, err)
				}
				return goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.shift", maxBytes)
			}

			first := o.Get("0")
			if first == nil {
				first = goja.Undefined()
			}
			reflectHas := getReflectHas()
			for k := int64(1); k < l; k++ {
				if (k-1)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				from := intKey(k)
				to := intKey(k - 1)
				if hasJSProperty(vm, reflectHas, o, from) {
					val := o.Get(from)
					if val == nil {
						val = goja.Undefined()
					}
					if err := o.Set(to, val); err != nil {
						rethrowGojaErr(vm, err)
					}
				} else {
					if err := o.Delete(to); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
			if err := o.Delete(intKey(l - 1)); err != nil {
				rethrowGojaErr(vm, err)
			}
			if err := o.Set("length", l-1); err != nil {
				rethrowGojaErr(vm, err)
			}
			return first
		}))
	}
	if origToReversed, ok := goja.AssertFunction(arrProto.Get("toReversed")); ok {
		defineHardenedProp(arrProto, "toReversed", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origToReversed(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.toReversed", maxBytes)
			}

			initCap := l
			if initCap > 4096 {
				initCap = 4096
			}
			elems := make([]any, 0, initCap)
			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				val := o.Get(intKey(l - k - 1))
				if val == nil {
					val = goja.Undefined()
				}
				elems = append(elems, val)
			}
			return vm.NewArray(elems...)
		}))
	}

	if origToSorted, ok := goja.AssertFunction(arrProto.Get("toSorted")); ok {
		defineHardenedProp(arrProto, "toSorted", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			var cmpFn goja.Callable
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				fn, ok := goja.AssertFunction(call.Arguments[0])
				if !ok {
					panic(vm.NewTypeError("The comparison function must be either a function or undefined"))
				}
				cmpFn = fn
			}
			if isJSNullish(call.This) {
				res, err := origToSorted(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}

			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.toSorted", maxBytes)
			}

			var items []goja.Value
			var undefCount int64
			for k := int64(0); k < l; k++ {
				if k&255 == 0 {
					budget.checkDeadline(vm)
				}
				val := o.Get(intKey(k))
				if val == nil || goja.IsUndefined(val) {
					undefCount++
					continue
				}
				items = append(items, val)
			}

			if len(items) > 1 {
				sort.SliceStable(items, func(i, j int) bool {
					budget.checkDeadline(vm)
					if cmpFn != nil {
						v, err := cmpFn(goja.Undefined(), items[i], items[j])
						if err != nil {
							rethrowGojaErr(vm, err)
						}
						f := v.ToFloat()
						if math.IsNaN(f) || f == 0 {
							return false
						}
						return f < 0
					}
					sx := jsToStringChecked(vm, items[i])
					sy := jsToStringChecked(vm, items[j])
					return compareUTF16WithDeadline(vm, budget, sx, sy) < 0
				})
			}

			initCap := l
			if initCap > 4096 {
				initCap = 4096
			}
			out := make([]any, 0, initCap)
			for i, item := range items {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				out = append(out, item)
			}
			for i := int64(0); i < undefCount; i++ {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				out = append(out, goja.Undefined())
			}
			return vm.NewArray(out...)
		}))
	}

	if origToSpliced, ok := goja.AssertFunction(arrProto.Get("toSpliced")); ok {
		defineHardenedProp(arrProto, "toSpliced", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origToSpliced(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))

			var actualStart int64
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[0])
				actualStart = clampRelativeIndex(relStart, inf, l)
			}

			var insertCount, actualSkipCount int64
			switch len(call.Arguments) {
			case 0:
				insertCount = 0
				actualSkipCount = 0
			case 1:
				insertCount = 0
				actualSkipCount = l - actualStart
			default:
				insertCount = int64(len(call.Arguments) - 2)
				sc, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf < 0 || sc <= 0 {
					actualSkipCount = 0
				} else if inf > 0 || sc > l-actualStart {
					actualSkipCount = l - actualStart
				} else {
					actualSkipCount = sc
				}
			}

			keptCount := l - actualSkipCount
			if l > maxElems || insertCount > maxElems || keptCount > maxElems || insertCount > maxElems-keptCount {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.toSpliced", maxBytes)
			}
			newLen := keptCount + insertCount

			initCap := newLen
			if initCap > 4096 {
				initCap = 4096
			}
			elems := make([]any, 0, initCap)
			var ticks int64
			for i := int64(0); i < actualStart; i++ {
				if ticks&4095 == 0 {
					budget.checkDeadline(vm)
				}
				ticks++
				val := o.Get(intKey(i))
				if val == nil {
					val = goja.Undefined()
				}
				elems = append(elems, val)
			}
			for j := int64(0); j < insertCount; j++ {
				if ticks&4095 == 0 {
					budget.checkDeadline(vm)
				}
				ticks++
				val := call.Arguments[2+j]
				if val == nil {
					val = goja.Undefined()
				}
				elems = append(elems, val)
			}
			for r := actualStart + actualSkipCount; r < l; r++ {
				if ticks&4095 == 0 {
					budget.checkDeadline(vm)
				}
				ticks++
				val := o.Get(intKey(r))
				if val == nil {
					val = goja.Undefined()
				}
				elems = append(elems, val)
			}
			return vm.NewArray(elems...)
		}))
	}

	if origWith, ok := goja.AssertFunction(arrProto.Get("with")); ok {
		defineHardenedProp(arrProto, "with", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origWith(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))

			relIdx, inf := toJSIntegerOrInfinity(call.Argument(0))
			actualIndex := relIdx
			if relIdx < 0 {
				actualIndex = l + relIdx
			}
			if inf != 0 || actualIndex < 0 || actualIndex >= l {
				throwRangeError(vm, rangeErrorCtor, "Invalid index")
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, "Array.prototype.with", maxBytes)
			}

			val := call.Argument(1)
			if val == nil {
				val = goja.Undefined()
			}
			initCap := l
			if initCap > 4096 {
				initCap = 4096
			}
			elems := make([]any, 0, initCap)
			for k := int64(0); k < l; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if k == actualIndex {
					elems = append(elems, val)
					continue
				}
				fromVal := o.Get(intKey(k))
				if fromVal == nil {
					fromVal = goja.Undefined()
				}
				elems = append(elems, fromVal)
			}
			return vm.NewArray(elems...)
		}))
	}

	wrapArrayFind := func(name string, reverse, returnIndex bool) {
		origFn, ok := goja.AssertFunction(arrProto.Get(name))
		if !ok {
			return
		}
		builtinName := "Array.prototype." + name
		defineHardenedProp(arrProto, name, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if isJSNullish(call.This) {
				res, err := origFn(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			o := call.This.ToObject(vm)
			l := toJSLength(o.Get("length"))
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if l > maxElems {
				throwAllocRangeError(vm, rangeErrorCtor, builtinName, maxBytes)
			}

			// Per ES spec, find/findIndex/findLast/findLastIndex visit sparse holes as undefined.
			if reverse {
				for k := l - 1; k >= 0; k-- {
					if (l-1-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					kVal := o.Get(intKey(k))
					if kVal == nil {
						kVal = goja.Undefined()
					}
					res, err := cb(thisArg, kVal, vm.ToValue(k), o)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					if res != nil && res.ToBoolean() {
						if returnIndex {
							return vm.ToValue(k)
						}
						return kVal
					}
				}
			} else {
				for k := int64(0); k < l; k++ {
					if k&4095 == 0 {
						budget.checkDeadline(vm)
					}
					kVal := o.Get(intKey(k))
					if kVal == nil {
						kVal = goja.Undefined()
					}
					res, err := cb(thisArg, kVal, vm.ToValue(k), o)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					if res != nil && res.ToBoolean() {
						if returnIndex {
							return vm.ToValue(k)
						}
						return kVal
					}
				}
			}
			if returnIndex {
				return vm.ToValue(int64(-1))
			}
			return goja.Undefined()
		}))
	}
	wrapArrayFind("find", false, false)
	wrapArrayFind("findIndex", false, true)
	wrapArrayFind("findLast", true, false)
	wrapArrayFind("findLastIndex", true, true)
}

func sameValueZero(a, b goja.Value) bool {
	if a == nil {
		a = goja.Undefined()
	}
	if b == nil {
		b = goja.Undefined()
	}
	return a.StrictEquals(b) || a.SameAs(b)
}

func wrapTypedArrayProtoJoin(vm *goja.Runtime, rangeErrorCtor goja.Value, taMeta *typedArrayRuntimeMeta, maxBytes int64, budget *vmRegExpBudget) {
	u8Val := vm.Get("Uint8Array")
	if u8Val == nil || goja.IsUndefined(u8Val) {
		return
	}
	u8ProtoVal := u8Val.ToObject(vm).Get("prototype")
	if u8ProtoVal == nil || goja.IsUndefined(u8ProtoVal) {
		return
	}
	taProto := u8ProtoVal.ToObject(vm).Prototype()
	if taProto == nil {
		return
	}
	origJoin, ok := goja.AssertFunction(taProto.Get("join"))
	if !ok {
		return
	}

	var lengthGetter goja.Callable
	if taMeta != nil {
		lengthGetter = taMeta.lengthGetter
	}

	defineHardenedProp(taProto, "join", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if isJSNullish(call.This) {
			res, err := origJoin(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}
		o := call.This.ToObject(vm)
		var l int64
		if lengthGetter != nil {
			lv, err := lengthGetter(call.This)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			l = toJSLength(lv)
		} else {
			l = toJSLength(o.Get("length"))
		}

		sep := ","
		if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
			sep = jsToStringChecked(vm, call.Arguments[0])
		}
		if l == 0 {
			return vm.ToValue("")
		}

		// Every TypedArray element stringifies to at least 1 ASCII byte (e.g. "0").
		sepUTF8 := int64(len(sep))
		if l > maxBytes {
			throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.join", maxBytes)
		}
		if l > 1 && sepUTF8 > 0 && l-1 > (maxBytes-l)/sepUTF8 {
			throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.join", maxBytes)
		}
		sepUTF16, sepNonASCII := stringUTF16Stats(sep)
		if sepNonASCII && l > 1 && sepUTF16 > 0 && (l > maxBytes/2 || l-1 > (maxBytes/2-l)/sepUTF16) {
			throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.join", maxBytes)
		}

		b := newBoundedStringBuilder(vm, rangeErrorCtor, "TypedArray.prototype.join", maxBytes)
		for i := int64(0); i < l; i++ {
			if i&4095 == 0 {
				budget.checkDeadline(vm)
			}
			if i > 0 && sepUTF8 > 0 {
				b.writeString(sep)
			}
			el := o.Get(intKey(i))
			if el == nil || goja.IsUndefined(el) || goja.IsNull(el) {
				continue
			}
			b.writeString(jsToStringChecked(vm, el))
		}
		return vm.ToValue(b.String())
	}))
}

func wrapTypedArrayProtoToLocaleString(vm *goja.Runtime, rangeErrorCtor goja.Value, taMeta *typedArrayRuntimeMeta, maxBytes int64, budget *vmRegExpBudget) {
	u8Val := vm.Get("Uint8Array")
	if u8Val == nil || goja.IsUndefined(u8Val) {
		return
	}
	u8ProtoVal := u8Val.ToObject(vm).Get("prototype")
	if u8ProtoVal == nil || goja.IsUndefined(u8ProtoVal) {
		return
	}
	taProto := u8ProtoVal.ToObject(vm).Prototype()
	if taProto == nil {
		return
	}
	origToLocaleString, ok := goja.AssertFunction(taProto.Get("toLocaleString"))
	if !ok {
		return
	}

	var lengthGetter goja.Callable
	if taMeta != nil {
		lengthGetter = taMeta.lengthGetter
	}

	// Use intrinsics captured before any user script ran (during baseline VM init).
	// Never capture lazily here, because a prior persistent-session turn could have
	// overridden Number.prototype.toLocaleString before TypedArray hardening ran.
	var numProto, bigIntProto *goja.Object
	var origNumToLocale, origBigIntToLocale goja.Value
	if budget != nil {
		numProto = budget.numProto
		origNumToLocale = budget.origNumToLocale
		bigIntProto = budget.bigIntProto
		origBigIntToLocale = budget.origBigIntToLocale
	}

	defineHardenedProp(taProto, "toLocaleString", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if isJSNullish(call.This) {
			res, err := origToLocaleString(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}
		o := call.This.ToObject(vm)
		var l int64
		if lengthGetter != nil {
			lv, err := lengthGetter(call.This)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			l = toJSLength(lv)
		} else {
			l = toJSLength(o.Get("length"))
		}
		if l == 0 {
			return vm.ToValue("")
		}

		// Every TypedArray element is joined with a 1-byte ASCII comma and
		// stringifies to at least 1 ASCII byte (e.g. "0").
		if l > maxBytes || (l > 1 && l-1 > maxBytes-l) {
			throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.toLocaleString", maxBytes)
		}

		// When no locale arguments are passed and Number/BigInt.prototype.toLocaleString
		// are untouched, Goja's native toLocaleString is identical to ToString(el).
		fastNative := len(call.Arguments) == 0 &&
			numProto != nil && origNumToLocale != nil &&
			bigIntProto != nil && origBigIntToLocale != nil
		if fastNative {
			curNum := numProto.Get("toLocaleString")
			curBig := bigIntProto.Get("toLocaleString")
			fastNative = curNum != nil && curNum.SameAs(origNumToLocale) &&
				curBig != nil && curBig.SameAs(origBigIntToLocale)
		}

		b := newBoundedStringBuilder(vm, rangeErrorCtor, "TypedArray.prototype.toLocaleString", maxBytes)
		for i := int64(0); i < l; i++ {
			if i&4095 == 0 {
				budget.checkDeadline(vm)
			}
			if i > 0 {
				b.writeASCIIByte(',')
			}
			el := o.Get(intKey(i))
			if el == nil || goja.IsUndefined(el) || goja.IsNull(el) {
				continue
			}
			if fastNative {
				b.writeString(jsToStringChecked(vm, el))
			} else {
				b.writeString(invokeToLocaleString(vm, el, call.Arguments))
			}
		}
		return vm.ToValue(b.String())
	}))
}

type validatedTypedArray struct {
	obj         *goja.Object
	length      int64
	ab          goja.ArrayBuffer
	byteOffset  int64
	typeName    string
	defaultCtor *goja.Object
	elemSize    int64
	exported    any
	isBigInt    bool
}

func isBigIntTypedArrayName(name string) bool {
	return name == "BigInt64Array" || name == "BigUint64Array"
}

func (m *typedArrayRuntimeMeta) validateTypedArray(vm *goja.Runtime, thisVal goja.Value, method string) validatedTypedArray {
	if thisVal == nil || goja.IsUndefined(thisVal) || goja.IsNull(thisVal) {
		panic(vm.NewTypeError("Method TypedArray.prototype.%s called on incompatible receiver %s", method, safeJSValueDesc(thisVal)))
	}
	o, ok := thisVal.(*goja.Object)
	if !ok {
		panic(vm.NewTypeError("Method TypedArray.prototype.%s called on incompatible receiver %s", method, safeJSValueDesc(thisVal)))
	}
	taLen, isTA := m.nativeTypedArrayLength(o)
	if !isTA {
		panic(vm.NewTypeError("Method TypedArray.prototype.%s called on incompatible receiver %s", method, safeJSValueDesc(thisVal)))
	}
	var ab goja.ArrayBuffer
	if m != nil && m.bufferGetter != nil {
		bufVal, err := m.bufferGetter(o)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		if bufVal != nil {
			if exportedAB, ok := bufVal.Export().(goja.ArrayBuffer); ok {
				ab = exportedAB
			}
		}
	}
	if ab.Detached() {
		panic(vm.NewTypeError("Cannot perform TypedArray.prototype.%s on a detached ArrayBuffer", method))
	}
	var byteOffset int64
	if m != nil && m.byteOffsetGetter != nil {
		if offVal, err := m.byteOffsetGetter(o); err == nil && offVal != nil {
			byteOffset = toJSLength(offVal)
		}
	}
	var typeName string
	if m != nil && m.toStringTagGetter != nil {
		if tagVal, err := m.toStringTagGetter(o); err == nil && tagVal != nil && !goja.IsUndefined(tagVal) {
			typeName = tagVal.String()
		}
	}
	var defaultCtor *goja.Object
	var elemSize int64 = 1
	if m != nil {
		defaultCtor = m.defaultCtors[typeName]
		if sz, ok := m.elemSizeByName[typeName]; ok && sz > 0 {
			elemSize = sz
		}
	}
	return validatedTypedArray{
		obj:         o,
		length:      taLen,
		ab:          ab,
		byteOffset:  byteOffset,
		typeName:    typeName,
		defaultCtor: defaultCtor,
		elemSize:    elemSize,
		exported:    o.Export(),
		isBigInt:    isBigIntTypedArrayName(typeName),
	}
}

func (v *validatedTypedArray) elemValue(vm *goja.Runtime, idx int64) goja.Value {
	if v.ab.Detached() {
		return goja.Undefined()
	}
	switch s := v.exported.(type) {
	case []uint8:
		return vm.ToValue(int64(s[idx]))
	case []int8:
		return vm.ToValue(int64(s[idx]))
	case []uint16:
		return vm.ToValue(int64(s[idx]))
	case []int16:
		return vm.ToValue(int64(s[idx]))
	case []uint32:
		return vm.ToValue(int64(s[idx]))
	case []int32:
		return vm.ToValue(int64(s[idx]))
	case []float32:
		return vm.ToValue(float64(s[idx]))
	case []float64:
		return vm.ToValue(s[idx])
	case []int64:
		return vm.ToValue(big.NewInt(s[idx]))
	case []uint64:
		return vm.ToValue(new(big.Int).SetUint64(s[idx]))
	default:
		el := v.obj.Get(intKey(idx))
		if el == nil {
			return goja.Undefined()
		}
		return el
	}
}

func (v *validatedTypedArray) byteSlice() []byte {
	if v.ab.Detached() {
		return nil
	}
	raw := v.ab.Bytes()
	start := v.byteOffset
	end := start + v.length*v.elemSize
	if start < 0 || end < start || end > int64(len(raw)) {
		return nil
	}
	return raw[start:end]
}

func (m *typedArrayRuntimeMeta) speciesCreateTypedArray(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	builtin string,
	v *validatedTypedArray,
	length, maxBytes int64,
) (*goja.Object, string) {
	ctor := v.defaultCtor
	cVal := v.obj.Get("constructor")
	if cVal != nil && !goja.IsUndefined(cVal) {
		cObj, ok := cVal.(*goja.Object)
		if !ok {
			panic(vm.NewTypeError("TypedArray constructor is not an object"))
		}
		sVal := cObj.GetSymbol(goja.SymSpecies)
		if sVal != nil && !goja.IsUndefined(sVal) && !goja.IsNull(sVal) {
			sObj, ok := sVal.(*goja.Object)
			if !ok {
				panic(vm.NewTypeError("TypedArray species is not a constructor"))
			}
			if _, isCtor := goja.AssertConstructor(sObj); !isCtor {
				panic(vm.NewTypeError("TypedArray species is not a constructor"))
			}
			ctor = sObj
		}
	}
	if ctor == nil {
		panic(vm.NewTypeError("TypedArray constructor is not available"))
	}
	targetElemSize := v.elemSize
	if ctor != v.defaultCtor {
		targetElemSize, _ = m.resolveElemSizeAndName(ctor)
	}
	if targetElemSize <= 0 {
		targetElemSize = 1
	}
	if length > maxBytes/targetElemSize {
		throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
	}
	dst := createTypedArrayFromCtor(vm, ctor, m, length)
	var dstTypeName string
	if m != nil && m.toStringTagGetter != nil {
		if tagVal, err := m.toStringTagGetter(dst); err == nil && tagVal != nil && !goja.IsUndefined(tagVal) {
			dstTypeName = tagVal.String()
		}
	}
	return dst, dstTypeName
}

func copyBytesChunkedWithDeadline(vm *goja.Runtime, budget *vmRegExpBudget, dst, src []byte, backward bool, chunkBytes int64) {
	n := int64(len(src))
	if n > int64(len(dst)) {
		n = int64(len(dst))
	}
	if n <= 0 {
		return
	}
	if chunkBytes <= 0 {
		chunkBytes = 4096
	}
	if !backward {
		for off := int64(0); off < n; off += chunkBytes {
			budget.checkDeadline(vm)
			end := off + chunkBytes
			if end > n {
				end = n
			}
			copy(dst[off:end], src[off:end])
		}
		return
	}
	for end := n; end > 0; {
		budget.checkDeadline(vm)
		start := end - chunkBytes
		if start < 0 {
			start = 0
		}
		copy(dst[start:end], src[start:end])
		end = start
	}
}

func typedFloatLess64(x, y float64) bool {
	xNaN := math.IsNaN(x)
	yNaN := math.IsNaN(y)
	if yNaN {
		return !xNaN
	}
	if xNaN {
		return false
	}
	if x == 0 && y == 0 {
		return math.Signbit(x) && !math.Signbit(y)
	}
	return x < y
}

func sortIntSliceWithDeadline[T ~int8 | ~uint8 | ~int16 | ~uint16 | ~int32 | ~uint32 | ~int64 | ~uint64](vm *goja.Runtime, budget *vmRegExpBudget, s []T) {
	var ticks int64
	sort.Slice(s, func(i, j int) bool {
		if ticks&4095 == 0 {
			budget.checkDeadline(vm)
		}
		ticks++
		return s[i] < s[j]
	})
}

func sortTypedArrayInPlace(vm *goja.Runtime, budget *vmRegExpBudget, target *goja.Object, exported any, cmpFn goja.Callable, origSort goja.Callable) {
	if cmpFn != nil {
		var cmpTicks int64
		wrappedCmp := vm.ToValue(func(c goja.FunctionCall) goja.Value {
			if cmpTicks&4095 == 0 {
				budget.checkDeadline(vm)
			}
			cmpTicks++
			res, err := cmpFn(goja.Undefined(), c.Argument(0), c.Argument(1))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		})
		if _, err := origSort(target, wrappedCmp); err != nil {
			rethrowGojaErr(vm, err)
		}
		return
	}

	switch s := exported.(type) {
	case []uint8:
		sortIntSliceWithDeadline(vm, budget, s)
	case []int8:
		sortIntSliceWithDeadline(vm, budget, s)
	case []uint16:
		sortIntSliceWithDeadline(vm, budget, s)
	case []int16:
		sortIntSliceWithDeadline(vm, budget, s)
	case []uint32:
		sortIntSliceWithDeadline(vm, budget, s)
	case []int32:
		sortIntSliceWithDeadline(vm, budget, s)
	case []int64:
		sortIntSliceWithDeadline(vm, budget, s)
	case []uint64:
		sortIntSliceWithDeadline(vm, budget, s)
	case []float32:
		var ticks int64
		sort.SliceStable(s, func(i, j int) bool {
			if ticks&4095 == 0 {
				budget.checkDeadline(vm)
			}
			ticks++
			return typedFloatLess64(float64(s[i]), float64(s[j]))
		})
	case []float64:
		var ticks int64
		sort.SliceStable(s, func(i, j int) bool {
			if ticks&4095 == 0 {
				budget.checkDeadline(vm)
			}
			ticks++
			return typedFloatLess64(s[i], s[j])
		})
	default:
		if _, err := origSort(target); err != nil {
			rethrowGojaErr(vm, err)
		}
	}
}

func reverseSliceWithDeadline[T any](vm *goja.Runtime, budget *vmRegExpBudget, s []T) {
	n := len(s)
	middle := n / 2
	for lower := 0; lower < middle; lower++ {
		if lower&4095 == 0 {
			budget.checkDeadline(vm)
		}
		upper := n - lower - 1
		s[lower], s[upper] = s[upper], s[lower]
	}
}

func copyToReversedSliceWithDeadline[T any](vm *goja.Runtime, budget *vmRegExpBudget, dst, src []T) {
	n := len(src)
	for k := 0; k < n; k++ {
		if k&4095 == 0 {
			budget.checkDeadline(vm)
		}
		dst[k] = src[n-1-k]
	}
}

func fillSliceWithDeadline[T any](vm *goja.Runtime, budget *vmRegExpBudget, s []T, val T) {
	for i := range s {
		if i&4095 == 0 {
			budget.checkDeadline(vm)
		}
		s[i] = val
	}
}

func jsNumberFloat64(v goja.Value) (float64, bool) {
	if v == nil {
		return 0, false
	}
	if _, isObj := v.(*goja.Object); isObj {
		return 0, false
	}
	switch x := v.Export().(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	default:
		return 0, false
	}
}

func jsBigIntValue(v goja.Value) (*big.Int, bool) {
	if v == nil {
		return nil, false
	}
	if _, isObj := v.(*goja.Object); isObj {
		return nil, false
	}
	bi, ok := v.Export().(*big.Int)
	return bi, ok && bi != nil
}

func scanIntSliceWithDeadline[T ~int8 | ~uint8 | ~int16 | ~uint16 | ~int32 | ~uint32 | ~int64 | ~uint64](
	vm *goja.Runtime, budget *vmRegExpBudget, s []T, start int64, reverse bool, target T,
) int64 {
	if !reverse {
		l := int64(len(s))
		for cur := start; cur < l; cur++ {
			if (cur-start)&4095 == 0 {
				budget.checkDeadline(vm)
			}
			if s[cur] == target {
				return cur
			}
		}
		return -1
	}
	for cur := start; cur >= 0; cur-- {
		if (start-cur)&4095 == 0 {
			budget.checkDeadline(vm)
		}
		if s[cur] == target {
			return cur
		}
	}
	return -1
}

func scanTypedArrayWithDeadline(
	vm *goja.Runtime, budget *vmRegExpBudget, v *validatedTypedArray, start int64, reverse, sameValueZeroMode bool, searchElem goja.Value,
) int64 {
	if v.isBigInt {
		bi, ok := jsBigIntValue(searchElem)
		if !ok {
			return -1
		}
		switch s := v.exported.(type) {
		case []int64:
			if !bi.IsInt64() {
				return -1
			}
			return scanIntSliceWithDeadline(vm, budget, s, start, reverse, bi.Int64())
		case []uint64:
			if !bi.IsUint64() {
				return -1
			}
			return scanIntSliceWithDeadline(vm, budget, s, start, reverse, bi.Uint64())
		}
		return -1
	}

	f, ok := jsNumberFloat64(searchElem)
	if !ok {
		return -1
	}
	if math.IsNaN(f) {
		if !sameValueZeroMode {
			return -1
		}
		switch s := v.exported.(type) {
		case []float32:
			l := int64(len(s))
			for cur := start; cur < l; cur++ {
				if (cur-start)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if math.IsNaN(float64(s[cur])) {
					return cur
				}
			}
		case []float64:
			l := int64(len(s))
			for cur := start; cur < l; cur++ {
				if (cur-start)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if math.IsNaN(s[cur]) {
					return cur
				}
			}
		}
		return -1
	}

	switch s := v.exported.(type) {
	case []float32:
		if !reverse {
			l := int64(len(s))
			for cur := start; cur < l; cur++ {
				if (cur-start)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if float64(s[cur]) == f {
					return cur
				}
			}
		} else {
			for cur := start; cur >= 0; cur-- {
				if (start-cur)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if float64(s[cur]) == f {
					return cur
				}
			}
		}
		return -1
	case []float64:
		if !reverse {
			l := int64(len(s))
			for cur := start; cur < l; cur++ {
				if (cur-start)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if s[cur] == f {
					return cur
				}
			}
		} else {
			for cur := start; cur >= 0; cur-- {
				if (start-cur)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if s[cur] == f {
					return cur
				}
			}
		}
		return -1
	}

	// Integer TypedArrays: searchElement must be an exact finite integer within the element range.
	if math.IsInf(f, 0) || f != math.Trunc(f) {
		return -1
	}
	switch s := v.exported.(type) {
	case []uint8:
		if f < 0 || f > math.MaxUint8 {
			return -1
		}
		return scanIntSliceWithDeadline(vm, budget, s, start, reverse, uint8(f))
	case []int8:
		if f < math.MinInt8 || f > math.MaxInt8 {
			return -1
		}
		return scanIntSliceWithDeadline(vm, budget, s, start, reverse, int8(f))
	case []uint16:
		if f < 0 || f > math.MaxUint16 {
			return -1
		}
		return scanIntSliceWithDeadline(vm, budget, s, start, reverse, uint16(f))
	case []int16:
		if f < math.MinInt16 || f > math.MaxInt16 {
			return -1
		}
		return scanIntSliceWithDeadline(vm, budget, s, start, reverse, int16(f))
	case []uint32:
		if f < 0 || f > math.MaxUint32 {
			return -1
		}
		return scanIntSliceWithDeadline(vm, budget, s, start, reverse, uint32(f))
	case []int32:
		if f < math.MinInt32 || f > math.MaxInt32 {
			return -1
		}
		return scanIntSliceWithDeadline(vm, budget, s, start, reverse, int32(f))
	}
	return -1
}

func wrapTypedArrayProtoAllocBuiltins(vm *goja.Runtime, rangeErrorCtor goja.Value, taMeta *typedArrayRuntimeMeta, maxBytes int64, budget *vmRegExpBudget) {
	u8Val := vm.Get("Uint8Array")
	if u8Val == nil || goja.IsUndefined(u8Val) {
		return
	}
	u8ProtoVal := u8Val.ToObject(vm).Get("prototype")
	if u8ProtoVal == nil || goja.IsUndefined(u8ProtoVal) {
		return
	}
	taProto := u8ProtoVal.ToObject(vm).Prototype()
	if taProto == nil {
		return
	}

	origSort, hasOrigSort := goja.AssertFunction(taProto.Get("sort"))
	if hasOrigSort {
		defineHardenedProp(taProto, "sort", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "sort")
			var cmpFn goja.Callable
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				fn, ok := goja.AssertFunction(call.Arguments[0])
				if !ok {
					panic(vm.NewTypeError("The comparison function must be either a function or undefined"))
				}
				cmpFn = fn
			}
			if v.length <= 1 {
				return v.obj
			}
			sortTypedArrayInPlace(vm, budget, v.obj, v.exported, cmpFn, origSort)
			return v.obj
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("toSorted")); ok {
		defineHardenedProp(taProto, "toSorted", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "toSorted")
			var cmpFn goja.Callable
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				fn, ok := goja.AssertFunction(call.Arguments[0])
				if !ok {
					panic(vm.NewTypeError("The comparison function must be either a function or undefined"))
				}
				cmpFn = fn
			}
			if v.length > maxBytes/v.elemSize {
				throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.toSorted", maxBytes)
			}
			dst := createTypedArrayFromCtor(vm, v.defaultCtor, taMeta, v.length)
			dstV := taMeta.validateTypedArray(vm, dst, "toSorted")
			if v.length > 0 {
				copyBytesChunkedWithDeadline(vm, budget, dstV.byteSlice(), v.byteSlice(), false, 4096*v.elemSize)
			}
			if v.length > 1 {
				sortTypedArrayInPlace(vm, budget, dst, dstV.exported, cmpFn, origSort)
			}
			return dst
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("forEach")); ok {
		defineHardenedProp(taProto, "forEach", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "forEach")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			for k := int64(0); k < v.length; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if _, err := cb(thisArg, v.elemValue(vm, k), vm.ToValue(k), v.obj); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return goja.Undefined()
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("map")); ok {
		defineHardenedProp(taProto, "map", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "map")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			dst, _ := taMeta.speciesCreateTypedArray(vm, rangeErrorCtor, "TypedArray.prototype.map", &v, v.length, maxBytes)
			for k := int64(0); k < v.length; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				mapped, err := cb(thisArg, v.elemValue(vm, k), vm.ToValue(k), v.obj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if mapped == nil {
					mapped = goja.Undefined()
				}
				if err := dst.Set(intKey(k), mapped); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return dst
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("filter")); ok {
		defineHardenedProp(taProto, "filter", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "filter")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}

			initCapElems := v.length
			if initCapElems > 4096 {
				initCapElems = 4096
			}
			keptBytes := make([]byte, 0, initCapElems*v.elemSize)
			var captured int64
			zeroElem := make([]byte, v.elemSize)
			rawBuf := v.ab.Bytes()

			for k := int64(0); k < v.length; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				var kVal goja.Value
				var elemBytes []byte
				if !v.ab.Detached() {
					kVal = v.elemValue(vm, k)
					off := v.byteOffset + k*v.elemSize
					elemBytes = rawBuf[off : off+v.elemSize]
				} else {
					kVal = goja.Undefined()
					elemBytes = zeroElem
				}
				selected, err := cb(thisArg, kVal, vm.ToValue(k), v.obj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if selected != nil && selected.ToBoolean() {
					if int64(len(keptBytes))+v.elemSize > maxBytes {
						throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.filter", maxBytes)
					}
					keptBytes = append(keptBytes, elemBytes...)
					captured++
				}
			}

			dst, dstTypeName := taMeta.speciesCreateTypedArray(vm, rangeErrorCtor, "TypedArray.prototype.filter", &v, captured, maxBytes)
			if captured == 0 {
				return dst
			}
			if dstTypeName == v.typeName {
				dstV := taMeta.validateTypedArray(vm, dst, "filter")
				copyBytesChunkedWithDeadline(vm, budget, dstV.byteSlice(), keptBytes, false, 4096*v.elemSize)
				return dst
			}

			keptAB := vm.NewArrayBuffer(keptBytes)
			keptTAObj, err := vm.New(v.defaultCtor, vm.ToValue(keptAB))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			keptV := taMeta.validateTypedArray(vm, keptTAObj, "filter")
			for i := int64(0); i < captured; i++ {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if err := dst.Set(intKey(i), keptV.elemValue(vm, i)); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return dst
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("every")); ok {
		defineHardenedProp(taProto, "every", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "every")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			for k := int64(0); k < v.length; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				res, err := cb(thisArg, v.elemValue(vm, k), vm.ToValue(k), v.obj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if res == nil || !res.ToBoolean() {
					return vm.ToValue(false)
				}
			}
			return vm.ToValue(true)
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("some")); ok {
		defineHardenedProp(taProto, "some", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "some")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			for k := int64(0); k < v.length; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				res, err := cb(thisArg, v.elemValue(vm, k), vm.ToValue(k), v.obj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if res != nil && res.ToBoolean() {
					return vm.ToValue(true)
				}
			}
			return vm.ToValue(false)
		}))
	}

	wrapTypedArrayFind := func(name string, reverse, returnIndex bool) {
		if _, ok := goja.AssertFunction(taProto.Get(name)); !ok {
			return
		}
		defineHardenedProp(taProto, name, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, name)
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			thisArg := call.Argument(1)
			if thisArg == nil {
				thisArg = goja.Undefined()
			}
			if reverse {
				for k := v.length - 1; k >= 0; k-- {
					if (v.length-1-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					kVal := v.elemValue(vm, k)
					res, err := cb(thisArg, kVal, vm.ToValue(k), v.obj)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					if res != nil && res.ToBoolean() {
						if returnIndex {
							return vm.ToValue(k)
						}
						return kVal
					}
				}
			} else {
				for k := int64(0); k < v.length; k++ {
					if k&4095 == 0 {
						budget.checkDeadline(vm)
					}
					kVal := v.elemValue(vm, k)
					res, err := cb(thisArg, kVal, vm.ToValue(k), v.obj)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					if res != nil && res.ToBoolean() {
						if returnIndex {
							return vm.ToValue(k)
						}
						return kVal
					}
				}
			}
			if returnIndex {
				return vm.ToValue(int64(-1))
			}
			return goja.Undefined()
		}))
	}
	wrapTypedArrayFind("find", false, false)
	wrapTypedArrayFind("findIndex", false, true)
	wrapTypedArrayFind("findLast", true, false)
	wrapTypedArrayFind("findLastIndex", true, true)

	if _, ok := goja.AssertFunction(taProto.Get("reduce")); ok {
		defineHardenedProp(taProto, "reduce", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "reduce")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			hasInitial := len(call.Arguments) >= 2
			if v.length == 0 && !hasInitial {
				panic(vm.NewTypeError("Reduce of empty array with no initial value"))
			}
			var k int64
			var acc goja.Value
			if hasInitial {
				acc = call.Arguments[1]
				if acc == nil {
					acc = goja.Undefined()
				}
			} else {
				acc = v.elemValue(vm, 0)
				k = 1
			}
			for ; k < v.length; k++ {
				if k&4095 == 0 {
					budget.checkDeadline(vm)
				}
				next, err := cb(goja.Undefined(), acc, v.elemValue(vm, k), vm.ToValue(k), v.obj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if next == nil {
					next = goja.Undefined()
				}
				acc = next
			}
			return acc
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("reduceRight")); ok {
		defineHardenedProp(taProto, "reduceRight", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "reduceRight")
			cb, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("%s is not a function", safeJSValueDesc(call.Argument(0))))
			}
			hasInitial := len(call.Arguments) >= 2
			if v.length == 0 && !hasInitial {
				panic(vm.NewTypeError("Reduce of empty array with no initial value"))
			}
			k := v.length - 1
			var acc goja.Value
			if hasInitial {
				acc = call.Arguments[1]
				if acc == nil {
					acc = goja.Undefined()
				}
			} else {
				acc = v.elemValue(vm, k)
				k--
			}
			for ; k >= 0; k-- {
				if (v.length-1-k)&4095 == 0 {
					budget.checkDeadline(vm)
				}
				next, err := cb(goja.Undefined(), acc, v.elemValue(vm, k), vm.ToValue(k), v.obj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if next == nil {
					next = goja.Undefined()
				}
				acc = next
			}
			return acc
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("indexOf")); ok {
		defineHardenedProp(taProto, "indexOf", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "indexOf")
			if v.length == 0 {
				return vm.ToValue(int64(-1))
			}
			var k int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				n, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf > 0 {
					return vm.ToValue(int64(-1))
				}
				if inf < 0 {
					k = 0
				} else if n >= 0 {
					if n >= v.length {
						return vm.ToValue(int64(-1))
					}
					k = n
				} else {
					k = v.length + n
					if k < 0 {
						k = 0
					}
				}
			}
			if v.ab.Detached() {
				return vm.ToValue(int64(-1))
			}
			return vm.ToValue(scanTypedArrayWithDeadline(vm, budget, &v, k, false, false, call.Argument(0)))
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("lastIndexOf")); ok {
		defineHardenedProp(taProto, "lastIndexOf", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "lastIndexOf")
			if v.length == 0 {
				return vm.ToValue(int64(-1))
			}
			k := v.length - 1
			if len(call.Arguments) >= 2 {
				n, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf < 0 {
					return vm.ToValue(int64(-1))
				}
				if inf > 0 || n >= v.length-1 {
					k = v.length - 1
				} else if n >= 0 {
					k = n
				} else {
					k = v.length + n
				}
			}
			if k < 0 || v.ab.Detached() {
				return vm.ToValue(int64(-1))
			}
			return vm.ToValue(scanTypedArrayWithDeadline(vm, budget, &v, k, true, false, call.Argument(0)))
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("includes")); ok {
		defineHardenedProp(taProto, "includes", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "includes")
			if v.length == 0 {
				return vm.ToValue(false)
			}
			var k int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				n, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf > 0 {
					return vm.ToValue(false)
				}
				if inf < 0 {
					k = 0
				} else if n >= 0 {
					if n >= v.length {
						return vm.ToValue(false)
					}
					k = n
				} else {
					k = v.length + n
					if k < 0 {
						k = 0
					}
				}
			}
			searchElem := call.Argument(0)
			if v.ab.Detached() {
				return vm.ToValue((searchElem == nil || goja.IsUndefined(searchElem)) && k < v.length)
			}
			return vm.ToValue(scanTypedArrayWithDeadline(vm, budget, &v, k, false, true, searchElem) >= 0)
		}))
	}

	if origFill, ok := goja.AssertFunction(taProto.Get("fill")); ok {
		defineHardenedProp(taProto, "fill", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "fill")
			var k int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[1])
				k = clampRelativeIndex(relStart, inf, v.length)
			}
			final := v.length
			if len(call.Arguments) > 2 && call.Arguments[2] != nil && !goja.IsUndefined(call.Arguments[2]) {
				relEnd, inf := toJSIntegerOrInfinity(call.Arguments[2])
				final = clampRelativeIndex(relEnd, inf, v.length)
			}
			val := call.Argument(0)
			if k >= final {
				if _, err := origFill(v.obj, val, vm.ToValue(int64(0)), vm.ToValue(int64(0))); err != nil {
					rethrowGojaErr(vm, err)
				}
				return v.obj
			}
			// Delegate a single element to origFill for exact Goja coercion (clamping, BigInt TypeError, single valueOf).
			if _, err := origFill(v.obj, val, vm.ToValue(k), vm.ToValue(k+1)); err != nil {
				rethrowGojaErr(vm, err)
			}
			if v.ab.Detached() {
				return v.obj
			}
			if k+1 >= final {
				return v.obj
			}
			switch s := v.exported.(type) {
			case []uint8:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []int8:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []uint16:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []int16:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []uint32:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []int32:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []float32:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []float64:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []int64:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			case []uint64:
				fillSliceWithDeadline(vm, budget, s[k+1:final], s[k])
			default:
				firstVal := v.elemValue(vm, k)
				for cur := k + 1; cur < final; cur++ {
					if (cur-k)&4095 == 0 {
						budget.checkDeadline(vm)
					}
					if err := v.obj.Set(intKey(cur), firstVal); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
			return v.obj
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("reverse")); ok {
		defineHardenedProp(taProto, "reverse", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "reverse")
			if v.length <= 1 {
				return v.obj
			}
			switch s := v.exported.(type) {
			case []uint8:
				reverseSliceWithDeadline(vm, budget, s)
			case []int8:
				reverseSliceWithDeadline(vm, budget, s)
			case []uint16:
				reverseSliceWithDeadline(vm, budget, s)
			case []int16:
				reverseSliceWithDeadline(vm, budget, s)
			case []uint32:
				reverseSliceWithDeadline(vm, budget, s)
			case []int32:
				reverseSliceWithDeadline(vm, budget, s)
			case []float32:
				reverseSliceWithDeadline(vm, budget, s)
			case []float64:
				reverseSliceWithDeadline(vm, budget, s)
			case []int64:
				reverseSliceWithDeadline(vm, budget, s)
			case []uint64:
				reverseSliceWithDeadline(vm, budget, s)
			}
			return v.obj
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("toReversed")); ok {
		defineHardenedProp(taProto, "toReversed", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "toReversed")
			if v.length > maxBytes/v.elemSize {
				throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.toReversed", maxBytes)
			}
			dst := createTypedArrayFromCtor(vm, v.defaultCtor, taMeta, v.length)
			if v.length == 0 {
				return dst
			}
			dstV := taMeta.validateTypedArray(vm, dst, "toReversed")
			switch s := v.exported.(type) {
			case []uint8:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]uint8), s)
			case []int8:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]int8), s)
			case []uint16:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]uint16), s)
			case []int16:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]int16), s)
			case []uint32:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]uint32), s)
			case []int32:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]int32), s)
			case []float32:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]float32), s)
			case []float64:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]float64), s)
			case []int64:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]int64), s)
			case []uint64:
				copyToReversedSliceWithDeadline(vm, budget, dstV.exported.([]uint64), s)
			}
			return dst
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("copyWithin")); ok {
		defineHardenedProp(taProto, "copyWithin", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "copyWithin")
			var to int64
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				relTarget, inf := toJSIntegerOrInfinity(call.Arguments[0])
				to = clampRelativeIndex(relTarget, inf, v.length)
			}
			var from int64
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[1])
				from = clampRelativeIndex(relStart, inf, v.length)
			}
			final := v.length
			if len(call.Arguments) > 2 && call.Arguments[2] != nil && !goja.IsUndefined(call.Arguments[2]) {
				relEnd, inf := toJSIntegerOrInfinity(call.Arguments[2])
				final = clampRelativeIndex(relEnd, inf, v.length)
			}
			if v.ab.Detached() {
				panic(vm.NewTypeError("Cannot perform TypedArray.prototype.copyWithin on a detached ArrayBuffer"))
			}
			count := final - from
			if v.length-to < count {
				count = v.length - to
			}
			if count <= 0 {
				return v.obj
			}
			data := v.byteSlice()
			dstSlice := data[to*v.elemSize : (to+count)*v.elemSize]
			srcSlice := data[from*v.elemSize : (from+count)*v.elemSize]
			backward := from < to && to < from+count
			copyBytesChunkedWithDeadline(vm, budget, dstSlice, srcSlice, backward, 4096*v.elemSize)
			return v.obj
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("set")); ok {
		defineHardenedProp(taProto, "set", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "set")
			srcArg := call.Argument(0)
			if isJSNullish(srcArg) {
				panic(vm.NewTypeError("Cannot convert undefined or null to object"))
			}
			srcObj := srcArg.ToObject(vm)

			var targetOffset int64
			if len(call.Arguments) >= 2 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				off, inf := toJSIntegerOrInfinity(call.Arguments[1])
				if inf < 0 || off < 0 {
					throwRangeError(vm, rangeErrorCtor, "offset should be >= 0")
				}
				if inf > 0 {
					throwRangeError(vm, rangeErrorCtor, "Source is too large")
				}
				targetOffset = off
			}
			if v.ab.Detached() {
				panic(vm.NewTypeError("Cannot perform TypedArray.prototype.set on a detached ArrayBuffer"))
			}

			if srcLen, isSrcTA := taMeta.nativeTypedArrayLength(srcObj); isSrcTA {
				srcV := taMeta.validateTypedArray(vm, srcObj, "set")
				if targetOffset > v.length || srcLen > v.length-targetOffset {
					throwRangeError(vm, rangeErrorCtor, "Source is too large")
				}
				if srcLen == 0 {
					return goja.Undefined()
				}
				if srcV.isBigInt != v.isBigInt {
					panic(vm.NewTypeError("Cannot mix BigInt and other types, use explicit conversions"))
				}
				dstRaw := v.ab.Bytes()
				srcRaw := srcV.ab.Bytes()
				sameBacking := len(dstRaw) > 0 && len(srcRaw) > 0 && &dstRaw[0] == &srcRaw[0]
				if srcV.typeName == v.typeName {
					dstByteStart := v.byteOffset + targetOffset*v.elemSize
					srcByteStart := srcV.byteOffset
					byteLen := srcLen * v.elemSize
					backward := sameBacking && dstByteStart > srcByteStart && dstByteStart < srcByteStart+byteLen
					copyBytesChunkedWithDeadline(vm, budget, dstRaw[dstByteStart:dstByteStart+byteLen], srcRaw[srcByteStart:srcByteStart+byteLen], backward, 4096*v.elemSize)
					return goja.Undefined()
				}
				// Cross-type TypedArray set: clone source bytes if sharing the same ArrayBuffer to avoid overlap corruption.
				iterSrc := &srcV
				if sameBacking {
					srcBytesLen := srcLen * srcV.elemSize
					if srcBytesLen > maxBytes {
						throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.set", maxBytes)
					}
					tmpBytes := make([]byte, srcBytesLen)
					copyBytesChunkedWithDeadline(vm, budget, tmpBytes, srcV.byteSlice(), false, 4096*srcV.elemSize)
					tmpObj, err := vm.New(srcV.defaultCtor, vm.ToValue(vm.NewArrayBuffer(tmpBytes)))
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					tmpV := taMeta.validateTypedArray(vm, tmpObj, "set")
					iterSrc = &tmpV
				}
				for i := int64(0); i < srcLen; i++ {
					if i&4095 == 0 {
						budget.checkDeadline(vm)
					}
					if err := v.obj.Set(intKey(targetOffset+i), iterSrc.elemValue(vm, i)); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
				return goja.Undefined()
			}

			srcLen := toJSLength(srcObj.Get("length"))
			if targetOffset > v.length || srcLen > v.length-targetOffset {
				throwRangeError(vm, rangeErrorCtor, "Source is too large")
			}
			for i := int64(0); i < srcLen; i++ {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				val := srcObj.Get(intKey(i))
				if val == nil {
					val = goja.Undefined()
				}
				if !v.ab.Detached() {
					if err := v.obj.Set(intKey(targetOffset+i), val); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
			return goja.Undefined()
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("slice")); ok {
		defineHardenedProp(taProto, "slice", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "slice")
			var start int64
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				relStart, inf := toJSIntegerOrInfinity(call.Arguments[0])
				start = clampRelativeIndex(relStart, inf, v.length)
			}
			end := v.length
			if len(call.Arguments) > 1 && call.Arguments[1] != nil && !goja.IsUndefined(call.Arguments[1]) {
				relEnd, inf := toJSIntegerOrInfinity(call.Arguments[1])
				end = clampRelativeIndex(relEnd, inf, v.length)
			}
			count := end - start
			if count < 0 {
				count = 0
			}
			dst, dstTypeName := taMeta.speciesCreateTypedArray(vm, rangeErrorCtor, "TypedArray.prototype.slice", &v, count, maxBytes)
			if count == 0 {
				return dst
			}
			if v.ab.Detached() {
				panic(vm.NewTypeError("Cannot perform TypedArray.prototype.slice on a detached ArrayBuffer"))
			}
			if dstTypeName == v.typeName {
				dstV := taMeta.validateTypedArray(vm, dst, "slice")
				srcBytes := v.byteSlice()[start*v.elemSize : (start+count)*v.elemSize]
				copyBytesChunkedWithDeadline(vm, budget, dstV.byteSlice(), srcBytes, false, 4096*v.elemSize)
				return dst
			}
			for i := int64(0); i < count; i++ {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if v.ab.Detached() {
					panic(vm.NewTypeError("Cannot perform TypedArray.prototype.slice on a detached ArrayBuffer"))
				}
				if err := dst.Set(intKey(i), v.elemValue(vm, start+i)); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return dst
		}))
	}

	if _, ok := goja.AssertFunction(taProto.Get("with")); ok {
		defineHardenedProp(taProto, "with", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := taMeta.validateTypedArray(vm, call.This, "with")
			relIdx, inf := toJSIntegerOrInfinity(call.Argument(0))
			actualIndex := relIdx
			if relIdx < 0 {
				actualIndex = v.length + relIdx
			}
			if inf != 0 || actualIndex < 0 || actualIndex >= v.length {
				throwRangeError(vm, rangeErrorCtor, "Invalid typed array index")
			}
			if v.length > maxBytes/v.elemSize {
				throwAllocRangeError(vm, rangeErrorCtor, "TypedArray.prototype.with", maxBytes)
			}
			dst := createTypedArrayFromCtor(vm, v.defaultCtor, taMeta, v.length)
			// Coerce and write the replacement value first per ES spec so valueOf side effects run before copying.
			val := call.Argument(1)
			if val == nil {
				val = goja.Undefined()
			}
			if err := dst.Set(intKey(actualIndex), val); err != nil {
				rethrowGojaErr(vm, err)
			}
			if v.ab.Detached() {
				panic(vm.NewTypeError("Cannot perform TypedArray.prototype.with on a detached ArrayBuffer"))
			}
			dstV := taMeta.validateTypedArray(vm, dst, "with")
			dstBytes := dstV.byteSlice()
			srcBytes := v.byteSlice()
			if actualIndex > 0 {
				copyBytesChunkedWithDeadline(vm, budget, dstBytes[:actualIndex*v.elemSize], srcBytes[:actualIndex*v.elemSize], false, 4096*v.elemSize)
			}
			if actualIndex+1 < v.length {
				off := (actualIndex + 1) * v.elemSize
				copyBytesChunkedWithDeadline(vm, budget, dstBytes[off:], srcBytes[off:], false, 4096*v.elemSize)
			}
			return dst
		}))
	}
}

func wrapJSONStringify(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	jsonVal := vm.Get("JSON")
	if jsonVal == nil || goja.IsUndefined(jsonVal) {
		return
	}
	jsonObj := jsonVal.ToObject(vm)
	if _, ok := goja.AssertFunction(jsonObj.Get("stringify")); !ok {
		return
	}

	var isArrayFn goja.Callable
	if arrCtor := vm.Get("Array"); arrCtor != nil && !goja.IsUndefined(arrCtor) {
		isArrayFn, _ = goja.AssertFunction(arrCtor.ToObject(vm).Get("isArray"))
	}
	var boolValueOfFn goja.Callable
	if boolCtor := vm.Get("Boolean"); boolCtor != nil && !goja.IsUndefined(boolCtor) {
		if proto := boolCtor.ToObject(vm).Get("prototype"); proto != nil && !goja.IsUndefined(proto) {
			boolValueOfFn, _ = goja.AssertFunction(proto.ToObject(vm).Get("valueOf"))
		}
	}

	defineHardenedProp(jsonObj, "stringify", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		rootVal := call.Argument(0)
		replacerVal := call.Argument(1)
		spaceVal := call.Argument(2)

		var replacerFn goja.Callable
		var propertyList []string
		hasPropertyList := false
		if replacerVal != nil && !goja.IsUndefined(replacerVal) && !goja.IsNull(replacerVal) {
			if fn, ok := goja.AssertFunction(replacerVal); ok {
				replacerFn = fn
			} else if isArrayValue(isArrayFn, replacerVal) {
				hasPropertyList = true
				repObj := replacerVal.ToObject(vm)
				l := toJSLength(repObj.Get("length"))
				maxElems := maxJSElems(maxBytes)
				if l > maxElems {
					throwAllocRangeError(vm, rangeErrorCtor, "JSON.stringify", maxBytes)
				}
				seen := make(map[string]struct{})
				var propBytes int64
				for i := int64(0); i < l; i++ {
					if i&4095 == 0 {
						budget.checkDeadline(vm)
					}
					v := repObj.Get(intKey(i))
					if isJSNullish(v) {
						continue
					}
					var item string
					okItem := false
					if vObj, isObj := v.(*goja.Object); isObj {
						cn := vObj.ClassName()
						if cn == "String" || cn == "Number" {
							item = jsToStringChecked(vm, v)
							okItem = true
						}
					} else {
						switch v.Export().(type) {
						case string, int64, float64, int:
							item = v.String()
							okItem = true
						}
					}
					if okItem {
						if _, dup := seen[item]; !dup {
							propBytes += int64(len(item)) + 16
							if propBytes > maxBytes {
								throwAllocRangeError(vm, rangeErrorCtor, "JSON.stringify", maxBytes)
							}
							seen[item] = struct{}{}
							propertyList = append(propertyList, item)
						}
					}
				}
			}
		}

		gap := ""
		if spaceVal != nil && !goja.IsUndefined(spaceVal) && !goja.IsNull(spaceVal) {
			if spObj, isObj := spaceVal.(*goja.Object); isObj {
				switch spObj.ClassName() {
				case "Number":
					spaceVal = vm.ToValue(spObj.ToFloat())
				case "String":
					spaceVal = vm.ToValue(jsToStringChecked(vm, spObj))
				}
			}
			switch spaceVal.Export().(type) {
			case int64, float64, int:
				n, inf := toJSIntegerOrInfinity(spaceVal)
				if inf > 0 || n > 10 {
					n = 10
				} else if inf < 0 || n < 0 {
					n = 0
				}
				if n > 0 {
					gap = strings.Repeat(" ", int(n))
				}
			case string:
				s := spaceVal.String()
				u16 := utf16.Encode([]rune(s))
				if len(u16) > 10 {
					gap = string(utf16.Decode(u16[:10]))
				} else {
					gap = s
				}
			}
		}

		s := &jsonStringifier{
			vm:              vm,
			budget:          budget,
			rangeErrorCtor:  rangeErrorCtor,
			maxBytes:        maxBytes,
			keysMax:         maxObjectEntriesForBudget(maxBytes, objectKeysCostPerEntry),
			getTAMeta:       lazyTAMetaGetter(budget),
			isArrayFn:       isArrayFn,
			boolValueOfFn:   boolValueOfFn,
			replacerFn:      replacerFn,
			propertyList:    propertyList,
			hasPropertyList: hasPropertyList,
			gap:             gap,
			b:               newBoundedStringBuilder(vm, rangeErrorCtor, "JSON.stringify", maxBytes),
			activeStack:     make(map[*goja.Object]struct{}),
		}

		wrapper := vm.NewObject()
		_ = wrapper.Set("", rootVal)
		if !s.serializeProperty("", wrapper, "") {
			return goja.Undefined()
		}
		return vm.ToValue(s.b.String())
	}))
}

const maxJSONStringifyDepth = 512

type jsonStringifier struct {
	vm              *goja.Runtime
	budget          *vmRegExpBudget
	rangeErrorCtor  goja.Value
	depth           int
	maxBytes        int64
	keysMax         int64
	getTAMeta       func() *typedArrayRuntimeMeta
	isArrayFn       goja.Callable
	boolValueOfFn   goja.Callable
	replacerFn      goja.Callable
	propertyList    []string
	hasPropertyList bool
	gap             string
	b               *boundedStringBuilder
	activeStack     map[*goja.Object]struct{}
	ticks           int64
}

func (s *jsonStringifier) isBigInt(v goja.Value) bool {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return false
	}
	return v.ExportType() == bigIntPtrType
}

func (s *jsonStringifier) writeQuotedString(str string) {
	s.b.writeASCIIByte('"')
	start := 0
	for i := 0; i < len(str); {
		c := str[i]
		if c >= 0x20 && c != '"' && c != '\\' && c < utf8.RuneSelf {
			i++
			continue
		}
		if c >= utf8.RuneSelf {
			_, size := utf8.DecodeRuneInString(str[i:])
			i += size
			continue
		}
		if i > start {
			s.b.writeString(str[start:i])
		}
		switch c {
		case '"':
			s.b.writeString(`\"`)
		case '\\':
			s.b.writeString(`\\`)
		case '\b':
			s.b.writeString(`\b`)
		case '\f':
			s.b.writeString(`\f`)
		case '\n':
			s.b.writeString(`\n`)
		case '\r':
			s.b.writeString(`\r`)
		case '\t':
			s.b.writeString(`\t`)
		default:
			const hex = "0123456789abcdef"
			s.b.writeString(`\u00`)
			s.b.writeASCIIByte(hex[c>>4])
			s.b.writeASCIIByte(hex[c&0x0f])
		}
		i++
		start = i
	}
	if start < len(str) {
		s.b.writeString(str[start:])
	}
	s.b.writeASCIIByte('"')
}

func (s *jsonStringifier) resolveValue(key string, holder *goja.Object) goja.Value {
	val := holder.Get(key)
	if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
		if _, isObj := val.(*goja.Object); isObj || s.isBigInt(val) {
			toJSON := val.ToObject(s.vm).Get("toJSON")
			if toJSONFn, ok := goja.AssertFunction(toJSON); ok {
				res, err := toJSONFn(val, s.vm.ToValue(key))
				if err != nil {
					rethrowGojaErr(s.vm, err)
				}
				val = res
			}
		}
	}
	if s.replacerFn != nil {
		res, err := s.replacerFn(holder, s.vm.ToValue(key), val)
		if err != nil {
			rethrowGojaErr(s.vm, err)
		}
		val = res
	}
	if valObj, isObj := val.(*goja.Object); isObj {
		switch valObj.ClassName() {
		case "Number":
			val = s.vm.ToValue(valObj.ToFloat())
		case "String":
			val = s.vm.ToValue(jsToStringChecked(s.vm, valObj))
		case "Boolean":
			if s.boolValueOfFn != nil {
				res, err := s.boolValueOfFn(valObj)
				if err != nil {
					rethrowGojaErr(s.vm, err)
				}
				val = res
			}
		}
	}
	return val
}

func (s *jsonStringifier) serializeProperty(key string, holder *goja.Object, indent string) bool {
	if s.ticks&1023 == 0 {
		s.budget.checkDeadline(s.vm)
	}
	s.ticks++

	val := s.resolveValue(key, holder)
	return s.serializeResolved(val, indent)
}

func (s *jsonStringifier) serializeResolved(val goja.Value, indent string) bool {
	if val == nil || goja.IsUndefined(val) {
		return false
	}
	if goja.IsNull(val) {
		s.b.writeString("null")
		return true
	}
	if _, isSym := val.(*goja.Symbol); isSym {
		return false
	}
	if _, isFunc := goja.AssertFunction(val); isFunc {
		return false
	}
	if s.isBigInt(val) {
		panic(s.vm.NewTypeError("Do not know how to serialize a BigInt"))
	}
	if valObj, isObj := val.(*goja.Object); isObj {
		if _, active := s.activeStack[valObj]; active {
			panic(s.vm.NewTypeError("Converting circular structure to JSON"))
		}
		if s.depth >= maxJSONStringifyDepth {
			throwAllocRangeError(s.vm, s.rangeErrorCtor, "JSON.stringify", s.maxBytes)
		}
		s.depth++
		defer func() { s.depth-- }()
		s.activeStack[valObj] = struct{}{}
		defer delete(s.activeStack, valObj)

		cn := valObj.ClassName()
		if cn == "Array" || isArrayValue(s.isArrayFn, valObj) {
			s.serializeArray(valObj, indent)
		} else {
			s.serializeObject(valObj, indent)
		}
		return true
	}

	switch exp := val.Export().(type) {
	case bool:
		if exp {
			s.b.writeString("true")
		} else {
			s.b.writeString("false")
		}
		return true
	case string:
		s.writeQuotedString(exp)
		return true
	case int64:
		s.b.writeString(strconv.FormatInt(exp, 10))
		return true
	case float64:
		if math.IsNaN(exp) || math.IsInf(exp, 0) {
			s.b.writeString("null")
		} else if exp == 0 {
			s.b.writeASCIIByte('0')
		} else {
			s.b.writeString(val.String())
		}
		return true
	default:
		// Fallback for any other primitive representation.
		s.b.writeString(val.String())
		return true
	}
}

func (s *jsonStringifier) serializeArray(arr *goja.Object, indent string) {
	l := toJSLength(arr.Get("length"))
	if l == 0 {
		s.b.writeString("[]")
		return
	}
	if l > s.maxBytes {
		throwAllocRangeError(s.vm, s.rangeErrorCtor, "JSON.stringify", s.maxBytes)
	}
	stepback := indent
	nextIndent := indent + s.gap
	s.b.writeASCIIByte('[')
	if s.gap != "" {
		s.b.writeASCIIByte('\n')
	}
	for i := int64(0); i < l; i++ {
		if i > 0 {
			s.b.writeASCIIByte(',')
			if s.gap != "" {
				s.b.writeASCIIByte('\n')
			}
		}
		if s.gap != "" {
			s.b.writeString(nextIndent)
		}
		if !s.serializeProperty(intKey(i), arr, nextIndent) {
			s.b.writeString("null")
		}
	}
	if s.gap != "" {
		s.b.writeASCIIByte('\n')
		s.b.writeString(stepback)
	}
	s.b.writeASCIIByte(']')
}

func (s *jsonStringifier) serializeObject(obj *goja.Object, indent string) {
	var keys []string
	if s.hasPropertyList {
		keys = s.propertyList
	} else {
		precheckIndexableObjectCount(s.vm, s.rangeErrorCtor, s.getTAMeta, s.budget, "JSON.stringify", obj, s.maxBytes, s.keysMax, false)
		s.budget.checkDeadline(s.vm)
		keys = obj.Keys()
		if int64(len(keys)) > s.keysMax {
			throwAllocRangeError(s.vm, s.rangeErrorCtor, "JSON.stringify", s.maxBytes)
		}
	}

	stepback := indent
	nextIndent := indent + s.gap
	wroteAny := false

	for _, k := range keys {
		if s.ticks&1023 == 0 {
			s.budget.checkDeadline(s.vm)
		}
		s.ticks++

		val := s.resolveValue(k, obj)
		if val == nil || goja.IsUndefined(val) {
			continue
		}
		if _, isSym := val.(*goja.Symbol); isSym {
			continue
		}
		if _, isFunc := goja.AssertFunction(val); isFunc {
			continue
		}

		if !wroteAny {
			s.b.writeASCIIByte('{')
			if s.gap != "" {
				s.b.writeASCIIByte('\n')
			}
			wroteAny = true
		} else {
			s.b.writeASCIIByte(',')
			if s.gap != "" {
				s.b.writeASCIIByte('\n')
			}
		}
		if s.gap != "" {
			s.b.writeString(nextIndent)
		}
		s.writeQuotedString(k)
		s.b.writeASCIIByte(':')
		if s.gap != "" {
			s.b.writeASCIIByte(' ')
		}
		s.serializeResolved(val, nextIndent)
	}

	if !wroteAny {
		s.b.writeString("{}")
		return
	}
	if s.gap != "" {
		s.b.writeASCIIByte('\n')
		s.b.writeString(stepback)
	}
	s.b.writeASCIIByte('}')
}

const (
	maxJSONParseDepth      = 512
	jsonParseContainerCost = int64(256)
	jsonParseEntryCost     = int64(32)
)

func wrapJSONParse(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	jsonVal := vm.Get("JSON")
	if jsonVal == nil || goja.IsUndefined(jsonVal) {
		return
	}
	jsonObj := jsonVal.ToObject(vm)
	if _, ok := goja.AssertFunction(jsonObj.Get("parse")); !ok {
		return
	}

	syntaxErrorCtor := vm.Get("SyntaxError")
	var isArrayFn goja.Callable
	if arrCtor := vm.Get("Array"); arrCtor != nil && !goja.IsUndefined(arrCtor) {
		isArrayFn, _ = goja.AssertFunction(arrCtor.ToObject(vm).Get("isArray"))
	}

	defineHardenedProp(jsonObj, "parse", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		src := jsToStringChecked(vm, call.Argument(0))
		if int64(len(src)) > maxBytes {
			throwAllocRangeError(vm, rangeErrorCtor, "JSON.parse", maxBytes)
		}

		dec := json.NewDecoder(strings.NewReader(src))
		dec.UseNumber()

		p := &jsonParser{
			vm:              vm,
			budget:          budget,
			rangeErrorCtor:  rangeErrorCtor,
			syntaxErrorCtor: syntaxErrorCtor,
			isArrayFn:       isArrayFn,
			getTAMeta:       lazyTAMetaGetter(budget),
			dec:             dec,
			maxBytes:        maxBytes,
			keysMax:         maxObjectEntriesForBudget(maxBytes, objectKeysCostPerEntry),
		}

		val, err := p.decodeValue()
		if err != nil {
			if errors.Is(err, io.EOF) {
				throwSyntaxError(vm, syntaxErrorCtor, fmt.Sprintf("Unexpected end of JSON input (%v)", err.Error()))
			}
			throwSyntaxError(vm, syntaxErrorCtor, err.Error())
		}

		if tok, err := dec.Token(); err != io.EOF {
			if err != nil {
				throwSyntaxError(vm, syntaxErrorCtor, err.Error())
			}
			throwSyntaxError(vm, syntaxErrorCtor, fmt.Sprintf("Unexpected token at the end: %v", tok))
		}

		if reviverVal := call.Argument(1); reviverVal != nil && !goja.IsUndefined(reviverVal) && !goja.IsNull(reviverVal) {
			if reviver, ok := goja.AssertFunction(reviverVal); ok {
				root := vm.NewObject()
				_ = root.DefineDataProperty("", val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
				return p.reviveWalk(reviver, root, "")
			}
		}

		return val
	}))
}

type jsonParser struct {
	vm              *goja.Runtime
	budget          *vmRegExpBudget
	rangeErrorCtor  goja.Value
	syntaxErrorCtor goja.Value
	isArrayFn       goja.Callable
	getTAMeta       func() *typedArrayRuntimeMeta
	dec             *json.Decoder
	maxBytes        int64
	keysMax         int64
	allocBytes      int64
	depth           int
	ticks           int64
	reviveDepth     int
	reviveTicks     int64
}

func (p *jsonParser) charge(n int64) {
	p.allocBytes += n
	if p.allocBytes > p.maxBytes {
		throwAllocRangeError(p.vm, p.rangeErrorCtor, "JSON.parse", p.maxBytes)
	}
}

func (p *jsonParser) nextToken() (json.Token, error) {
	if p.ticks&4095 == 0 {
		p.budget.checkDeadline(p.vm)
	}
	p.ticks++
	return p.dec.Token()
}

func (p *jsonParser) decodeValue() (goja.Value, error) {
	tok, err := p.nextToken()
	if err != nil {
		return nil, err
	}
	return p.decodeToken(tok)
}

func (p *jsonParser) decodeToken(tok json.Token) (goja.Value, error) {
	switch tok := tok.(type) {
	case json.Delim:
		switch tok {
		case '{':
			return p.decodeObject()
		case '[':
			return p.decodeArray()
		}
	case nil:
		return goja.Null(), nil
	case string:
		p.charge(int64(len(tok)))
		return p.vm.ToValue(tok), nil
	case json.Number:
		f, err := strconv.ParseFloat(string(tok), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		if f >= -float64(maxJSSafeInt) && f <= float64(maxJSSafeInt) && math.Trunc(f) == f && !(f == 0 && math.Signbit(f)) {
			return p.vm.ToValue(int64(f)), nil
		}
		return p.vm.ToValue(f), nil
	case bool:
		return p.vm.ToValue(tok), nil
	}
	return nil, fmt.Errorf("Unexpected token (%T): %v", tok, tok)
}

func (p *jsonParser) decodeObject() (*goja.Object, error) {
	if p.depth >= maxJSONParseDepth {
		throwRangeError(p.vm, p.rangeErrorCtor, fmt.Sprintf("JSON.parse nesting depth exceeds limit of %d", maxJSONParseDepth))
	}
	p.charge(jsonParseContainerCost)
	p.depth++
	defer func() { p.depth-- }()

	obj := p.vm.NewObject()
	for {
		tok, err := p.nextToken()
		if err != nil {
			return nil, err
		}
		if delim, ok := tok.(json.Delim); ok && delim == '}' {
			break
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("Unexpected token (%T): %v", tok, tok)
		}
		p.charge(jsonParseEntryCost + int64(len(key)))

		val, err := p.decodeValue()
		if err != nil {
			return nil, err
		}
		_ = obj.DefineDataProperty(key, val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	}
	return obj, nil
}

func (p *jsonParser) decodeArray() (*goja.Object, error) {
	if p.depth >= maxJSONParseDepth {
		throwRangeError(p.vm, p.rangeErrorCtor, fmt.Sprintf("JSON.parse nesting depth exceeds limit of %d", maxJSONParseDepth))
	}
	p.charge(jsonParseContainerCost)
	p.depth++
	defer func() { p.depth-- }()

	var elems []any
	for {
		tok, err := p.nextToken()
		if err != nil {
			return nil, err
		}
		if delim, ok := tok.(json.Delim); ok && delim == ']' {
			break
		}
		p.charge(jsonParseEntryCost)

		val, err := p.decodeToken(tok)
		if err != nil {
			return nil, err
		}
		elems = append(elems, val)
	}
	return p.vm.NewArray(elems...), nil
}

func (p *jsonParser) reviveWalk(reviver goja.Callable, holder *goja.Object, name string) goja.Value {
	if p.reviveTicks&4095 == 0 {
		p.budget.checkDeadline(p.vm)
	}
	p.reviveTicks++

	val := holder.Get(name)
	if val == nil {
		val = goja.Undefined()
	}

	if obj, ok := val.(*goja.Object); ok {
		if p.reviveDepth >= maxJSONParseDepth {
			throwRangeError(p.vm, p.rangeErrorCtor, fmt.Sprintf("JSON.parse reviver depth exceeds limit of %d", maxJSONParseDepth))
		}
		p.reviveDepth++
		defer func() { p.reviveDepth-- }()

		if isArrayValue(p.isArrayFn, obj) {
			length := toJSLength(obj.Get("length"))
			if length > maxJSElems(p.maxBytes) {
				throwAllocRangeError(p.vm, p.rangeErrorCtor, "JSON.parse", p.maxBytes)
			}
			for i := int64(0); i < length; i++ {
				elemName := intKey(i)
				newEl := p.reviveWalk(reviver, obj, elemName)
				if newEl == nil || goja.IsUndefined(newEl) {
					_ = obj.Delete(elemName)
				} else {
					_ = obj.DefineDataProperty(elemName, newEl, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
				}
			}
		} else {
			p.budget.checkDeadline(p.vm)
			precheckIndexableObjectCount(p.vm, p.rangeErrorCtor, p.getTAMeta, p.budget, "JSON.parse", obj, p.maxBytes, p.keysMax, false)
			keys := obj.Keys()
			if int64(len(keys)) > p.keysMax {
				throwAllocRangeError(p.vm, p.rangeErrorCtor, "JSON.parse", p.maxBytes)
			}
			for _, k := range keys {
				newVal := p.reviveWalk(reviver, obj, k)
				if newVal == nil || goja.IsUndefined(newVal) {
					_ = obj.Delete(k)
				} else {
					_ = obj.DefineDataProperty(k, newVal, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
				}
			}
		}
	}

	res, err := reviver(holder, p.vm.ToValue(name), val)
	if err != nil {
		rethrowGojaErr(p.vm, err)
	}
	return res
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
			if budget != nil && (name == "BigInt64Array" || name == "BigUint64Array") {
				budget.bigIntTainted = true
			}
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

var (
	uriComponentUnescapedTable = func() [256]bool {
		var t [256]bool
		for _, c := range "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.!~*'()" {
			t[c] = true
		}
		return t
	}()
	uriFullUnescapedTable = func() [256]bool {
		t := uriComponentUnescapedTable
		for _, c := range ";/?:@&=+$,#" {
			t[c] = true
		}
		return t
	}()
	escapeUnescapedTable = func() [256]bool {
		var t [256]bool
		for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789@*_+-./" {
			t[c] = true
		}
		return t
	}()
)

func checkURIEncodedAllocLimit(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	builtin string,
	s string,
	unescaped *[256]bool,
	maxBytes int64,
	budget *vmRegExpBudget,
) {
	var total int64
	var step int
	for i := 0; i < len(s); {
		if step&4095 == 0 {
			budget.checkDeadline(vm)
		}
		step++
		b := s[i]
		if b < utf8.RuneSelf {
			if unescaped[b] {
				total++
			} else {
				total += 3
			}
			i++
		} else {
			_, sz := utf8.DecodeRuneInString(s[i:])
			total += int64(sz) * 3
			i += sz
		}
		if total > maxBytes {
			throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
		}
	}
}

func checkEscapeEncodedAllocLimit(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	s string,
	maxBytes int64,
	budget *vmRegExpBudget,
) {
	var total int64
	var step int
	for i := 0; i < len(s); {
		if step&4095 == 0 {
			budget.checkDeadline(vm)
		}
		step++
		b := s[i]
		if b < utf8.RuneSelf {
			if escapeUnescapedTable[b] {
				total++
			} else {
				total += 3
			}
			i++
		} else {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if r <= 0xFF {
				total += 3
			} else if r <= 0xFFFF {
				total += 6
			} else {
				// Astral code points (> 0xFFFF) encode as two UTF-16 surrogate units (%uXXXX%uXXXX).
				total += 12
			}
			i += sz
		}
		if total > maxBytes {
			throwAllocRangeError(vm, rangeErrorCtor, "escape", maxBytes)
		}
	}
}

func wrapGlobalURIEncodeBuiltins(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	globalObj := vm.GlobalObject()

	wrapURI := func(name string, unescaped *[256]bool) {
		origFn, ok := goja.AssertFunction(globalObj.Get(name))
		if !ok {
			return
		}
		defineHardenedProp(globalObj, name, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			strVal := jsToStringValueChecked(vm, call.Argument(0))
			checkURIEncodedAllocLimit(vm, rangeErrorCtor, name, strVal.String(), unescaped, maxBytes, budget)
			res, err := origFn(goja.Undefined(), strVal)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	wrapURI("encodeURIComponent", &uriComponentUnescapedTable)
	wrapURI("encodeURI", &uriFullUnescapedTable)

	if origEscape, ok := goja.AssertFunction(globalObj.Get("escape")); ok {
		defineHardenedProp(globalObj, "escape", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			strVal := jsToStringValueChecked(vm, call.Argument(0))
			checkEscapeEncodedAllocLimit(vm, rangeErrorCtor, strVal.String(), maxBytes, budget)
			res, err := origEscape(goja.Undefined(), strVal)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}
}

func createBoundedArgList(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	taMeta *typedArrayRuntimeMeta,
	builtin string,
	argObj *goja.Object,
	maxArgs, maxBytes int64,
	budget *vmRegExpBudget,
) []goja.Value {
	if taLen, isTA := taMeta.nativeTypedArrayLength(argObj); isTA && taLen > maxArgs {
		throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
	}

	// Read length once to prevent TOCTOU from mutating getters.
	length := toJSLength(argObj.Get("length"))
	budget.checkDeadline(vm)
	if length > maxArgs {
		throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
	}
	if length == 0 {
		return nil
	}

	args := make([]goja.Value, int(length))
	for i := int64(0); i < length; i++ {
		if i&4095 == 0 {
			budget.checkDeadline(vm)
		}
		v := argObj.Get(intKey(i))
		if v == nil {
			v = goja.Undefined()
		}
		args[i] = v
	}
	return args
}

func wrapFunctionProtoApply(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	getTAMeta func() *typedArrayRuntimeMeta,
	maxBytes int64,
	budget *vmRegExpBudget,
) {
	maxArgs := maxApplyArgs(maxBytes)
	if fnCtor := vm.Get("Function"); fnCtor != nil && !goja.IsUndefined(fnCtor) {
		if fnProtoVal := fnCtor.ToObject(vm).Get("prototype"); fnProtoVal != nil && !goja.IsUndefined(fnProtoVal) {
			fnProto := fnProtoVal.ToObject(vm)
			if origApply, ok := goja.AssertFunction(fnProto.Get("apply")); ok {
				defineHardenedProp(fnProto, "apply", vm.ToValue(func(call goja.FunctionCall) goja.Value {
					fn, isCallable := goja.AssertFunction(call.This)
					if !isCallable {
						panic(vm.NewTypeError("Function.prototype.apply was called on non-callable receiver"))
					}
					if len(call.Arguments) < 2 || isJSNullish(call.Arguments[1]) {
						res, err := origApply(call.This, call.Arguments...)
						if err != nil {
							rethrowGojaErr(vm, err)
						}
						return res
					}
					argObj, isObj := call.Arguments[1].(*goja.Object)
					if !isObj {
						res, err := origApply(call.This, call.Arguments...)
						if err != nil {
							rethrowGojaErr(vm, err)
						}
						return res
					}
					args := createBoundedArgList(vm, rangeErrorCtor, getTAMeta(), "Function.prototype.apply", argObj, maxArgs, maxBytes, budget)
					res, err := fn(call.Argument(0), args...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}))
			}
		}
	}
}

func wrapReflectApplyAndConstruct(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	origReflectConstruct goja.Callable,
	getTAMeta func() *typedArrayRuntimeMeta,
	maxBytes int64,
	budget *vmRegExpBudget,
) {
	maxArgs := maxApplyArgs(maxBytes)
	reflectVal := vm.Get("Reflect")
	if reflectVal == nil || goja.IsUndefined(reflectVal) {
		return
	}
	reflectObj := reflectVal.ToObject(vm)

	if origReflectApply, ok := goja.AssertFunction(reflectObj.Get("apply")); ok {
		defineHardenedProp(reflectObj, "apply", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			targetFn, isCallable := goja.AssertFunction(call.Argument(0))
			if !isCallable || len(call.Arguments) < 3 {
				res, err := origReflectApply(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			argObj, isObj := call.Arguments[2].(*goja.Object)
			if !isObj {
				res, err := origReflectApply(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			args := createBoundedArgList(vm, rangeErrorCtor, getTAMeta(), "Reflect.apply", argObj, maxArgs, maxBytes, budget)
			res, err := targetFn(call.Argument(1), args...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	if origReflectConstruct != nil {
		defineHardenedProp(reflectObj, "construct", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if _, isCtor := goja.AssertConstructor(call.Argument(0)); !isCtor {
				res, err := origReflectConstruct(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			hasNewTarget := len(call.Arguments) >= 3
			if hasNewTarget {
				if _, isNewTargetCtor := goja.AssertConstructor(call.Arguments[2]); !isNewTargetCtor {
					res, err := origReflectConstruct(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
			}
			if len(call.Arguments) < 2 {
				res, err := origReflectConstruct(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			argObj, isObj := call.Arguments[1].(*goja.Object)
			if !isObj {
				res, err := origReflectConstruct(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			args := createBoundedArgList(vm, rangeErrorCtor, getTAMeta(), "Reflect.construct", argObj, maxArgs, maxBytes, budget)
			if !hasNewTarget {
				obj, err := vm.New(call.Arguments[0], args...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return obj
			}
			anyArgs := make([]any, len(args))
			for i, a := range args {
				anyArgs[i] = a
			}
			res, err := origReflectConstruct(goja.Undefined(), call.Arguments[0], vm.NewArray(anyArgs...), call.Arguments[2])
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}
}

func wrapStringStaticConstructors(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	strVal := vm.Get("String")
	if strVal == nil || goja.IsUndefined(strVal) {
		return
	}
	strCtor := strVal.ToObject(vm)

	if origFromCharCode, ok := goja.AssertFunction(strCtor.Get("fromCharCode")); ok {
		defineHardenedProp(strCtor, "fromCharCode", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			n := int64(len(call.Arguments))
			if n > maxBytes {
				throwAllocRangeError(vm, rangeErrorCtor, "String.fromCharCode", maxBytes)
			}
			if n <= maxBytes/3 {
				res, err := origFromCharCode(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}

			coerced := make([]goja.Value, len(call.Arguments))
			var totalUTF8 int64
			var prevHighSurrogate bool
			for i, arg := range call.Arguments {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				u := uint16(toJSUint32(arg))
				if u >= 0x80 && n*2 > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, "String.fromCharCode", maxBytes)
				}
				switch {
				case u < 0x80:
					totalUTF8++
					prevHighSurrogate = false
				case u < 0x800:
					totalUTF8 += 2
					prevHighSurrogate = false
				case prevHighSurrogate && u >= 0xDC00 && u <= 0xDFFF:
					// Valid surrogate pair encodes to 4 UTF-8 bytes total (3 already counted for high surrogate).
					totalUTF8++
					prevHighSurrogate = false
				default:
					totalUTF8 += 3
					prevHighSurrogate = u >= 0xD800 && u <= 0xDBFF
				}
				if totalUTF8 > maxBytes {
					throwAllocRangeError(vm, rangeErrorCtor, "String.fromCharCode", maxBytes)
				}
				coerced[i] = vm.ToValue(int64(u))
			}
			res, err := origFromCharCode(call.This, coerced...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	if origFromCodePoint, ok := goja.AssertFunction(strCtor.Get("fromCodePoint")); ok {
		defineHardenedProp(strCtor, "fromCodePoint", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			n := int64(len(call.Arguments))
			if n > maxBytes {
				throwAllocRangeError(vm, rangeErrorCtor, "String.fromCodePoint", maxBytes)
			}
			if n <= maxBytes/4 {
				res, err := origFromCodePoint(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}

			coerced := make([]goja.Value, len(call.Arguments))
			var totalUTF8 int64
			var totalUTF16 int64
			var nonASCII bool
			for i, arg := range call.Arguments {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				f := arg.ToFloat()
				if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 0x10FFFF || math.Trunc(f) != f {
					res, err := origFromCodePoint(call.This, vm.ToValue(f))
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				cp := rune(f)
				switch {
				case cp < 0x80:
					totalUTF8++
					totalUTF16++
				case cp < 0x800:
					nonASCII = true
					totalUTF8 += 2
					totalUTF16++
				case cp <= 0xFFFF:
					nonASCII = true
					totalUTF8 += 3
					totalUTF16++
				default:
					nonASCII = true
					totalUTF8 += 4
					totalUTF16 += 2
				}
				rem := n - int64(i) - 1
				if totalUTF8 > maxBytes || (nonASCII && (totalUTF16+rem)*2 > maxBytes) {
					throwAllocRangeError(vm, rangeErrorCtor, "String.fromCodePoint", maxBytes)
				}
				coerced[i] = vm.ToValue(int64(cp))
			}
			res, err := origFromCodePoint(call.This, coerced...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	if origRaw, ok := goja.AssertFunction(strCtor.Get("raw")); ok {
		maxSegs := min(maxBytes, max(int64(1024), maxJSElems(maxBytes)))
		defineHardenedProp(strCtor, "raw", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origRaw(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			cooked := call.Arguments[0].ToObject(vm)
			rawVal := cooked.Get("raw")
			if isJSNullish(rawVal) {
				panic(vm.NewTypeError("Cannot convert undefined or null to object"))
			}
			raw := rawVal.ToObject(vm)
			literalSegments := toJSLength(raw.Get("length"))
			if literalSegments <= 0 {
				return vm.ToValue("")
			}
			if literalSegments > maxSegs {
				throwAllocRangeError(vm, rangeErrorCtor, "String.raw", maxBytes)
			}
			b := newBoundedStringBuilder(vm, rangeErrorCtor, "String.raw", maxBytes)
			numSubs := int64(len(call.Arguments) - 1)
			for nextIndex := int64(0); ; nextIndex++ {
				if nextIndex&4095 == 0 {
					budget.checkDeadline(vm)
				}
				seg := raw.Get(intKey(nextIndex))
				if seg == nil {
					seg = goja.Undefined()
				}
				b.writeString(jsToStringChecked(vm, seg))
				if nextIndex+1 == literalSegments {
					return vm.ToValue(b.String())
				}
				if nextIndex < numSubs {
					sub := call.Arguments[nextIndex+1]
					if sub == nil {
						sub = goja.Undefined()
					}
					b.writeString(jsToStringChecked(vm, sub))
				}
			}
		}))
	}
}

func wrapBoundedIteratorObject(
	vm *goja.Runtime,
	iterVal goja.Value,
	iterProto *goja.Object,
	rangeErrorCtor goja.Value,
	builtin string,
	maxElems, maxBytes int64,
	budget *vmRegExpBudget,
) goja.Value {
	iterObj, ok := iterVal.(*goja.Object)
	if !ok {
		panic(vm.NewTypeError("Result of the Symbol.iterator method is not an object"))
	}
	origNext, ok := goja.AssertFunction(iterObj.Get("next"))
	if !ok {
		panic(vm.NewTypeError("iterator.next is not a function"))
	}
	wrapper := vm.NewObject()
	if iterProto != nil {
		_ = wrapper.SetPrototype(iterProto)
	}
	var count int64
	defineHardenedProp(wrapper, "next", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if recv, ok := call.This.(*goja.Object); !ok || recv != wrapper {
			panic(vm.NewTypeError("Method Iterator.prototype.next called on incompatible receiver"))
		}
		if count&4095 == 0 {
			budget.checkDeadline(vm)
		}
		res, err := origNext(iterObj, call.Arguments...)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		resObj, isObj := res.(*goja.Object)
		if !isObj {
			return res
		}
		doneVal := resObj.Get("done")
		if doneVal != nil && doneVal.ToBoolean() {
			return res
		}
		if count >= maxElems {
			closeJSIterator(vm, iterObj)
			throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
		}
		count++
		return res
	}))
	return wrapper
}

func wrapIteratorFactoryMethod(
	vm *goja.Runtime,
	origFn goja.Callable,
	iterProto *goja.Object,
	rangeErrorCtor goja.Value,
	builtin string,
	maxElems, maxBytes int64,
	budget *vmRegExpBudget,
) goja.Value {
	return vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if isJSNullish(call.This) {
			res, err := origFn(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}
		iterVal, err := origFn(call.This, call.Arguments...)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return wrapBoundedIteratorObject(vm, iterVal, iterProto, rangeErrorCtor, builtin, maxElems, maxBytes, budget)
	})
}

func wrapArrayProtoIterators(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	arrCtor := vm.Get("Array")
	if arrCtor == nil || goja.IsUndefined(arrCtor) {
		return
	}
	arrProtoVal := arrCtor.ToObject(vm).Get("prototype")
	if arrProtoVal == nil || goja.IsUndefined(arrProtoVal) {
		return
	}
	arrProto := arrProtoVal.ToObject(vm)
	maxElems := maxJSElems(maxBytes)

	var arrIterProto *goja.Object
	origValues, hasValues := goja.AssertFunction(arrProto.Get("values"))
	if hasValues {
		if sample, err := origValues(vm.NewArray()); err == nil {
			if sampleObj, ok := sample.(*goja.Object); ok {
				arrIterProto = sampleObj.Prototype()
			}
		}
		wrappedValuesVal := wrapIteratorFactoryMethod(vm, origValues, arrIterProto, rangeErrorCtor, "ArrayIterator", maxElems, maxBytes, budget)
		defineHardenedProp(arrProto, "values", wrappedValuesVal)
		_ = arrProto.DefineDataPropertySymbol(goja.SymIterator, wrappedValuesVal, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		if budget != nil {
			budget.origArrayIterObj, _ = wrappedValuesVal.(*goja.Object)
		}
	}
	if origKeys, ok := goja.AssertFunction(arrProto.Get("keys")); ok {
		defineHardenedProp(arrProto, "keys", wrapIteratorFactoryMethod(vm, origKeys, arrIterProto, rangeErrorCtor, "ArrayIterator", maxElems, maxBytes, budget))
	}
	if origEntries, ok := goja.AssertFunction(arrProto.Get("entries")); ok {
		defineHardenedProp(arrProto, "entries", wrapIteratorFactoryMethod(vm, origEntries, arrIterProto, rangeErrorCtor, "ArrayIterator", maxElems, maxBytes, budget))
	}
}

func wrapStringProtoIterator(vm *goja.Runtime, rangeErrorCtor goja.Value, maxBytes int64, budget *vmRegExpBudget) {
	strCtor := vm.Get("String")
	if strCtor == nil || goja.IsUndefined(strCtor) {
		return
	}
	strProtoVal := strCtor.ToObject(vm).Get("prototype")
	if strProtoVal == nil || goja.IsUndefined(strProtoVal) {
		return
	}
	strProto := strProtoVal.ToObject(vm)
	origIter, ok := goja.AssertFunction(strProto.GetSymbol(goja.SymIterator))
	if !ok {
		return
	}
	var strIterProto *goja.Object
	if sample, err := origIter(vm.ToValue("")); err == nil {
		if sampleObj, ok := sample.(*goja.Object); ok {
			strIterProto = sampleObj.Prototype()
		}
	}
	maxElems := maxJSElems(maxBytes)
	wrapped := wrapIteratorFactoryMethod(vm, origIter, strIterProto, rangeErrorCtor, "StringIterator", maxElems, maxBytes, budget)
	_ = strProto.DefineDataPropertySymbol(goja.SymIterator, wrapped, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
}

func wrapTypedArrayProtoIterators(vm *goja.Runtime, rangeErrorCtor goja.Value, taMeta *typedArrayRuntimeMeta, maxBytes int64, budget *vmRegExpBudget) {
	u8Val := vm.Get("Uint8Array")
	if u8Val == nil || goja.IsUndefined(u8Val) {
		return
	}
	u8ProtoVal := u8Val.ToObject(vm).Get("prototype")
	if u8ProtoVal == nil || goja.IsUndefined(u8ProtoVal) {
		return
	}
	taProto := u8ProtoVal.ToObject(vm).Prototype()
	if taProto == nil {
		return
	}
	maxElems := maxJSElems(maxBytes)

	var arrIterProto *goja.Object
	if origValues, ok := goja.AssertFunction(taProto.Get("values")); ok {
		if emptyU8, err := vm.New(u8Val, vm.ToValue(0)); err == nil && emptyU8 != nil {
			if sample, err := origValues(emptyU8); err == nil {
				if sampleObj, ok := sample.(*goja.Object); ok {
					arrIterProto = sampleObj.Prototype()
				}
			}
		}
		wrappedValuesVal := wrapIteratorFactoryMethod(vm, origValues, arrIterProto, rangeErrorCtor, "TypedArrayIterator", maxElems, maxBytes, budget)
		defineHardenedProp(taProto, "values", wrappedValuesVal)
		_ = taProto.DefineDataPropertySymbol(goja.SymIterator, wrappedValuesVal, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
		if taMeta != nil {
			taMeta.origIterObj, _ = wrappedValuesVal.(*goja.Object)
		}
	}
	if origKeys, ok := goja.AssertFunction(taProto.Get("keys")); ok {
		defineHardenedProp(taProto, "keys", wrapIteratorFactoryMethod(vm, origKeys, arrIterProto, rangeErrorCtor, "TypedArrayIterator", maxElems, maxBytes, budget))
	}
	if origEntries, ok := goja.AssertFunction(taProto.Get("entries")); ok {
		defineHardenedProp(taProto, "entries", wrapIteratorFactoryMethod(vm, origEntries, arrIterProto, rangeErrorCtor, "TypedArrayIterator", maxElems, maxBytes, budget))
	}
}

func newPreMaterializedIterable(vm *goja.Runtime, values []goja.Value, budget *vmRegExpBudget) *goja.Object {
	iterObj := vm.NewObject()
	_ = iterObj.SetPrototype(nil)
	idx := 0
	defineHardenedProp(iterObj, "next", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if idx&4095 == 0 {
			budget.checkDeadline(vm)
		}
		res := vm.NewObject()
		if idx >= len(values) {
			_ = res.Set("done", true)
			_ = res.Set("value", goja.Undefined())
			return res
		}
		_ = res.Set("done", false)
		_ = res.Set("value", values[idx])
		idx++
		return res
	}))
	iterable := vm.NewObject()
	_ = iterable.SetPrototype(nil)
	_ = iterable.DefineDataPropertySymbol(goja.SymIterator, vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return iterObj
	}), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	return iterable
}

// installCollectionAllocLimits wraps native iterable consumers (Set, Map, WeakSet,
// WeakMap, Promise combinators, and Object.fromEntries) with bounded iterable
// materialization on demand.
func isBoundedPlainArrayIterable(srcObj, iterObj, origArrayIterObj *goja.Object, maxElems int64) (int64, bool) {
	if srcObj == nil || origArrayIterObj == nil || iterObj != origArrayIterObj || srcObj.ClassName() != "Array" {
		return 0, false
	}
	fastMax := min(maxElems, nativeArrayFastPathMaxLen)
	length := toJSLength(srcObj.Get("length"))
	if length > fastMax {
		return 0, false
	}
	return length, true
}

func installCollectionAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	reflectConstruct := budget.ensureReflectConstruct(vm)
	maxElems := maxJSElems(maxBytes)

	var origArrayIterObj *goja.Object
	if budget != nil && budget.origArrayIterObj != nil {
		origArrayIterObj = budget.origArrayIterObj
	} else if arrCtor := vm.Get("Array"); arrCtor != nil && !goja.IsUndefined(arrCtor) {
		if arrProtoVal := arrCtor.ToObject(vm).Get("prototype"); arrProtoVal != nil && !goja.IsUndefined(arrProtoVal) {
			if iterVal := arrProtoVal.ToObject(vm).GetSymbol(goja.SymIterator); iterVal != nil {
				origArrayIterObj, _ = iterVal.(*goja.Object)
			}
		}
	}

	wrapCollectionCtor := func(name, adderName string, isEntryPair bool) {
		origVal := vm.Get(name)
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
				if len(argumentsList) == 0 || isJSNullish(argumentsList[0]) {
					return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, argumentsList)
				}
				srcObj := argumentsList[0].ToObject(vm)
				iterFn, iterObj := getJSIteratorMethod(vm, srcObj)
				if _, ok := isBoundedPlainArrayIterable(srcObj, iterObj, origArrayIterObj, maxElems); ok {
					budget.checkDeadline(vm)
					return constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, argumentsList)
				}
				inst := constructWithTarget(vm, reflectConstruct, target, proxyObj, newTarget, nil)
				adderVal := inst.Get(adderName)
				adderFn, ok := goja.AssertFunction(adderVal)
				if !ok {
					panic(vm.NewTypeError("%s.%s is not a function", name, adderName))
				}
				if iterFn == nil {
					panic(vm.NewTypeError("object is not iterable"))
				}
				values := materializeBoundedIterable(vm, rangeErrorCtor, name, srcObj, iterFn, maxElems, maxBytes, budget)
				for i, item := range values {
					if i&4095 == 0 {
						budget.checkDeadline(vm)
					}
					if isEntryPair {
						itemObj, isObj := item.(*goja.Object)
						if !isObj {
							panic(vm.NewTypeError("Iterator value %s is not an entry object", safeJSValueDesc(item)))
						}
						k := itemObj.Get("0")
						if k == nil {
							k = goja.Undefined()
						}
						v := itemObj.Get("1")
						if v == nil {
							v = goja.Undefined()
						}
						if _, err := adderFn(inst, k, v); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else {
						if item == nil {
							item = goja.Undefined()
						}
						if _, err := adderFn(inst, item); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
				}
				return inst
			},
		})
		proxyVal := vm.ToValue(proxy)
		proxyObj = proxyVal.ToObject(vm)
		defineHardenedProp(vm.GlobalObject(), name, proxyVal)
		if protoVal := origObj.Get("prototype"); protoVal != nil && !goja.IsUndefined(protoVal) {
			defineHardenedProp(protoVal.ToObject(vm), "constructor", proxyVal)
		}
	}

	wrapCollectionCtor("Set", "add", false)
	wrapCollectionCtor("WeakSet", "add", false)
	wrapCollectionCtor("Map", "set", true)
	wrapCollectionCtor("WeakMap", "set", true)

	if promiseVal := vm.Get("Promise"); promiseVal != nil && !goja.IsUndefined(promiseVal) {
		promiseObj := promiseVal.ToObject(vm)
		origReject, _ := goja.AssertFunction(promiseObj.Get("reject"))
		wrapCombinator := func(name string) {
			origFn, ok := goja.AssertFunction(promiseObj.Get(name))
			if !ok {
				return
			}
			builtinName := "Promise." + name
			defineHardenedProp(promiseObj, name, vm.ToValue(func(call goja.FunctionCall) goja.Value {
				if isJSNullish(call.This) {
					res, err := origFn(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				var iterable *goja.Object
				err := tryGoja(vm, func() {
					arg := call.Argument(0)
					if isJSNullish(arg) {
						panic(vm.NewTypeError("object is not iterable"))
					}
					srcObj := arg.ToObject(vm)
					iterFn, iterObj := getJSIteratorMethod(vm, srcObj)
					if iterFn == nil {
						panic(vm.NewTypeError("object is not iterable"))
					}
					if _, ok := isBoundedPlainArrayIterable(srcObj, iterObj, origArrayIterObj, maxElems); ok {
						budget.checkDeadline(vm)
						iterable = srcObj
						return
					}
					values := materializeBoundedIterable(vm, rangeErrorCtor, builtinName, srcObj, iterFn, maxElems, maxBytes, budget)
					iterable = newPreMaterializedIterable(vm, values, budget)
				})
				if err != nil {
					if intr, ok := err.(*goja.InterruptedError); ok {
						panic(intr)
					}
					var reason goja.Value
					if ex, ok := err.(*goja.Exception); ok {
						reason = ex.Value()
					} else {
						reason = vm.NewGoError(err)
					}
					if cObj, ok := call.This.(*goja.Object); ok {
						if rejectFn, ok := goja.AssertFunction(cObj.Get("reject")); ok {
							if res, rErr := rejectFn(cObj, reason); rErr == nil {
								return res
							}
						}
					}
					if origReject != nil {
						if res, rErr := origReject(promiseObj, reason); rErr == nil {
							return res
						}
					}
					rethrowGojaErr(vm, err)
				}
				res, callErr := origFn(call.This, iterable)
				if callErr != nil {
					rethrowGojaErr(vm, callErr)
				}
				return res
			}))
		}
		wrapCombinator("all")
		wrapCombinator("allSettled")
		wrapCombinator("race")
		wrapCombinator("any")
	}

	if objVal := vm.Get("Object"); objVal != nil && !goja.IsUndefined(objVal) {
		objCtor := objVal.ToObject(vm)
		if origFromEntries, ok := goja.AssertFunction(objCtor.Get("fromEntries")); ok {
			defineHardenedProp(objCtor, "fromEntries", vm.ToValue(func(call goja.FunctionCall) goja.Value {
				if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
					res, err := origFromEntries(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				srcObj := call.Arguments[0].ToObject(vm)
				iterFn, iterObj := getJSIteratorMethod(vm, srcObj)
				if iterFn == nil {
					panic(vm.NewTypeError("object is not iterable"))
				}
				if length, ok := isBoundedPlainArrayIterable(srcObj, iterObj, origArrayIterObj, maxElems); ok {
					budget.checkDeadline(vm)
					res := vm.NewObject()
					defineEntry := func(item goja.Value) {
						itemObj, isObj := item.(*goja.Object)
						if !isObj {
							panic(vm.NewTypeError("Iterator value %s is not an entry object", safeJSValueDesc(item)))
						}
						keyVal := itemObj.Get("0")
						if keyVal == nil {
							keyVal = goja.Undefined()
						}
						val := itemObj.Get("1")
						if val == nil {
							val = goja.Undefined()
						}
						if sym, isSym := keyVal.(*goja.Symbol); isSym {
							_ = res.DefineDataPropertySymbol(sym, val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
							return
						}
						if s, isStr := isPrimitiveString(keyVal); isStr {
							_ = res.DefineDataProperty(s, val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
							return
						}
						if _, isKeyObj := keyVal.(*goja.Object); isKeyObj {
							prim := jsToPrimitive(vm, keyVal, "string")
							if sym, isSym := prim.(*goja.Symbol); isSym {
								_ = res.DefineDataPropertySymbol(sym, val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
								return
							}
							_ = res.DefineDataProperty(prim.String(), val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
							return
						}
						_ = res.DefineDataProperty(keyVal.String(), val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
					}
					var k int64
					for k = 0; k < length; k++ {
						defineEntry(srcObj.Get(intKey(k)))
					}
					for k < toJSLength(srcObj.Get("length")) {
						if k&4095 == 0 {
							budget.checkDeadline(vm)
						}
						if k >= maxElems {
							throwAllocRangeError(vm, rangeErrorCtor, "Object.fromEntries", maxBytes)
						}
						defineEntry(srcObj.Get(intKey(k)))
						k++
					}
					return res
				}
				values := materializeBoundedIterable(vm, rangeErrorCtor, "Object.fromEntries", srcObj, iterFn, maxElems, maxBytes, budget)
				res, err := origFromEntries(call.This, newPreMaterializedIterable(vm, values, budget))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}))
		}
	}
}

func maxObjectEntriesForBudget(maxBytes, costPerEntry int64) int64 {
	if costPerEntry <= 0 {
		costPerEntry = objectKeysCostPerEntry
	}
	n := maxBytes / costPerEntry
	if n < 1 {
		return 1
	}
	return n
}

func isTypedArrayExportType(t reflect.Type) bool {
	switch t {
	case gojaBytesSliceType,
		gojaInt8SliceType,
		gojaUint16SliceType,
		gojaInt16SliceType,
		gojaUint32SliceType,
		gojaInt32SliceType,
		gojaFloat32SliceType,
		gojaFloat64SliceType,
		gojaInt64SliceType,
		gojaUint64SliceType:
		return true
	default:
		return false
	}
}

func isProxyObject(obj *goja.Object) bool {
	return obj != nil && obj.ExportType() == gojaProxyType
}

func isTrackedIndexableProxyTarget(budget *vmRegExpBudget, target *goja.Object) bool {
	if target == nil {
		return false
	}
	if isTypedArrayExportType(target.ExportType()) || target.ClassName() == "String" {
		return true
	}
	if budget != nil && budget.proxyTargets != nil {
		_, ok := budget.proxyTargets[target]
		return ok
	}
	return false
}

func recordProxyTarget(vm *goja.Runtime, budget *vmRegExpBudget, rangeErrorCtor goja.Value, maxBytes int64, proxyObj, targetObj, handlerObj *goja.Object) {
	if budget == nil || proxyObj == nil || !isTrackedIndexableProxyTarget(budget, targetObj) {
		return
	}
	if len(budget.proxyTargets) >= maxTrackedProxyTargets {
		throwAllocRangeError(vm, rangeErrorCtor, "Proxy", maxBytes)
	}
	if budget.proxyTargets == nil {
		budget.proxyTargets = make(map[*goja.Object]proxyTargetMeta)
	}
	budget.proxyTargets[proxyObj] = proxyTargetMeta{
		target:  targetObj,
		handler: handlerObj,
	}
}

func installProxyTrackingLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 || budget == nil || budget.proxyWrapped {
		return
	}
	proxyVal := vm.Get("Proxy")
	if proxyVal == nil || goja.IsUndefined(proxyVal) {
		return
	}
	origProxyObj := proxyVal.ToObject(vm)
	origProxyFn, _ := goja.AssertFunction(proxyVal)
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)

	if origRevocable, ok := goja.AssertFunction(origProxyObj.Get("revocable")); ok {
		defineHardenedProp(origProxyObj, "revocable", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			args := call.Arguments
			if budget.proxyWrapHandler != nil && len(args) >= 2 {
				h := budget.proxyWrapHandler(args[0], args[1])
				if h != args[1] {
					args = make([]goja.Value, len(call.Arguments))
					copy(args, call.Arguments)
					args[1] = h
				}
			}
			res, err := origRevocable(call.This, args...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			resObj, ok := res.(*goja.Object)
			if !ok || len(call.Arguments) < 1 {
				return res
			}
			pObj, _ := resObj.Get("proxy").(*goja.Object)
			if budget.proxyRecordGlobal != nil && pObj != nil {
				budget.proxyRecordGlobal(call.Arguments[0], pObj)
			}
			if len(call.Arguments) < 2 {
				return res
			}
			targetObj, ok1 := call.Arguments[0].(*goja.Object)
			handlerObj, ok2 := call.Arguments[1].(*goja.Object)
			if !ok1 || !ok2 || !isTrackedIndexableProxyTarget(budget, targetObj) {
				return res
			}
			origRevokeFn, hasRevoke := goja.AssertFunction(resObj.Get("revoke"))
			recordProxyTarget(vm, budget, rangeErrorCtor, maxBytes, pObj, targetObj, handlerObj)
			if hasRevoke && pObj != nil {
				_ = resObj.Set("revoke", vm.ToValue(func(rc goja.FunctionCall) goja.Value {
					delete(budget.proxyTargets, pObj)
					rVal, rErr := origRevokeFn(rc.This, rc.Arguments...)
					if rErr != nil {
						rethrowGojaErr(vm, rErr)
					}
					return rVal
				}))
			}
			return res
		}))
	}

	wrappedProxy := vm.NewProxy(origProxyObj, &goja.ProxyTrapConfig{
		Apply: func(target *goja.Object, thisArg goja.Value, argumentsList []goja.Value) goja.Value {
			if origProxyFn == nil {
				panic(vm.NewTypeError("Constructor Proxy requires 'new'"))
			}
			res, err := origProxyFn(thisArg, argumentsList...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		},
		Construct: func(target *goja.Object, argumentsList []goja.Value, newTarget *goja.Object) *goja.Object {
			args := argumentsList
			if budget.proxyWrapHandler != nil && len(args) >= 2 {
				h := budget.proxyWrapHandler(args[0], args[1])
				if h != args[1] {
					args = make([]goja.Value, len(argumentsList))
					copy(args, argumentsList)
					args[1] = h
				}
			}
			pObj, err := vm.New(origProxyObj, args...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			if budget.proxyRecordGlobal != nil && len(argumentsList) >= 1 && pObj != nil {
				budget.proxyRecordGlobal(argumentsList[0], pObj)
			}
			if len(argumentsList) >= 2 {
				targetObj, ok1 := argumentsList[0].(*goja.Object)
				handlerObj, ok2 := argumentsList[1].(*goja.Object)
				if ok1 && ok2 {
					recordProxyTarget(vm, budget, rangeErrorCtor, maxBytes, pObj, targetObj, handlerObj)
				}
			}
			return pObj
		},
	})
	defineHardenedProp(vm.GlobalObject(), "Proxy", vm.ToValue(wrappedProxy))
	budget.proxyWrapped = true
}

// precheckIndexableObjectCount performs an O(1) fast-path length pre-check for
// indexable targets (primitive strings, boxed String objects, TypedArrays, and
// tracked Proxy chains wrapping them) before delegating to native Goja
// enumeration or copy loops.
func precheckIndexableObjectCount(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	getTAMeta func() *typedArrayRuntimeMeta,
	budget *vmRegExpBudget,
	builtin string,
	arg goja.Value,
	maxBytes int64,
	remainingCount int64,
	includeNonEnum bool,
) (int64, bool) {
	extra := int64(0)
	if includeNonEnum {
		extra = 1
	}
	if s, isStr := isPrimitiveString(arg); isStr {
		// Fast O(1) check: UTF-16 code unit count is always <= UTF-8 byte length.
		if int64(len(s))+extra > remainingCount {
			utf16Len, _ := stringUTF16Stats(s)
			if utf16Len+extra > remainingCount {
				throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
			}
			return utf16Len + extra, true
		}
		utf16Len, _ := stringUTF16Stats(s)
		return utf16Len + extra, true
	}

	obj, isObj := arg.(*goja.Object)
	if !isObj {
		return 0, false
	}

	cur := obj
	sawOwnKeysTrap := false
	if budget != nil && len(budget.proxyTargets) > 0 {
		for hops := 0; ; hops++ {
			if hops&15 == 0 {
				budget.checkDeadline(vm)
			}
			meta, tracked := budget.proxyTargets[cur]
			if !tracked {
				break
			}
			if hops >= maxProxyUnwrapDepth {
				throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
			}
			if !sawOwnKeysTrap && meta.handler != nil {
				ownKeysTrap := meta.handler.Get("ownKeys")
				if ownKeysTrap != nil && !goja.IsUndefined(ownKeysTrap) && !goja.IsNull(ownKeysTrap) {
					sawOwnKeysTrap = true
				}
			}
			if meta.target == nil {
				return 0, false
			}
			cur = meta.target
		}
	}

	if taMeta := getTAMeta(); taMeta != nil {
		if n, isTA := taMeta.nativeTypedArrayLength(cur); isTA {
			if n > remainingCount {
				throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
			}
			if sawOwnKeysTrap {
				return 0, false
			}
			return n, true
		}
	} else if isTypedArrayExportType(cur.ExportType()) {
		n := toJSLength(cur.Get("length"))
		if n > remainingCount {
			throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
		}
		if sawOwnKeysTrap {
			return 0, false
		}
		return n, true
	}

	if cur.ClassName() == "String" {
		n := toJSLength(cur.Get("length"))
		if n+extra > remainingCount {
			throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
		}
		if sawOwnKeysTrap {
			return 0, false
		}
		return n + extra, true
	}

	return 0, false
}

func filterBigIntHelperFromKeysArray(vm *goja.Runtime, res goja.Value, helperName string, budget *vmRegExpBudget) goja.Value {
	if helperName == "" {
		return res
	}
	arrObj, ok := res.(*goja.Object)
	if !ok {
		return res
	}
	l := toJSLength(arrObj.Get("length"))
	var out []any
	filtered := false
	for i := int64(0); i < l; i++ {
		if i&4095 == 0 {
			budget.checkDeadline(vm)
		}
		v := arrObj.Get(intKey(i))
		if s, isStr := isPrimitiveString(v); isStr && s == helperName {
			filtered = true
			continue
		}
		out = append(out, v)
	}
	if !filtered {
		return res
	}
	return vm.NewArray(out...)
}

// installObjectIntrospectionLimits wraps Object.keys, Object.values,
// Object.entries, Object.getOwnPropertyNames, Object.getOwnPropertyDescriptors,
// and Object.assign with O(1) indexable pre-checks, bounded entry counts,
// periodic deadline checks, and BigInt helper hiding without eagerly
// materializing Reflect.
// copyEnumerableDataProps copies own enumerable string and symbol properties
// from source into target using CreateDataProperty semantics while enforcing
// O(1) indexable pre-checks, assignMax, and periodic deadline checks.
func copyEnumerableDataProps(
	vm *goja.Runtime,
	rangeErrorCtor goja.Value,
	getTAMeta func() *typedArrayRuntimeMeta,
	budget *vmRegExpBudget,
	origOwnKeys goja.Callable,
	origGetOwnPropDesc goja.Callable,
	maxBytes int64,
	assignMax int64,
	opName string,
	target *goja.Object,
	source goja.Value,
	exclStr map[string]bool,
	exclSym map[*goja.Symbol]bool,
	copied *int64,
) {
	budget.checkDeadline(vm)
	if isJSNullish(source) {
		return
	}
	remaining := assignMax - *copied
	if remaining < 0 {
		throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
	}
	exclStrLen := int64(len(exclStr))
	exclSymLen := int64(len(exclSym))
	if _, isStr := isPrimitiveString(source); isStr {
		count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, opName, source, maxBytes, remaining+exclStrLen, false)
		if count == 0 {
			return
		}
		srcObj := source.ToObject(vm)
		for i := int64(0); i < count; i++ {
			if i&1023 == 0 {
				budget.checkDeadline(vm)
			}
			k := intKey(i)
			if exclStr[k] {
				continue
			}
			if *copied >= assignMax {
				throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
			}
			*copied++
			if err := target.DefineDataProperty(k, srcObj.Get(k), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				rethrowGojaErr(vm, err)
			}
		}
		return
	}
	srcObj, isObj := source.(*goja.Object)
	if !isObj || srcObj == nil {
		return
	}
	precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, opName, srcObj, maxBytes, remaining+exclStrLen+exclSymLen, false)
	if !isProxyObject(srcObj) {
		keys := srcObj.Keys()
		if int64(len(keys)) > remaining+exclStrLen {
			throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
		}
		for i, k := range keys {
			if i&1023 == 0 {
				budget.checkDeadline(vm)
			}
			if exclStr[k] {
				continue
			}
			if *copied >= assignMax {
				throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
			}
			*copied++
			if err := target.DefineDataProperty(k, srcObj.Get(k), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				rethrowGojaErr(vm, err)
			}
		}
		syms := srcObj.Symbols()
		for i, sym := range syms {
			if i&1023 == 0 {
				budget.checkDeadline(vm)
			}
			if exclSym[sym] {
				continue
			}
			if origGetOwnPropDesc != nil {
				desc, dErr := origGetOwnPropDesc(goja.Undefined(), srcObj, sym)
				if dErr != nil {
					rethrowGojaErr(vm, dErr)
				}
				if desc == nil || goja.IsUndefined(desc) || !desc.ToObject(vm).Get("enumerable").ToBoolean() {
					continue
				}
			}
			if *copied >= assignMax {
				throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
			}
			*copied++
			if err := target.DefineDataPropertySymbol(sym, srcObj.GetSymbol(sym), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				rethrowGojaErr(vm, err)
			}
		}
		return
	}
	if origOwnKeys == nil {
		origOwnKeys = budget.ensureReflectOwnKeys(vm)
	}
	if origOwnKeys == nil || origGetOwnPropDesc == nil {
		keys := srcObj.Keys()
		if int64(len(keys)) > remaining+exclStrLen {
			throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
		}
		for i, k := range keys {
			if i&1023 == 0 {
				budget.checkDeadline(vm)
			}
			if exclStr[k] {
				continue
			}
			if *copied >= assignMax {
				throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
			}
			*copied++
			if err := target.DefineDataProperty(k, srcObj.Get(k), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				rethrowGojaErr(vm, err)
			}
		}
		return
	}
	keysVal, err := origOwnKeys(goja.Undefined(), srcObj)
	if err != nil {
		rethrowGojaErr(vm, err)
	}
	keysArr, ok := keysVal.(*goja.Object)
	if !ok {
		return
	}
	l := toJSLength(keysArr.Get("length"))
	for i := int64(0); i < l; i++ {
		if i&1023 == 0 {
			budget.checkDeadline(vm)
		}
		k := keysArr.Get(intKey(i))
		if sym, isSym := k.(*goja.Symbol); isSym {
			if exclSym[sym] {
				continue
			}
		} else if exclStr[k.String()] {
			continue
		}
		desc, dErr := origGetOwnPropDesc(goja.Undefined(), srcObj, k)
		if dErr != nil {
			rethrowGojaErr(vm, dErr)
		}
		if desc == nil || goja.IsUndefined(desc) || !desc.ToObject(vm).Get("enumerable").ToBoolean() {
			continue
		}
		if *copied >= assignMax {
			throwAllocRangeError(vm, rangeErrorCtor, opName, maxBytes)
		}
		*copied++
		if sym, isSym := k.(*goja.Symbol); isSym {
			if err := target.DefineDataPropertySymbol(sym, srcObj.GetSymbol(sym), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				rethrowGojaErr(vm, err)
			}
		} else {
			if err := target.DefineDataProperty(k.String(), srcObj.Get(k.String()), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				rethrowGojaErr(vm, err)
			}
		}
	}
}

func installObjectIntrospectionLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget, helperNameFallback string) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	if budget != nil && budget.objectIntrospectionDone {
		return
	}
	objVal := vm.Get("Object")
	if objVal == nil || goja.IsUndefined(objVal) {
		return
	}
	objCtor := objVal.ToObject(vm)
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	getTAMeta := lazyTAMetaGetter(budget)
	origGetOwnPropDesc, _ := goja.AssertFunction(objCtor.Get("getOwnPropertyDescriptor"))
	origDefineProp, _ := goja.AssertFunction(objCtor.Get("defineProperty"))

	getHelperName := func() string {
		if budget != nil && budget.bigIntHelperName != "" {
			return budget.bigIntHelperName
		}
		return helperNameFallback
	}

	keysMax := maxObjectEntriesForBudget(maxBytes, objectKeysCostPerEntry)
	entriesMax := maxObjectEntriesForBudget(maxBytes, objectEntriesCostPerEntry)
	assignMax := maxObjectEntriesForBudget(maxBytes, objectAssignCostPerEntry)
	descsMax := maxObjectEntriesForBudget(maxBytes, objectDescriptorsCostPerEntry)

	if origKeys, ok := goja.AssertFunction(objCtor.Get("keys")); ok {
		defineHardenedProp(objCtor, "keys", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origKeys(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			budget.checkDeadline(vm)
			arg := call.Arguments[0]
			if _, isStr := isPrimitiveString(arg); isStr {
				count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.keys", arg, maxBytes, keysMax, false)
				if count <= 4096 {
					res, err := origKeys(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				out := make([]any, count)
				for i := int64(0); i < count; i++ {
					if i&4095 == 0 {
						budget.checkDeadline(vm)
					}
					out[i] = intKey(i)
				}
				return vm.NewArray(out...)
			}
			obj, isObj := arg.(*goja.Object)
			if !isObj {
				res, err := origKeys(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.keys", obj, maxBytes, keysMax, false)
			keys := obj.Keys()
			if int64(len(keys)) > keysMax {
				throwAllocRangeError(vm, rangeErrorCtor, "Object.keys", maxBytes)
			}
			if !isProxyObject(obj) && int64(len(keys)) <= nativeArrayFastPathMaxLen {
				res, err := origKeys(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			out := make([]any, len(keys))
			for i, k := range keys {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				out[i] = k
			}
			return vm.NewArray(out...)
		}))
	}

	if origValues, ok := goja.AssertFunction(objCtor.Get("values")); ok {
		defineHardenedProp(objCtor, "values", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origValues(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			budget.checkDeadline(vm)
			arg := call.Arguments[0]
			if _, isStr := isPrimitiveString(arg); isStr {
				count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.values", arg, maxBytes, keysMax, false)
				if count <= 4096 {
					res, err := origValues(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				strObj := arg.ToObject(vm)
				out := make([]any, count)
				for i := int64(0); i < count; i++ {
					if i&1023 == 0 {
						budget.checkDeadline(vm)
					}
					out[i] = strObj.Get(intKey(i))
				}
				return vm.NewArray(out...)
			}
			obj, isObj := arg.(*goja.Object)
			if !isObj {
				res, err := origValues(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.values", obj, maxBytes, keysMax, false)
			keys := obj.Keys()
			if int64(len(keys)) > keysMax {
				throwAllocRangeError(vm, rangeErrorCtor, "Object.values", maxBytes)
			}
			if !isProxyObject(obj) && int64(len(keys)) <= nativeArrayFastPathMaxLen {
				res, err := origValues(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			out := make([]any, len(keys))
			for i, k := range keys {
				if i&1023 == 0 {
					budget.checkDeadline(vm)
				}
				out[i] = obj.Get(k)
			}
			return vm.NewArray(out...)
		}))
	}

	if origEntries, ok := goja.AssertFunction(objCtor.Get("entries")); ok {
		defineHardenedProp(objCtor, "entries", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origEntries(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			budget.checkDeadline(vm)
			arg := call.Arguments[0]
			if _, isStr := isPrimitiveString(arg); isStr {
				count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.entries", arg, maxBytes, entriesMax, false)
				if count <= 4096 {
					res, err := origEntries(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}
				strObj := arg.ToObject(vm)
				out := make([]any, count)
				for i := int64(0); i < count; i++ {
					if i&1023 == 0 {
						budget.checkDeadline(vm)
					}
					k := intKey(i)
					out[i] = vm.NewArray(k, strObj.Get(k))
				}
				return vm.NewArray(out...)
			}
			obj, isObj := arg.(*goja.Object)
			if !isObj {
				res, err := origEntries(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.entries", obj, maxBytes, entriesMax, false)
			keys := obj.Keys()
			if int64(len(keys)) > entriesMax {
				throwAllocRangeError(vm, rangeErrorCtor, "Object.entries", maxBytes)
			}
			if !isProxyObject(obj) && int64(len(keys)) <= nativeArrayFastPathMaxLen {
				res, err := origEntries(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			out := make([]any, len(keys))
			for i, k := range keys {
				if i&1023 == 0 {
					budget.checkDeadline(vm)
				}
				out[i] = vm.NewArray(k, obj.Get(k))
			}
			return vm.NewArray(out...)
		}))
	}

	if origNames, ok := goja.AssertFunction(objCtor.Get("getOwnPropertyNames")); ok {
		defineHardenedProp(objCtor, "getOwnPropertyNames", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origNames(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			budget.checkDeadline(vm)
			arg := call.Arguments[0]
			helperName := getHelperName()
			if _, isStr := isPrimitiveString(arg); isStr {
				count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.getOwnPropertyNames", arg, maxBytes, keysMax, true)
				if count <= 4096 {
					res, err := origNames(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return filterBigIntHelperFromKeysArray(vm, res, helperName, budget)
				}
				out := make([]any, count)
				strLen := count - 1
				for i := int64(0); i < strLen; i++ {
					if i&4095 == 0 {
						budget.checkDeadline(vm)
					}
					out[i] = intKey(i)
				}
				out[strLen] = "length"
				return vm.NewArray(out...)
			}
			obj, isObj := arg.(*goja.Object)
			if !isObj {
				res, err := origNames(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return filterBigIntHelperFromKeysArray(vm, res, helperName, budget)
			}
			precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.getOwnPropertyNames", obj, maxBytes, keysMax, true)
			keys := obj.GetOwnPropertyNames()
			if int64(len(keys)) > keysMax {
				throwAllocRangeError(vm, rangeErrorCtor, "Object.getOwnPropertyNames", maxBytes)
			}
			out := make([]any, 0, len(keys))
			for i, k := range keys {
				if i&4095 == 0 {
					budget.checkDeadline(vm)
				}
				if helperName != "" && k == helperName {
					continue
				}
				out = append(out, k)
			}
			return vm.NewArray(out...)
		}))
	}

	if origDescs, ok := goja.AssertFunction(objCtor.Get("getOwnPropertyDescriptors")); ok {
		defineHardenedProp(objCtor, "getOwnPropertyDescriptors", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origDescs(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			budget.checkDeadline(vm)
			arg := call.Arguments[0]
			helperName := getHelperName()
			if _, isStr := isPrimitiveString(arg); isStr {
				count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.getOwnPropertyDescriptors", arg, maxBytes, descsMax, true)
				if count <= 4096 {
					res, err := origDescs(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					if helperName != "" {
						if obj, ok := res.(*goja.Object); ok {
							_ = obj.Delete(helperName)
						}
					}
					return res
				}
			} else if _, isObj := arg.(*goja.Object); !isObj {
				res, err := origDescs(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if helperName != "" {
					if obj, ok := res.(*goja.Object); ok {
						_ = obj.Delete(helperName)
					}
				}
				return res
			} else {
				precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.getOwnPropertyDescriptors", arg, maxBytes, descsMax, true)
			}

			obj := arg.ToObject(vm)
			if obj.ClassName() == "Array" && toJSLength(obj.Get("length")) > descsMax {
				if int64(len(obj.Keys())) > descsMax {
					throwAllocRangeError(vm, rangeErrorCtor, "Object.getOwnPropertyDescriptors", maxBytes)
				}
			}
			origOwnKeys := budget.ensureReflectOwnKeys(vm)
			if origOwnKeys == nil || origGetOwnPropDesc == nil {
				res, err := origDescs(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if helperName != "" {
					if rObj, ok := res.(*goja.Object); ok {
						_ = rObj.Delete(helperName)
					}
				}
				return res
			}
			keysVal, err := origOwnKeys(goja.Undefined(), obj)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			keysArr, ok := keysVal.(*goja.Object)
			if !ok {
				return vm.NewObject()
			}
			l := toJSLength(keysArr.Get("length"))
			if l > descsMax {
				throwAllocRangeError(vm, rangeErrorCtor, "Object.getOwnPropertyDescriptors", maxBytes)
			}
			res := vm.NewObject()
			for i := int64(0); i < l; i++ {
				if i&1023 == 0 {
					budget.checkDeadline(vm)
				}
				k := keysArr.Get(intKey(i))
				if helperName != "" {
					if s, isStr := isPrimitiveString(k); isStr && s == helperName {
						continue
					}
				}
				desc, dErr := origGetOwnPropDesc(goja.Undefined(), obj, k)
				if dErr != nil {
					rethrowGojaErr(vm, dErr)
				}
				if desc != nil && !goja.IsUndefined(desc) {
					if sym, isSym := k.(*goja.Symbol); isSym {
						_ = res.DefineDataPropertySymbol(sym, desc, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
					} else {
						_ = res.DefineDataProperty(k.String(), desc, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
					}
				}
			}
			return res
		}))
	}

	if origAssign, ok := goja.AssertFunction(objCtor.Get("assign")); ok {
		defineHardenedProp(objCtor, "assign", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || isJSNullish(call.Arguments[0]) {
				res, err := origAssign(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			to := call.Arguments[0].ToObject(vm)
			if len(call.Arguments) == 1 {
				return to
			}
			multiSource := len(call.Arguments) > 2
			if multiSource {
				var precheckTotal int64
				for _, srcArg := range call.Arguments[1:] {
					if isJSNullish(srcArg) {
						continue
					}
					if n, ok := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.assign", srcArg, maxBytes, assignMax-precheckTotal, false); ok {
						precheckTotal += n
					}
				}
			}
			toIsProxy := isProxyObject(to)
			var totalCopied int64
			var origOwnKeys goja.Callable
			for _, srcArg := range call.Arguments[1:] {
				budget.checkDeadline(vm)
				if isJSNullish(srcArg) {
					continue
				}
				if _, isStr := isPrimitiveString(srcArg); isStr {
					remaining := assignMax - totalCopied
					count, _ := precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.assign", srcArg, maxBytes, remaining, false)
					totalCopied += count
					if count == 0 {
						continue
					}
					if count <= 4096 {
						if _, err := origAssign(goja.Undefined(), to, srcArg); err != nil {
							rethrowGojaErr(vm, err)
						}
						continue
					}
					srcObj := srcArg.ToObject(vm)
					for i := int64(0); i < count; i++ {
						if i&1023 == 0 {
							budget.checkDeadline(vm)
						}
						k := intKey(i)
						if err := to.Set(k, srcObj.Get(k)); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
					continue
				}
				srcObj, isObj := srcArg.(*goja.Object)
				if !isObj {
					continue
				}
				remaining := assignMax - totalCopied
				if !multiSource {
					precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Object.assign", srcObj, maxBytes, remaining, false)
				}
				if !toIsProxy && !isProxyObject(srcObj) {
					keys := srcObj.Keys()
					if int64(len(keys)) > remaining {
						throwAllocRangeError(vm, rangeErrorCtor, "Object.assign", maxBytes)
					}
					syms := srcObj.Symbols()
					enumUpper := int64(len(keys) + len(syms))
					if enumUpper <= nativeArrayFastPathMaxLen && enumUpper <= remaining {
						totalCopied += enumUpper
						if _, err := origAssign(goja.Undefined(), to, srcObj); err != nil {
							rethrowGojaErr(vm, err)
						}
						continue
					}
				}
				if srcObj.ClassName() == "Array" && toJSLength(srcObj.Get("length")) > remaining {
					if int64(len(srcObj.Keys())) > remaining {
						throwAllocRangeError(vm, rangeErrorCtor, "Object.assign", maxBytes)
					}
				}
				if origOwnKeys == nil {
					origOwnKeys = budget.ensureReflectOwnKeys(vm)
				}
				if origOwnKeys == nil || origGetOwnPropDesc == nil {
					keys := srcObj.Keys()
					if int64(len(keys)) > assignMax-totalCopied {
						throwAllocRangeError(vm, rangeErrorCtor, "Object.assign", maxBytes)
					}
					for i, k := range keys {
						if i&1023 == 0 {
							budget.checkDeadline(vm)
						}
						totalCopied++
						if err := to.Set(k, srcObj.Get(k)); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
					continue
				}
				keysVal, err := origOwnKeys(goja.Undefined(), srcObj)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				keysArr, ok := keysVal.(*goja.Object)
				if !ok {
					continue
				}
				l := toJSLength(keysArr.Get("length"))
				for i := int64(0); i < l; i++ {
					if i&1023 == 0 {
						budget.checkDeadline(vm)
					}
					k := keysArr.Get(intKey(i))
					desc, dErr := origGetOwnPropDesc(goja.Undefined(), srcObj, k)
					if dErr != nil {
						rethrowGojaErr(vm, dErr)
					}
					if desc == nil || goja.IsUndefined(desc) || !desc.ToObject(vm).Get("enumerable").ToBoolean() {
						continue
					}
					totalCopied++
					if totalCopied > assignMax {
						throwAllocRangeError(vm, rangeErrorCtor, "Object.assign", maxBytes)
					}
					if sym, isSym := k.(*goja.Symbol); isSym {
						if err := to.SetSymbol(sym, srcObj.GetSymbol(sym)); err != nil {
							rethrowGojaErr(vm, err)
						}
					} else {
						kStr := k.String()
						if err := to.Set(kStr, srcObj.Get(kStr)); err != nil {
							rethrowGojaErr(vm, err)
						}
					}
				}
			}
			return to
		}))
	}

	wrapIntegrityBuiltin := func(methodName string) {
		origFn, ok := goja.AssertFunction(objCtor.Get(methodName))
		if !ok {
			return
		}
		builtinName := "Object." + methodName
		defineHardenedProp(objCtor, methodName, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				res, err := origFn(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			obj, isObj := call.Arguments[0].(*goja.Object)
			if !isObj {
				res, err := origFn(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			budget.checkDeadline(vm)
			precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, builtinName, obj, maxBytes, keysMax, true)
			if isProxyObject(obj) {
				if origOwnKeys := budget.ensureReflectOwnKeys(vm); origOwnKeys != nil {
					keysVal, err := origOwnKeys(goja.Undefined(), obj)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					if keysArr, ok := keysVal.(*goja.Object); ok && toJSLength(keysArr.Get("length")) > keysMax {
						throwAllocRangeError(vm, rangeErrorCtor, builtinName, maxBytes)
					}
				}
			} else if int64(len(obj.GetOwnPropertyNames())+len(obj.Symbols())) > keysMax {
				throwAllocRangeError(vm, rangeErrorCtor, builtinName, maxBytes)
			}
			res, err := origFn(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}
	wrapIntegrityBuiltin("freeze")
	wrapIntegrityBuiltin("seal")
	wrapIntegrityBuiltin("isFrozen")
	wrapIntegrityBuiltin("isSealed")

	origDefineProps, hasDefineProps := goja.AssertFunction(objCtor.Get("defineProperties"))
	applyBoundedDefineProperties := func(target *goja.Object, propsArg goja.Value, builtin string) *goja.Object {
		budget.checkDeadline(vm)
		if isJSNullish(propsArg) {
			if hasDefineProps {
				_, err := origDefineProps(goja.Undefined(), target, propsArg)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			panic(vm.NewTypeError("Cannot convert undefined or null to object"))
		}
		precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, builtin, propsArg, maxBytes, descsMax, false)
		propsObj := propsArg.ToObject(vm)
		if !isProxyObject(propsObj) {
			keys := propsObj.Keys()
			if int64(len(keys)) > descsMax {
				throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
			}
			if hasDefineProps && !isProxyObject(target) && int64(len(keys)+len(propsObj.Symbols())) <= nativeArrayFastPathMaxLen {
				if _, err := origDefineProps(goja.Undefined(), target, propsObj); err != nil {
					rethrowGojaErr(vm, err)
				}
				return target
			}
		}
		origOwnKeys := budget.ensureReflectOwnKeys(vm)
		if origOwnKeys == nil || origGetOwnPropDesc == nil || origDefineProp == nil {
			if hasDefineProps {
				if _, err := origDefineProps(goja.Undefined(), target, propsObj); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
			return target
		}
		keysVal, err := origOwnKeys(goja.Undefined(), propsObj)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		keysArr, ok := keysVal.(*goja.Object)
		if !ok {
			return target
		}
		type pendingDesc struct {
			key  goja.Value
			desc goja.Value
		}
		l := toJSLength(keysArr.Get("length"))
		var pending []pendingDesc
		for i := int64(0); i < l; i++ {
			if i&1023 == 0 {
				budget.checkDeadline(vm)
			}
			k := keysArr.Get(intKey(i))
			desc, dErr := origGetOwnPropDesc(goja.Undefined(), propsObj, k)
			if dErr != nil {
				rethrowGojaErr(vm, dErr)
			}
			if desc == nil || goja.IsUndefined(desc) || !desc.ToObject(vm).Get("enumerable").ToBoolean() {
				continue
			}
			var descVal goja.Value
			if sym, isSym := k.(*goja.Symbol); isSym {
				descVal = propsObj.GetSymbol(sym)
			} else {
				descVal = propsObj.Get(k.String())
			}
			if _, isObj := descVal.(*goja.Object); !isObj {
				panic(vm.NewTypeError("Property description must be an object: %s", safeJSValueDesc(descVal)))
			}
			if int64(len(pending)) >= descsMax {
				throwAllocRangeError(vm, rangeErrorCtor, builtin, maxBytes)
			}
			pending = append(pending, pendingDesc{key: k, desc: descVal})
		}
		for i, entry := range pending {
			if i&1023 == 0 {
				budget.checkDeadline(vm)
			}
			if _, err := origDefineProp(goja.Undefined(), target, entry.key, entry.desc); err != nil {
				rethrowGojaErr(vm, err)
			}
		}
		return target
	}

	if hasDefineProps {
		defineHardenedProp(objCtor, "defineProperties", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				res, err := origDefineProps(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			target, isObj := call.Arguments[0].(*goja.Object)
			if !isObj {
				res, err := origDefineProps(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			return applyBoundedDefineProperties(target, call.Argument(1), "Object.defineProperties")
		}))
	}

	if origCreate, ok := goja.AssertFunction(objCtor.Get("create")); ok {
		defineHardenedProp(objCtor, "create", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			budget.checkDeadline(vm)
			if len(call.Arguments) <= 1 || goja.IsUndefined(call.Arguments[1]) {
				res, err := origCreate(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			created, err := origCreate(call.This, call.Arguments[0])
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return applyBoundedDefineProperties(created.ToObject(vm), call.Arguments[1], "Object.create")
		}))
	}

	if budget != nil {
		budget.objectIntrospectionDone = true
	}
}

// installReflectOwnKeysLimit wraps Reflect.ownKeys with O(1) indexable
// pre-checks, bounded key counts, periodic deadline checks, and BigInt helper
// hiding while preserving ES6 TypeError behavior on non-object primitives.
func installReflectOwnKeysLimit(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget, helperNameFallback string) {
	if vm == nil || maxBytes <= 0 {
		return
	}
	if budget != nil && budget.reflectOwnKeysWrapped {
		return
	}
	reflectVal := vm.Get("Reflect")
	if reflectVal == nil || goja.IsUndefined(reflectVal) {
		return
	}
	reflectObj := reflectVal.ToObject(vm)
	origOwnKeys := budget.ensureReflectOwnKeys(vm)
	if origOwnKeys == nil {
		return
	}
	rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
	getTAMeta := lazyTAMetaGetter(budget)
	keysMax := maxObjectEntriesForBudget(maxBytes, objectKeysCostPerEntry)

	getHelperName := func() string {
		if budget != nil && budget.bigIntHelperName != "" {
			return budget.bigIntHelperName
		}
		return helperNameFallback
	}

	defineHardenedProp(reflectObj, "ownKeys", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			res, err := origOwnKeys(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}
		obj, isObj := call.Arguments[0].(*goja.Object)
		if !isObj {
			res, err := origOwnKeys(call.This, call.Arguments...)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}
		budget.checkDeadline(vm)
		precheckIndexableObjectCount(vm, rangeErrorCtor, getTAMeta, budget, "Reflect.ownKeys", obj, maxBytes, keysMax, true)
		res, err := origOwnKeys(call.This, call.Arguments...)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		if arrObj, ok := res.(*goja.Object); ok {
			if toJSLength(arrObj.Get("length")) > keysMax {
				throwAllocRangeError(vm, rangeErrorCtor, "Reflect.ownKeys", maxBytes)
			}
		}
		return filterBigIntHelperFromKeysArray(vm, res, getHelperName(), budget)
	}))

	if budget != nil {
		budget.reflectOwnKeysWrapped = true
	}
}