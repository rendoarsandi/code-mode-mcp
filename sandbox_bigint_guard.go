package main

import (
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strings"
	"unicode"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
)

var (
	reflectStringType = reflect.TypeOf("")
	bigIntZero        = big.NewInt(0)
	bigIntOne         = big.NewInt(1)
	bigIntNegOne      = big.NewInt(-1)

	biAddProg = goja.MustCompile("<bi-add>", "(function(a, b) { return a + b; })", false)
	biSubProg = goja.MustCompile("<bi-sub>", "(function(a, b) { return a - b; })", false)
	biMulProg = goja.MustCompile("<bi-mul>", "(function(a, b) { return a * b; })", false)
	biExpProg = goja.MustCompile("<bi-exp>", "(function(a, b) { return a ** b; })", false)
	biShlProg = goja.MustCompile("<bi-shl>", "(function(a, b) { return a << b; })", false)
	biShrProg = goja.MustCompile("<bi-shr>", "(function(a, b) { return a >> b; })", false)

	// biFastHelperProg wraps each Go evalBinary fallback in a JS function that
	// executes primitive number (and string for '+') operations natively inside
	// Goja without crossing the JS->Go->JS boundary, while routing BigInt,
	// object, function, and mixed-type operands to Go bit-length guards.
	biFastHelperProg = goja.MustCompile("<bi-fast-helpers>", `(function(aFn, sFn, mFn, pFn, lFn, rFn, reg) {
		reg(
			function(a, b) {
				if ((typeof a === "number" && typeof b === "number") || (typeof a === "string" && typeof b === "string")) return a + b;
				return aFn(a, b);
			},
			function(a, b) {
				if (typeof a === "number" && typeof b === "number") return a - b;
				return sFn(a, b);
			},
			function(a, b) {
				if (typeof a === "number" && typeof b === "number") return a * b;
				return mFn(a, b);
			},
			function(a, b) {
				if (typeof a === "number" && typeof b === "number") return a ** b;
				return pFn(a, b);
			},
			function(a, b) {
				if (typeof a === "number" && typeof b === "number") return a << b;
				return lFn(a, b);
			},
			function(a, b) {
				if (typeof a === "number" && typeof b === "number") return a >> b;
				return rFn(a, b);
			}
		);
	})`, false)

	biGetAsyncFnCtorProg = goja.MustCompile("<bi-async-fn>", "(async function(){}).constructor", false)
	biGetGenFnCtorProg   = goja.MustCompile("<bi-gen-fn>", "(function*(){}).constructor", false)
)

// maxBigIntBits caps BigInt magnitude in bits. At the default 16 MiB alloc limit,
// 65,536 bits (8 KiB in math/big) formats in base 10 in <3 ms and is 16x larger
// than RSA-4096. A 256-bit floor keeps small unit-test byte caps usable.
func maxBigIntBits(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 65536
	}
	return min(max(maxBytes, int64(256)), int64(65536))
}

func throwBigIntSyntaxError(vm *goja.Runtime, msg string) {
	if ctor := vm.Get("SyntaxError"); ctor != nil && !goja.IsUndefined(ctor) {
		if errObj, err := vm.New(ctor, vm.ToValue(msg)); err == nil && errObj != nil {
			panic(errObj)
		}
	}
	panic(vm.NewGoError(fmt.Errorf("SyntaxError: %s", msg)))
}

func throwBigIntRangeError(vm *goja.Runtime, rangeErrorCtor goja.Value, msg string) {
	throwRangeError(vm, rangeErrorCtor, msg)
}

func isPrimitiveBigInt(v goja.Value) (*big.Int, bool) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	if _, isObj := v.(*goja.Object); isObj {
		return nil, false
	}
	if v.ExportType() != bigIntPtrType {
		return nil, false
	}
	bi, ok := v.Export().(*big.Int)
	if !ok || bi == nil {
		return bigIntZero, true
	}
	return bi, true
}

func isPrimitiveString(v goja.Value) (string, bool) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return "", false
	}
	if _, isObj := v.(*goja.Object); isObj {
		return "", false
	}
	if v.ExportType() != reflectStringType {
		return "", false
	}
	return v.String(), true
}

func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', ' ', 0xA0, 0xFEFF, '\n', '\r', 0x2028, 0x2029:
		return true
	default:
		return unicode.IsSpace(r)
	}
}

func jsToPrimitive(vm *goja.Runtime, v goja.Value, hint string) goja.Value {
	if v == nil {
		return goja.Undefined()
	}
	obj, isObj := v.(*goja.Object)
	if !isObj {
		return v
	}
	if exotic, ok := getSymbolMethod(vm, obj, goja.SymToPrimitive); ok {
		res, err := exotic(obj, vm.ToValue(hint))
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		if res == nil {
			return goja.Undefined()
		}
		if _, stillObj := res.(*goja.Object); stillObj {
			panic(vm.NewTypeError("Cannot convert object to primitive value"))
		}
		return res
	}
	effectiveHint := hint
	if effectiveHint == "default" {
		if obj.ClassName() == "Date" {
			effectiveHint = "string"
		} else {
			effectiveHint = "number"
		}
	}
	methods := [2]string{"valueOf", "toString"}
	if effectiveHint == "string" {
		methods = [2]string{"toString", "valueOf"}
	}
	for _, name := range methods {
		if fn, ok := goja.AssertFunction(obj.Get(name)); ok {
			res, err := fn(obj)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			if res == nil {
				return goja.Undefined()
			}
			if _, stillObj := res.(*goja.Object); !stillObj {
				return res
			}
		}
	}
	panic(vm.NewTypeError("Cannot convert object to primitive value"))
}

func maxBigIntDigitsForBase(maxBits int64, base int) int64 {
	switch base {
	case 2:
		return maxBits
	case 8:
		return (maxBits + 2) / 3
	case 16:
		return (maxBits + 3) / 4
	default:
		return int64(float64(maxBits)*math.Ln2/math.Ln10) + 1
	}
}

func isValidDigitForBase(c byte, base int) bool {
	switch base {
	case 2:
		return c == '0' || c == '1'
	case 8:
		return c >= '0' && c <= '7'
	case 10:
		return c >= '0' && c <= '9'
	case 16:
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	default:
		return false
	}
}

// precheckBigIntString rejects huge digit strings before Goja passes them to math/big.SetString.
func precheckBigIntString(vm *goja.Runtime, rangeErrorCtor goja.Value, s string, maxBits, maxBytes int64, budget *vmRegExpBudget) {
	trimmed := strings.TrimFunc(s, isJSWhitespace)
	if trimmed == "" {
		return
	}
	if int64(len(trimmed)) > maxBytes {
		throwBigIntRangeError(vm, rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", maxBits))
	}
	body := trimmed
	hasSign := false
	if body[0] == '+' || body[0] == '-' {
		hasSign = true
		body = body[1:]
	}
	if body == "" {
		return
	}
	base := 10
	if !hasSign && len(body) >= 2 && body[0] == '0' {
		switch body[1] {
		case 'b', 'B':
			base = 2
			body = body[2:]
		case 'o', 'O':
			base = 8
			body = body[2:]
		case 'x', 'X':
			base = 16
			body = body[2:]
		}
	}
	if body == "" {
		return
	}
	// Strip leading zeros while keeping long zero strings interruptible.
	i := 0
	for i < len(body) && body[i] == '0' {
		if i&4095 == 0 {
			budget.checkDeadline(vm)
		}
		i++
	}
	sig := body[i:]
	if len(sig) == 0 {
		return
	}
	maxDigits := maxBigIntDigitsForBase(maxBits, base)
	if int64(len(sig)) <= maxDigits {
		return
	}
	// Only throw RangeError if the string actually consists of valid digits in base;
	// otherwise let Goja (or SyntaxError below for huge junk) report SyntaxError.
	for j := 0; j < len(sig); j++ {
		if j&4095 == 0 {
			budget.checkDeadline(vm)
		}
		if !isValidDigitForBase(sig[j], base) {
			if int64(len(sig)) > maxDigits*4 {
				throwBigIntSyntaxError(vm, "Cannot convert string to a BigInt")
			}
			return
		}
	}
	throwBigIntRangeError(vm, rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", maxBits))
}

func checkBigIntBitLen(vm *goja.Runtime, rangeErrorCtor goja.Value, bi *big.Int, maxBits int64) {
	if bi != nil && int64(bi.BitLen()) > maxBits {
		throwBigIntRangeError(vm, rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", maxBits))
	}
}

type bigIntRuntimeOps struct {
	vm                 *goja.Runtime
	budget             *vmRegExpBudget
	rangeErrorCtor     goja.Value
	maxBytes           int64
	maxBits            int64
	helperName         string
	origBigInt         goja.Callable
	origValueOf        goja.Callable
	origAsIntN         goja.Callable
	origAsUintN        goja.Callable
	origToString       goja.Callable
	origToLocaleString goja.Callable
	origEvalVal           goja.Value
	origEval              goja.Callable
	origFnToString        goja.Callable
	origGetOwnPropDesc    goja.Callable
	origReflectDefineProp goja.Callable
	wrappedEvalVal        goja.Value
	globalProxies         map[*goja.Object]struct{}
	jsOps                 [6]goja.Callable // add, sub, mul, exp, shl, shr
}

const (
	biOpAdd = iota
	biOpSub
	biOpMul
	biOpExp
	biOpShl
	biOpShr
)

func (ops *bigIntRuntimeOps) jsOp(idx int) goja.Callable {
	if fn := ops.jsOps[idx]; fn != nil {
		return fn
	}
	var prog *goja.Program
	switch idx {
	case biOpAdd:
		prog = biAddProg
	case biOpSub:
		prog = biSubProg
	case biOpMul:
		prog = biMulProg
	case biOpExp:
		prog = biExpProg
	case biOpShl:
		prog = biShlProg
	case biOpShr:
		prog = biShrProg
	}
	v, err := ops.vm.RunProgram(prog)
	if err != nil {
		rethrowGojaErr(ops.vm, err)
	}
	fn, _ := goja.AssertFunction(v)
	ops.jsOps[idx] = fn
	return fn
}

func (ops *bigIntRuntimeOps) invokeJSBinary(idx int, a, b goja.Value) goja.Value {
	res, err := ops.jsOp(idx)(goja.Undefined(), a, b)
	if err != nil {
		rethrowGojaErr(ops.vm, err)
	}
	return res
}

func (ops *bigIntRuntimeOps) checkedAdd(a, b *big.Int) *big.Int {
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, b, ops.maxBits)
	res := new(big.Int).Add(a, b)
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, res, ops.maxBits)
	return res
}

func (ops *bigIntRuntimeOps) checkedSub(a, b *big.Int) *big.Int {
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, b, ops.maxBits)
	res := new(big.Int).Sub(a, b)
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, res, ops.maxBits)
	return res
}

func (ops *bigIntRuntimeOps) checkedMul(a, b *big.Int) *big.Int {
	if a.Sign() == 0 || b.Sign() == 0 {
		return bigIntZero
	}
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, b, ops.maxBits)
	if int64(a.BitLen())+int64(b.BitLen())-1 > ops.maxBits {
		throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
	}
	res := new(big.Int).Mul(a, b)
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, res, ops.maxBits)
	return res
}

func (ops *bigIntRuntimeOps) checkedExp(a, b *big.Int) *big.Int {
	if b.Sign() < 0 {
		throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, "exponent must be positive")
	}
	if b.Sign() == 0 {
		return bigIntOne
	}
	if a.Sign() == 0 {
		return bigIntZero
	}
	if a.Cmp(bigIntOne) == 0 {
		return bigIntOne
	}
	if a.Cmp(bigIntNegOne) == 0 {
		if b.Bit(0) == 0 {
			return bigIntOne
		}
		return bigIntNegOne
	}
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
	if !b.IsInt64() || b.Int64() > ops.maxBits {
		throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
	}
	exp := b.Int64()
	if int64(a.BitLen()-1)*exp >= ops.maxBits {
		throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
	}
	acc := big.NewInt(1)
	base := new(big.Int).Set(a)
	for exp > 0 {
		ops.budget.checkDeadline(ops.vm)
		if exp&1 != 0 {
			if int64(acc.BitLen())+int64(base.BitLen())-1 > ops.maxBits {
				throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
			}
			acc.Mul(acc, base)
			checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, acc, ops.maxBits)
		}
		exp >>= 1
		if exp > 0 {
			if int64(base.BitLen())*2-1 > ops.maxBits {
				throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
			}
			base.Mul(base, base)
			checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, base, ops.maxBits)
		}
	}
	return acc
}

func (ops *bigIntRuntimeOps) checkedShiftLeftPos(a, posB *big.Int) *big.Int {
	if a.Sign() == 0 {
		return bigIntZero
	}
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
	if !posB.IsInt64() || posB.Int64() > ops.maxBits || int64(a.BitLen())+posB.Int64() > ops.maxBits {
		throwBigIntRangeError(ops.vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
	}
	res := new(big.Int).Lsh(a, uint(posB.Int64()))
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, res, ops.maxBits)
	return res
}

func (ops *bigIntRuntimeOps) checkedShiftRightPos(a, posB *big.Int) *big.Int {
	if a.Sign() == 0 {
		return bigIntZero
	}
	if !posB.IsInt64() || posB.Int64() >= int64(a.BitLen()) {
		if a.Sign() > 0 {
			return bigIntZero
		}
		return bigIntNegOne
	}
	return new(big.Int).Rsh(a, uint(posB.Int64()))
}

func (ops *bigIntRuntimeOps) checkedShl(a, b *big.Int) *big.Int {
	if a.Sign() == 0 {
		return bigIntZero
	}
	if b.Sign() == 0 {
		checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
		return a
	}
	if b.Sign() < 0 {
		return ops.checkedShiftRightPos(a, new(big.Int).Neg(b))
	}
	return ops.checkedShiftLeftPos(a, b)
}

func (ops *bigIntRuntimeOps) checkedShr(a, b *big.Int) *big.Int {
	if a.Sign() == 0 {
		return bigIntZero
	}
	if b.Sign() == 0 {
		checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, a, ops.maxBits)
		return a
	}
	if b.Sign() < 0 {
		return ops.checkedShiftLeftPos(a, new(big.Int).Neg(b))
	}
	return ops.checkedShiftRightPos(a, b)
}

func (ops *bigIntRuntimeOps) evalBinary(idx int, rawA, rawB goja.Value, biFn func(*big.Int, *big.Int) *big.Int) goja.Value {
	hint := "number"
	if idx == biOpAdd {
		hint = "default"
	}
	a := jsToPrimitive(ops.vm, rawA, hint)
	b := jsToPrimitive(ops.vm, rawB, hint)
	if idx == biOpAdd {
		if _, aStr := isPrimitiveString(a); aStr {
			return ops.invokeJSBinary(idx, a, b)
		}
		if _, bStr := isPrimitiveString(b); bStr {
			return ops.invokeJSBinary(idx, a, b)
		}
	}
	aBI, aIsBI := isPrimitiveBigInt(a)
	bBI, bIsBI := isPrimitiveBigInt(b)
	if aIsBI && bIsBI {
		return ops.vm.ToValue(biFn(aBI, bBI))
	}
	return ops.invokeJSBinary(idx, a, b)
}

func (ops *bigIntRuntimeOps) toBigIntChecked(v goja.Value) *big.Int {
	prim := jsToPrimitive(ops.vm, v, "number")
	if bi, ok := isPrimitiveBigInt(prim); ok {
		checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, bi, ops.maxBits)
		return bi
	}
	if s, ok := isPrimitiveString(prim); ok {
		precheckBigIntString(ops.vm, ops.rangeErrorCtor, s, ops.maxBits, ops.maxBytes, ops.budget)
	}
	res, err := ops.origBigInt(goja.Undefined(), prim)
	if err != nil {
		rethrowGojaErr(ops.vm, err)
	}
	// Reject Number values (asIntN/asUintN use ToBigInt, not NumberToBigInt).
	if _, isBI := isPrimitiveBigInt(prim); !isBI {
		if _, isStr := isPrimitiveString(prim); !isStr {
			if prim.ExportType() != reflect.TypeOf(false) {
				panic(ops.vm.NewTypeError("Cannot convert %s to a BigInt", safeJSValueDesc(prim)))
			}
		}
	}
	bi, ok := isPrimitiveBigInt(res)
	if !ok {
		panic(ops.vm.NewTypeError("Cannot convert %s to a BigInt", safeJSValueDesc(prim)))
	}
	checkBigIntBitLen(ops.vm, ops.rangeErrorCtor, bi, ops.maxBits)
	return bi
}

func (ops *bigIntRuntimeOps) rewriteSource(src string, isInsideDirectEval bool) string {
	astProg, err := goja.Parse("", src)
	if err != nil {
		return src
	}
	if ops.budget != nil && !ops.budget.bigIntTainted {
		if _, explicitBigInt := scanASTHardeningDetail(astProg); explicitBigInt {
			ops.budget.bigIntTainted = true
		}
	}
	rewritten, rwErr := rewriteBigIntAST(src, astProg, ops.helperName, ops.maxBits, isInsideDirectEval)
	if rwErr != nil {
		throwBigIntSyntaxError(ops.vm, rwErr.Error())
	}
	return rewritten
}

func (ops *bigIntRuntimeOps) wrapWithTarget(val goja.Value) goja.Value {
	if isJSNullish(val) {
		panic(ops.vm.NewTypeError("Cannot convert undefined or null to object"))
	}
	targetObj := val.ToObject(ops.vm)
	// globalThis already holds the non-writable, non-configurable helperName;
	// wrapping it in a Proxy whose has trap returns false violates Proxy invariants.
	if targetObj == ops.vm.GlobalObject() {
		return targetObj
	}
	helperName := ops.helperName
	return ops.vm.ToValue(ops.vm.NewProxy(targetObj, &goja.ProxyTrapConfig{
		Has: func(target *goja.Object, property string) bool {
			if property == helperName {
				return false
			}
			reflectHas := ops.budget.ensureReflectHas(ops.vm)
			return hasJSProperty(ops.vm, reflectHas, target, property)
		},
	}))
}

func (ops *bigIntRuntimeOps) wrapBigIntGlobal() {
	vm := ops.vm
	biVal := vm.Get("BigInt")
	if biVal == nil || goja.IsUndefined(biVal) {
		return
	}
	origObj := biVal.ToObject(vm)
	origBigInt, ok := goja.AssertFunction(origObj)
	if !ok {
		return
	}
	ops.origBigInt = origBigInt

	protoVal := origObj.Get("prototype")
	var biProto *goja.Object
	if protoVal != nil && !goja.IsUndefined(protoVal) {
		biProto = protoVal.ToObject(vm)
		ops.origValueOf, _ = goja.AssertFunction(biProto.Get("valueOf"))
		ops.origToString, _ = goja.AssertFunction(biProto.Get("toString"))
		ops.origToLocaleString, _ = goja.AssertFunction(biProto.Get("toLocaleString"))
	}
	ops.origAsIntN, _ = goja.AssertFunction(origObj.Get("asIntN"))
	ops.origAsUintN, _ = goja.AssertFunction(origObj.Get("asUintN"))

	if ops.origAsIntN != nil {
		defineHardenedProp(origObj, "asIntN", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if ops.budget != nil {
				ops.budget.bigIntTainted = true
			}
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("Cannot convert undefined to a BigInt"))
			}
			f := call.Argument(0).ToFloat()
			trunc := math.Trunc(f)
			if !math.IsNaN(f) && trunc != 0 && (trunc < 0 || math.IsInf(trunc, 0) || trunc > float64(maxJSSafeInt)) {
				res, err := ops.origAsIntN(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			var bits int64
			if !math.IsNaN(f) && trunc != 0 {
				bits = int64(trunc)
			}
			bi := ops.toBigIntChecked(call.Argument(1))
			if bits > ops.maxBits {
				if int64(bi.BitLen()) <= bits-1 {
					return vm.ToValue(bi)
				}
				throwBigIntRangeError(vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt.asIntN exceeds maximum size of %d bits", ops.maxBits))
			}
			res, err := ops.origAsIntN(call.This, vm.ToValue(bits), vm.ToValue(bi))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	if ops.origAsUintN != nil {
		defineHardenedProp(origObj, "asUintN", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if ops.budget != nil {
				ops.budget.bigIntTainted = true
			}
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("Cannot convert undefined to a BigInt"))
			}
			f := call.Argument(0).ToFloat()
			trunc := math.Trunc(f)
			if !math.IsNaN(f) && trunc != 0 && (trunc < 0 || math.IsInf(trunc, 0) || trunc > float64(maxJSSafeInt)) {
				res, err := ops.origAsUintN(call.This, call.Arguments...)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			}
			var bits int64
			if !math.IsNaN(f) && trunc != 0 {
				bits = int64(trunc)
			}
			bi := ops.toBigIntChecked(call.Argument(1))
			if bits > ops.maxBits {
				if bi.Sign() >= 0 && int64(bi.BitLen()) <= bits {
					return vm.ToValue(bi)
				}
				throwBigIntRangeError(vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt.asUintN exceeds maximum size of %d bits", ops.maxBits))
			}
			res, err := ops.origAsUintN(call.This, vm.ToValue(bits), vm.ToValue(bi))
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			return res
		}))
	}

	wrapFormat := func(name string, origFn goja.Callable) {
		if biProto == nil || origFn == nil || ops.origValueOf == nil {
			return
		}
		defineHardenedProp(biProto, name, vm.ToValue(func(call goja.FunctionCall) goja.Value {
			valObj, err := ops.origValueOf(call.This)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			bi, ok := isPrimitiveBigInt(valObj)
			if !ok {
				panic(vm.NewTypeError("requires that 'this' be a BigInt"))
			}
			radix := 10
			if len(call.Arguments) > 0 && call.Arguments[0] != nil && !goja.IsUndefined(call.Arguments[0]) {
				rv := call.Arguments[0].ToInteger()
				if rv < 2 || rv > 36 {
					throwBigIntRangeError(vm, ops.rangeErrorCtor, "radix must be an integer between 2 and 36")
				}
				radix = int(rv)
			}
			bl := int64(bi.BitLen())
			if bl > ops.maxBits {
				throwBigIntRangeError(vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
			}
			if bl > 0 {
				minLen := int64(float64(bl-1)/math.Log2(float64(radix))) + 1
				if bi.Sign() < 0 {
					minLen++
				}
				if minLen > ops.maxBytes {
					throwAllocRangeError(vm, ops.rangeErrorCtor, "BigInt.prototype."+name, ops.maxBytes)
				}
			}
			res, callErr := origFn(valObj, vm.ToValue(radix))
			if callErr != nil {
				rethrowGojaErr(vm, callErr)
			}
			if int64(len(res.String())) > ops.maxBytes {
				throwAllocRangeError(vm, ops.rangeErrorCtor, "BigInt.prototype."+name, ops.maxBytes)
			}
			return res
		}))
	}
	wrapFormat("toString", ops.origToString)
	wrapFormat("toLocaleString", ops.origToLocaleString)

	hasInstanceFn := makeHasInstanceTrap(vm, origObj)
	proxy := vm.NewProxy(origObj, &goja.ProxyTrapConfig{
		GetSym: func(target *goja.Object, property *goja.Symbol, receiver goja.Value) goja.Value {
			if property == goja.SymHasInstance && hasInstanceFn != nil {
				return hasInstanceFn
			}
			return target.GetSymbol(property)
		},
		Apply: func(target *goja.Object, thisArg goja.Value, argumentsList []goja.Value) goja.Value {
			if ops.budget != nil {
				ops.budget.bigIntTainted = true
			}
			if len(argumentsList) == 0 {
				return vm.ToValue(bigIntZero)
			}
			prim := jsToPrimitive(vm, argumentsList[0], "number")
			if s, ok := isPrimitiveString(prim); ok {
				precheckBigIntString(vm, ops.rangeErrorCtor, s, ops.maxBits, ops.maxBytes, ops.budget)
			}
			res, err := origBigInt(goja.Undefined(), prim)
			if err != nil {
				rethrowGojaErr(vm, err)
			}
			if bi, ok := isPrimitiveBigInt(res); ok {
				checkBigIntBitLen(vm, ops.rangeErrorCtor, bi, ops.maxBits)
			}
			return res
		},
		Construct: func(target *goja.Object, argumentsList []goja.Value, newTarget *goja.Object) *goja.Object {
			panic(vm.NewTypeError("BigInt is not a constructor"))
		},
	})
	proxyVal := vm.ToValue(proxy)
	defineHardenedProp(vm.GlobalObject(), "BigInt", proxyVal)
	if biProto != nil {
		defineHardenedProp(biProto, "constructor", proxyVal)
	}
	// Taint persistent sessions when DataView.prototype.getBigInt64 / getBigUint64
	// are invoked dynamically (e.g. via bracket access without explicit BigInt AST).
	if dvVal := vm.Get("DataView"); dvVal != nil && !goja.IsUndefined(dvVal) && !goja.IsNull(dvVal) {
		if dvProtoVal := dvVal.ToObject(vm).Get("prototype"); dvProtoVal != nil && !goja.IsUndefined(dvProtoVal) && !goja.IsNull(dvProtoVal) {
			dvProto := dvProtoVal.ToObject(vm)
			for _, method := range []string{"getBigInt64", "getBigUint64"} {
				origFn, ok := goja.AssertFunction(dvProto.Get(method))
				if !ok {
					continue
				}
				orig := origFn
				defineHardenedProp(dvProto, method, vm.ToValue(func(call goja.FunctionCall) goja.Value {
					if ops.budget != nil {
						ops.budget.bigIntTainted = true
					}
					res, err := orig(call.This, call.Arguments...)
					if err != nil {
						rethrowGojaErr(vm, err)
					}
					return res
				}))
			}
		}
	}
}

func (ops *bigIntRuntimeOps) wrapDynamicFunctionCtor(origObj *goja.Object, header string, isGlobal bool, globalName string) {
	vm := ops.vm
	if origObj == nil || ops.origEval == nil {
		return
	}
	hasInstanceFn := makeHasInstanceTrap(vm, origObj)
	var proxyObj *goja.Object

	buildFn := func(argumentsList []goja.Value, newTarget *goja.Object) *goja.Object {
		coercedArgs := make([]goja.Value, len(argumentsList))
		var sb strings.Builder
		sb.WriteString("(")
		sb.WriteString(header)
		sb.WriteString(" anonymous(")
		if len(argumentsList) > 1 {
			for i := 0; i < len(argumentsList)-1; i++ {
				if i&4095 == 0 {
					ops.budget.checkDeadline(vm)
				}
				if i > 0 {
					sb.WriteByte(',')
				}
				part := jsToStringChecked(vm, argumentsList[i])
				if int64(sb.Len()+len(part)) > ops.maxBytes {
					throwAllocRangeError(vm, ops.rangeErrorCtor, globalName, ops.maxBytes)
				}
				coercedArgs[i] = vm.ToValue(part)
				sb.WriteString(part)
			}
		}
		sb.WriteString("\n) {\n")
		if len(argumentsList) > 0 {
			body := jsToStringChecked(vm, argumentsList[len(argumentsList)-1])
			if int64(sb.Len()+len(body)) > ops.maxBytes {
				throwAllocRangeError(vm, ops.rangeErrorCtor, globalName, ops.maxBytes)
			}
			coercedArgs[len(argumentsList)-1] = vm.ToValue(body)
			sb.WriteString(body)
		}
		sb.WriteString("\n})")
		src := sb.String()
		if _, err := goja.Parse("", src); err != nil {
			// Delegate syntax errors using the already-coerced strings so stateful
			// toString/valueOf hooks cannot return unrewritten code on a second pass.
			_, newErr := vm.New(origObj, coercedArgs...)
			if newErr != nil {
				rethrowGojaErr(vm, newErr)
			}
			throwBigIntSyntaxError(vm, err.Error())
			return nil
		}
		rewritten := ops.rewriteSource(src, false)
		res, err := ops.origEval(goja.Undefined(), vm.ToValue(rewritten))
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		fnObj := res.ToObject(vm)
		if newTarget != nil && newTarget != proxyObj {
			if pVal := newTarget.Get("prototype"); pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					_ = fnObj.SetPrototype(pObj)
				}
			}
		}
		return fnObj
	}

	proxy := vm.NewProxy(origObj, &goja.ProxyTrapConfig{
		GetSym: func(target *goja.Object, property *goja.Symbol, receiver goja.Value) goja.Value {
			if property == goja.SymHasInstance && hasInstanceFn != nil {
				return hasInstanceFn
			}
			return target.GetSymbol(property)
		},
		Apply: func(target *goja.Object, thisArg goja.Value, argumentsList []goja.Value) goja.Value {
			return buildFn(argumentsList, proxyObj)
		},
		Construct: func(target *goja.Object, argumentsList []goja.Value, newTarget *goja.Object) *goja.Object {
			return buildFn(argumentsList, newTarget)
		},
	})
	proxyVal := vm.ToValue(proxy)
	proxyObj = proxyVal.ToObject(vm)
	if isGlobal {
		defineHardenedProp(vm.GlobalObject(), globalName, proxyVal)
	}
	if protoVal := origObj.Get("prototype"); protoVal != nil && !goja.IsUndefined(protoVal) {
		defineHardenedProp(protoVal.ToObject(vm), "constructor", proxyVal)
	}
}

func (ops *bigIntRuntimeOps) installHelperAndGlobalGuards() {
	vm := ops.vm
	globalObj := vm.GlobalObject()

	if origEvalVal := globalObj.Get("eval"); origEvalVal != nil {
		if origEval, ok := goja.AssertFunction(origEvalVal); ok {
			ops.origEvalVal = origEvalVal
			ops.origEval = origEval
			ops.wrappedEvalVal = vm.ToValue(func(call goja.FunctionCall) goja.Value {
				if len(call.Arguments) == 0 {
					return goja.Undefined()
				}
				src, isStr := isPrimitiveString(call.Arguments[0])
				if !isStr {
					return call.Arguments[0]
				}
				rewritten := ops.rewriteSource(src, false)
				res, err := origEval(goja.Undefined(), vm.ToValue(rewritten))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				return res
			})
			defineHardenedProp(globalObj, "eval", ops.wrappedEvalVal)
		}
	}

	if fnVal := vm.Get("Function"); fnVal != nil && !goja.IsUndefined(fnVal) {
		fnObj := fnVal.ToObject(vm)
		if fnProtoVal := fnObj.Get("prototype"); fnProtoVal != nil && !goja.IsUndefined(fnProtoVal) {
			ops.origFnToString, _ = goja.AssertFunction(fnProtoVal.ToObject(vm).Get("toString"))
		}
		ops.wrapDynamicFunctionCtor(fnObj, "function", true, "Function")
	}
	if asyncFnVal, err := vm.RunProgram(biGetAsyncFnCtorProg); err == nil && asyncFnVal != nil && !goja.IsUndefined(asyncFnVal) {
		ops.wrapDynamicFunctionCtor(asyncFnVal.ToObject(vm), "async function", false, "AsyncFunction")
	}
	if genFnVal, err := vm.RunProgram(biGetGenFnCtorProg); err == nil && genFnVal != nil && !goja.IsUndefined(genFnVal) {
		ops.wrapDynamicFunctionCtor(genFnVal.ToObject(vm), "function*", false, "GeneratorFunction")
	}

	helperAlreadyInstalled := ops.budget != nil && ops.budget.helperObj != nil
	helperObj := vm.NewObject()
	if helperAlreadyInstalled {
		helperObj = ops.budget.helperObj
	}
	aFallback := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.evalBinary(biOpAdd, call.Argument(0), call.Argument(1), ops.checkedAdd)
	})
	sFallback := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.evalBinary(biOpSub, call.Argument(0), call.Argument(1), ops.checkedSub)
	})
	mFallback := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.evalBinary(biOpMul, call.Argument(0), call.Argument(1), ops.checkedMul)
	})
	pFallback := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.evalBinary(biOpExp, call.Argument(0), call.Argument(1), ops.checkedExp)
	})
	lFallback := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.evalBinary(biOpShl, call.Argument(0), call.Argument(1), ops.checkedShl)
	})
	rFallback := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.evalBinary(biOpShr, call.Argument(0), call.Argument(1), ops.checkedShr)
	})

	fastBound := false
	if factoryVal, err := vm.RunProgram(biFastHelperProg); err == nil {
		if factoryFn, ok := goja.AssertFunction(factoryVal); ok {
			regFn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
				if len(call.Arguments) == 6 {
					defineHardenedProp(helperObj, "a", call.Arguments[0])
					defineHardenedProp(helperObj, "s", call.Arguments[1])
					defineHardenedProp(helperObj, "m", call.Arguments[2])
					defineHardenedProp(helperObj, "p", call.Arguments[3])
					defineHardenedProp(helperObj, "l", call.Arguments[4])
					defineHardenedProp(helperObj, "r", call.Arguments[5])
					fastBound = true
				}
				return goja.Undefined()
			})
			_, _ = factoryFn(goja.Undefined(), aFallback, sFallback, mFallback, pFallback, lFallback, rFallback, regFn)
		}
	}
	if !fastBound {
		defineHardenedProp(helperObj, "a", aFallback)
		defineHardenedProp(helperObj, "s", sFallback)
		defineHardenedProp(helperObj, "m", mFallback)
		defineHardenedProp(helperObj, "p", pFallback)
		defineHardenedProp(helperObj, "l", lFallback)
		defineHardenedProp(helperObj, "r", rFallback)
	}
	if !helperAlreadyInstalled {
		defineHardenedProp(helperObj, "k", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := call.Argument(0)
			if _, isSym := v.(*goja.Symbol); isSym {
				return v
			}
			prim := jsToPrimitive(vm, v, "string")
			if _, isSym := prim.(*goja.Symbol); isSym {
				return prim
			}
			return prim.ToString()
		}))
	}
	defineHardenedProp(helperObj, "o", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		v := call.Argument(0)
		if isJSNullish(v) {
			panic(vm.NewTypeError("Cannot convert undefined or null to object"))
		}
		return v
	}))
	defineHardenedProp(helperObj, "x", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		throwBigIntRangeError(vm, ops.rangeErrorCtor, fmt.Sprintf("BigInt exceeds maximum size of %d bits", ops.maxBits))
		return goja.Undefined()
	}))
	defineHardenedProp(helperObj, "w", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return ops.wrapWithTarget(call.Argument(0))
	}))
	defineHardenedProp(helperObj, "e", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return goja.Undefined()
		}
		src, isStr := isPrimitiveString(call.Arguments[0])
		if !isStr {
			return call.Arguments[0]
		}
		return vm.ToValue(ops.rewriteSource(src, true))
	}))
	defineHardenedProp(helperObj, "ea", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		arg := call.Argument(0)
		if isJSNullish(arg) {
			panic(vm.NewTypeError("object is not iterable"))
		}
		srcObj := arg.ToObject(vm)
		iterFn, _ := getJSIteratorMethod(vm, srcObj)
		if iterFn == nil {
			panic(vm.NewTypeError("object is not iterable"))
		}
		maxArgs := maxApplyArgs(ops.maxBytes)
		values := materializeBoundedIterable(vm, ops.rangeErrorCtor, "eval", srcObj, iterFn, maxArgs, ops.maxBytes, ops.budget)
		rewriteFirst := call.Argument(1).ToBoolean()
		if rewriteFirst && len(values) > 0 {
			if src, isStr := isPrimitiveString(values[0]); isStr {
				values[0] = vm.ToValue(ops.rewriteSource(src, true))
			}
		}
		elems := make([]any, len(values))
		for i, v := range values {
			elems[i] = v
		}
		return vm.NewArray(elems...)
	}))
	if ops.wrappedEvalVal != nil {
		defineHardenedProp(helperObj, "wE", ops.wrappedEvalVal)
	}
	defineHardenedProp(helperObj, "i", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		v := call.Argument(0)
		if v == nil {
			return vm.ToValue(false)
		}
		if ops.wrappedEvalVal != nil && v.StrictEquals(ops.wrappedEvalVal) {
			return vm.ToValue(true)
		}
		if ops.origEvalVal != nil && v.StrictEquals(ops.origEvalVal) {
			return vm.ToValue(true)
		}
		return vm.ToValue(false)
	}))
	expectedDirectArrow := "(eval, " + ops.helperName + "_a) => eval(" + ops.helperName + "_a)"
	defineHardenedProp(helperObj, "d", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if ops.origEvalVal == nil || ops.origFnToString == nil || len(call.Arguments) == 0 {
			panic(vm.NewTypeError("direct eval helper requires a valid rewriter frame"))
		}
		fnVal := call.Arguments[0]
		fn, ok := goja.AssertFunction(fnVal)
		if !ok {
			panic(vm.NewTypeError("direct eval helper requires a valid rewriter frame"))
		}
		fnSrcVal, err := ops.origFnToString(fnVal)
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		if fnSrc, isStr := isPrimitiveString(fnSrcVal); !isStr || fnSrc != expectedDirectArrow {
			panic(vm.NewTypeError("direct eval helper requires a valid rewriter frame"))
		}
		if len(call.Arguments) < 2 {
			return goja.Undefined()
		}
		src, isStr := isPrimitiveString(call.Arguments[1])
		if !isStr {
			return call.Arguments[1]
		}
		rewritten := ops.rewriteSource(src, true)
		res, callErr := fn(goja.Undefined(), ops.origEvalVal, vm.ToValue(rewritten))
		if callErr != nil {
			rethrowGojaErr(vm, callErr)
		}
		return res
	}))

	if ops.budget == nil || !ops.budget.objectCopyDone {
		installObjectCopyHelpers(ops, helperObj)
		if ops.budget != nil {
			ops.budget.objectCopyDone = true
		}
	}
	if ops.budget != nil {
		ops.budget.helperObj = helperObj
	}
	if !helperAlreadyInstalled {
		defineHardenedProp(globalObj, ops.helperName, helperObj)
		ops.hideHelperFromIntrospection()
	}
}

func (ops *bigIntRuntimeOps) hideHelperFromIntrospection() {
	vm := ops.vm
	globalObj := vm.GlobalObject()
	helperName := ops.helperName

	if objVal := vm.Get("Object"); objVal != nil && !goja.IsUndefined(objVal) {
		objCtor := objVal.ToObject(vm)
		ops.origGetOwnPropDesc, _ = goja.AssertFunction(objCtor.Get("getOwnPropertyDescriptor"))
	}

	if refVal := vm.Get("Reflect"); refVal != nil && !goja.IsUndefined(refVal) {
		ops.origReflectDefineProp, _ = goja.AssertFunction(refVal.ToObject(vm).Get("defineProperty"))
	}
	// Ensure bounded Object and Reflect.ownKeys wrappers are installed; they read
	// budget.bigIntHelperName (or helperName fallback) dynamically so BigInt helper
	// hiding always layers on top of bounded enumeration without violating
	// defineHardenedProp immutability.
	installObjectIntrospectionLimits(vm, ops.maxBytes, ops.budget, helperName)
	installReflectOwnKeysLimit(vm, ops.maxBytes, ops.budget, helperName)

	// Shield globalThis (and any Proxy transitively wrapping globalThis) handler traps
	// from discovering helperName during introspection, Object.freeze/seal, or dynamic
	// post-construction handler mutation.
	if ops.globalProxies == nil {
		ops.globalProxies = make(map[*goja.Object]struct{})
	}
	// Goja's vm.ToValue(string) returns *importedString for strings >16 bytes, which
	// does not match asciiString keys in Goja's proxyOwnKeys map[Value]struct{}.
	// Produce an internal asciiString value via a JS string literal.
	helperNameVal, err := vm.RunString(fmt.Sprintf("%q", helperName))
	if err != nil || helperNameVal == nil {
		helperNameVal = vm.ToValue(helperName)
	}
	isGlobalOrProxy := func(v goja.Value) bool {
		obj, ok := v.(*goja.Object)
		if !ok || obj == nil {
			return false
		}
		if obj == globalObj {
			return true
		}
		_, tracked := ops.globalProxies[obj]
		return tracked
	}
	if proxyVal := vm.Get("Proxy"); proxyVal != nil && !goja.IsUndefined(proxyVal) {
		wrapHandlerIfGlobal := func(targetArg, handlerArg goja.Value) goja.Value {
			if !isGlobalOrProxy(targetArg) {
				return handlerArg
			}
			hObj, hOk := handlerArg.(*goja.Object)
			if !hOk || hObj == nil {
				return handlerArg
			}
			return vm.ToValue(vm.NewProxy(hObj, &goja.ProxyTrapConfig{
				Get: func(target *goja.Object, property string, receiver goja.Value) goja.Value {
					val := target.Get(property)
					if isJSNullish(val) {
						return val
					}
					switch property {
					case "getOwnPropertyDescriptor", "defineProperty", "get", "set", "has", "deleteProperty", "ownKeys":
					default:
						return val
					}
					userTrap, ok := goja.AssertFunction(val)
					if !ok {
						return val
					}
					if property == "ownKeys" {
						return vm.ToValue(func(call goja.FunctionCall) goja.Value {
							res, err := userTrap(call.This, call.Arguments...)
							if err != nil {
								rethrowGojaErr(vm, err)
							}
							resObj, ok := res.(*goja.Object)
							if !ok || resObj == nil {
								return res
							}
							l := toJSLength(resObj.Get("length"))
							if l > maxApplyArgs(ops.maxBytes) {
								throwAllocRangeError(vm, ops.rangeErrorCtor, "Proxy.ownKeys", ops.maxBytes)
							}
							out := make([]any, 0, l+1)
							hasHelper := false
							for i := int64(0); i < l; i++ {
								if i&4095 == 0 {
									ops.budget.checkDeadline(vm)
								}
								v := resObj.Get(intKey(i))
								if s, isStr := isPrimitiveString(v); isStr && s == helperName {
									hasHelper = true
								}
								out = append(out, v)
							}
							if !hasHelper {
								out = append(out, helperNameVal)
							}
							return vm.NewArray(out...)
						})
					}
					trapName := property
					return vm.ToValue(func(call goja.FunctionCall) goja.Value {
						if len(call.Arguments) >= 2 {
							if s, isStr := isPrimitiveString(call.Arguments[1]); isStr && s == helperName {
								switch trapName {
								case "getOwnPropertyDescriptor":
									if ops.origGetOwnPropDesc == nil {
										panic(vm.NewTypeError("cannot inspect protected global descriptor"))
									}
									desc, err := ops.origGetOwnPropDesc(goja.Undefined(), globalObj, vm.ToValue(helperName))
									if err != nil {
										rethrowGojaErr(vm, err)
									}
									return desc
								case "defineProperty":
									if ops.origReflectDefineProp == nil {
										return vm.ToValue(false)
									}
									okVal, err := ops.origReflectDefineProp(goja.Undefined(), globalObj, vm.ToValue(helperName), call.Argument(2))
									if err != nil {
										rethrowGojaErr(vm, err)
									}
									return okVal
								case "get":
									return globalObj.Get(helperName)
								case "set":
									return vm.ToValue(false)
								case "has":
									return vm.ToValue(true)
								case "deleteProperty":
									return vm.ToValue(false)
								}
							}
						}
						res, err := userTrap(call.This, call.Arguments...)
						if err != nil {
							rethrowGojaErr(vm, err)
						}
						return res
					})
				},
			}))
		}

	if ops.budget != nil {
		ops.budget.proxyWrapHandler = wrapHandlerIfGlobal
		ops.budget.proxyRecordGlobal = func(targetArg goja.Value, pObj *goja.Object) {
			if isGlobalOrProxy(targetArg) && pObj != nil {
				ops.globalProxies[pObj] = struct{}{}
			}
		}
		installProxyTrackingLimits(vm, ops.maxBytes, ops.budget)
	}
	}
}

func installBigIntBuiltinLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) *bigIntRuntimeOps {
	if vm == nil || maxBytes <= 0 {
		return nil
	}
	ops := &bigIntRuntimeOps{
		vm:             vm,
		budget:         budget,
		rangeErrorCtor: budget.ensureRangeErrorCtor(vm),
		maxBytes:       maxBytes,
		maxBits:        maxBigIntBits(maxBytes),
		helperName:     budget.ensureBigIntHelperName(),
	}
	ops.wrapBigIntGlobal()
	if budget != nil {
		budget.bigIntOps = ops
	}
	return ops
}

func installBigIntAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	ops := installBigIntBuiltinLimits(vm, maxBytes, budget)
	if ops == nil {
		return
	}
	ops.installHelperAndGlobalGuards()
}

// ---------- Source-span BigInt AST rewriter ----------

type biEdit struct {
	start int
	end   int
	repl  string
}

type biRewriter struct {
	src                string
	helperName         string
	maxBits            int64
	isInsideDirectEval bool
	rewriteBigInt      bool
	evalShadowed       bool
	strict             bool
	scopeDepth         int
	tmpSeq             int
	scopeTemps         *[]string
	edits              []biEdit
	err                error
}

func (r *biRewriter) allocScopeTemp() string {
	r.tmpSeq++
	name := fmt.Sprintf("%s_ca%d", r.helperName, r.tmpSeq)
	if r.scopeTemps != nil {
		*r.scopeTemps = append(*r.scopeTemps, name)
	}
	return name
}

func (r *biRewriter) insertEditAt(idx, start, end int, repl string) {
	if idx < 0 || idx > len(r.edits) {
		idx = len(r.edits)
	}
	r.edits = append(r.edits, biEdit{})
	copy(r.edits[idx+1:], r.edits[idx:])
	r.edits[idx] = biEdit{start: start, end: end, repl: repl}
}

func hasUseStrictDirective(stmts []ast.Statement) bool {
	for _, st := range stmts {
		es, ok := st.(*ast.ExpressionStatement)
		if !ok {
			return false
		}
		sl, ok := es.Expression.(*ast.StringLiteral)
		if !ok {
			return false
		}
		if sl.Value.String() == "use strict" {
			return true
		}
	}
	return false
}

func rewriteBigIntAST(src string, astProg *ast.Program, helperName string, maxBits int64, isInsideDirectEval bool) (string, error) {
	return rewriteSandboxAST(src, astProg, helperName, maxBits, isInsideDirectEval, true)
}

func rewriteSandboxAST(src string, astProg *ast.Program, helperName string, maxBits int64, isInsideDirectEval, rewriteBigInt bool) (string, error) {
	if astProg == nil || helperName == "" {
		return src, nil
	}
	var progTemps []string
	r := &biRewriter{
		src:                src,
		helperName:         helperName,
		maxBits:            maxBits,
		isInsideDirectEval: isInsideDirectEval,
		rewriteBigInt:      rewriteBigInt,
		strict:             hasUseStrictDirective(astProg.Body),
		scopeTemps:         &progTemps,
	}
	for _, stmt := range astProg.Body {
		r.walkStmt(stmt)
		if r.err != nil {
			return "", r.err
		}
	}
	if len(progTemps) > 0 {
		insertAt := 0
		for _, st := range astProg.Body {
			es, ok := st.(*ast.ExpressionStatement)
			if !ok {
				break
			}
			sl, ok := es.Expression.(*ast.StringLiteral)
			if !ok || sl.Value.String() != "use strict" {
				break
			}
			insertAt = int(st.Idx1()) - 1
			if insertAt < len(r.src) && r.src[insertAt] == ';' {
				insertAt++
			}
		}
		r.insertEditAt(0, insertAt, insertAt, " var "+strings.Join(progTemps, ", ")+"; ")
	}
	if len(r.edits) == 0 {
		return src, nil
	}
	return r.render(0, len(src), 0), nil
}

func (r *biRewriter) checkName(name string) {
	if r.err == nil && strings.HasPrefix(name, r.helperName) {
		r.err = fmt.Errorf("reserved identifier %q", name)
	}
}

func (r *biRewriter) render(start, end, mark int) string {
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if end > len(r.src) {
		end = len(r.src)
	}
	if mark >= len(r.edits) {
		return r.src[start:end]
	}
	var sb strings.Builder
	cur := start
	for _, e := range r.edits[mark:] {
		if e.start < cur {
			continue
		}
		if e.start > cur {
			sb.WriteString(r.src[cur:e.start])
		}
		sb.WriteString(e.repl)
		cur = e.end
	}
	if cur < end {
		sb.WriteString(r.src[cur:end])
	}
	return sb.String()
}

func (r *biRewriter) skipWSAndCommentsFwd(i, limit int) int {
	s := r.src
	for i < limit {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f' {
			i++
			continue
		}
		if c == 0xC2 && i+1 < limit && s[i+1] == 0xA0 {
			i += 2
			continue
		}
		if c == 0xEF && i+2 < limit && s[i+1] == 0xBB && s[i+2] == 0xBF {
			i += 3
			continue
		}
		if c == 0xE2 && i+2 < limit && s[i+1] == 0x80 && (s[i+2] == 0xA8 || s[i+2] == 0xA9) {
			i += 3
			continue
		}
		if c == '/' && i+1 < limit {
			if s[i+1] == '/' {
				i += 2
				for i < limit && s[i] != '\n' && s[i] != '\r' {
					if s[i] == 0xE2 && i+2 < limit && s[i+1] == 0x80 && (s[i+2] == 0xA8 || s[i+2] == 0xA9) {
						i += 3
						break
					}
					i++
				}
				continue
			}
			if s[i+1] == '*' {
				i += 2
				for i+1 < limit && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				if i+1 < limit {
					i += 2
				}
				continue
			}
		}
		break
	}
	return i
}

// stepBackOpenParen walks backward from pos over whitespace/comments to find the preceding '('.
func (r *biRewriter) stepBackOpenParen(pos int) (int, bool) {
	s := r.src
	i := pos
	for i > 0 {
		// Handle end of block comment /* ... */.
		if i >= 2 && s[i-2] == '*' && s[i-1] == '/' {
			j := i - 2
			for j >= 2 && !(s[j-2] == '/' && s[j-1] == '*') {
				j--
			}
			if j >= 2 {
				i = j - 2
				continue
			}
		}
		c := s[i-1]
		if c == ' ' || c == '\t' || c == '\v' || c == '\f' {
			i--
			continue
		}
		if i >= 2 && s[i-2] == 0xC2 && c == 0xA0 {
			i -= 2
			continue
		}
		if i >= 3 && s[i-3] == 0xEF && s[i-2] == 0xBB && c == 0xBF {
			i -= 3
			continue
		}
		if c == '\n' || c == '\r' || (i >= 3 && s[i-3] == 0xE2 && s[i-2] == 0x80 && (c == 0xA8 || c == 0xA9)) {
			// Skip back across any line comment on the line ending right here.
			step := 1
			if i >= 3 && s[i-3] == 0xE2 && s[i-2] == 0x80 && (c == 0xA8 || c == 0xA9) {
				step = 3
			} else if c == '\n' && i >= 2 && s[i-2] == '\r' {
				step = 2
			}
			lineEnd := i - step
			lineStart := lineEnd
			for lineStart > 0 {
				prev := s[lineStart-1]
				if prev == '\n' || prev == '\r' {
					break
				}
				if lineStart >= 3 && s[lineStart-3] == 0xE2 && s[lineStart-2] == 0x80 && (prev == 0xA8 || prev == 0xA9) {
					break
				}
				lineStart--
			}
			if commentIdx := findLineCommentStart(s[lineStart:lineEnd]); commentIdx >= 0 {
				i = lineStart + commentIdx
				continue
			}
			i = lineEnd
			continue
		}
		if c == '(' {
			return i - 1, true
		}
		return pos, false
	}
	return pos, false
}

func findLineCommentStart(line string) int {
	inBlock := false
	var quote byte
	inTemplate := false
	var tmplBraces []int
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inBlock {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if quote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if inTemplate {
			if c == '\\' {
				i++
				continue
			}
			if c == '`' {
				inTemplate = false
				continue
			}
			if c == '$' && i+1 < len(line) && line[i+1] == '{' {
				inTemplate = false
				tmplBraces = append(tmplBraces, 0)
				i++
			}
			continue
		}
		if len(tmplBraces) > 0 {
			if c == '{' {
				tmplBraces[len(tmplBraces)-1]++
				continue
			}
			if c == '}' {
				if tmplBraces[len(tmplBraces)-1] == 0 {
					tmplBraces = tmplBraces[:len(tmplBraces)-1]
					inTemplate = true
				} else {
					tmplBraces[len(tmplBraces)-1]--
				}
				continue
			}
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '`' {
			inTemplate = true
			continue
		}
		if c == '/' && i+1 < len(line) {
			if line[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
			if line[i+1] == '/' {
				return i
			}
		}
	}
	return -1
}

// expandBinarySpan finds balanced parens belonging to Left (closed before opStr)
// and Right (opened after opStr) inside r.src[lEnd:rStart].
func (r *biRewriter) expandBinarySpan(lStart, lEnd, rStart, rEnd int, opStr string) (newStart, newEnd, afterLeftClose, beforeRightOpen int) {
	s := r.src
	if lStart < 0 || lEnd < 0 || rStart < 0 || rEnd < 0 || lEnd > rStart || rStart > len(s) || rEnd > len(s) {
		return lStart, rEnd, lEnd, rStart
	}
	i := lEnd
	newStart = lStart
	afterLeftClose = lEnd
	for {
		j := r.skipWSAndCommentsFwd(i, rStart)
		if j < rStart && s[j] == ')' {
			if prev, ok := r.stepBackOpenParen(newStart); ok {
				newStart = prev
				i = j + 1
				afterLeftClose = i
				continue
			}
			// stepBackOpenParen stopped early: do not advance afterLeftClose past
			// an unmatched ')', but skip remaining ')' so opStr can still be located.
			i = j + 1
			for {
				j2 := r.skipWSAndCommentsFwd(i, rStart)
				if j2 < rStart && s[j2] == ')' {
					i = j2 + 1
					continue
				}
				i = j2
				break
			}
			break
		}
		i = j
		break
	}
	i = r.skipWSAndCommentsFwd(i, rStart)
	openR := 0
	beforeRightOpen = rStart
	if strings.HasPrefix(s[i:rStart], opStr) {
		j := i + len(opStr)
		firstOpen := -1
		for {
			k := r.skipWSAndCommentsFwd(j, rStart)
			if k < rStart && s[k] == '(' {
				if firstOpen < 0 {
					firstOpen = k
				}
				openR++
				j = k + 1
				continue
			}
			break
		}
		if firstOpen >= 0 {
			beforeRightOpen = firstOpen
		}
	}
	newEnd = rEnd
	for n := 0; n < openR; n++ {
		k := r.skipWSAndCommentsFwd(newEnd, len(s))
		if k < len(s) && s[k] == ')' {
			newEnd = k + 1
		} else {
			break
		}
	}
	return newStart, newEnd, afterLeftClose, beforeRightOpen
}

func (r *biRewriter) expandCloseLeft(lStart, lEnd, stopIdx int) int {
	if lStart < 0 || lEnd < 0 || stopIdx < 0 || lEnd > stopIdx || stopIdx > len(r.src) {
		return lStart
	}
	i := lEnd
	closeL := 0
	for {
		j := r.skipWSAndCommentsFwd(i, stopIdx)
		if j < stopIdx && r.src[j] == ')' {
			closeL++
			i = j + 1
			continue
		}
		break
	}
	newStart := lStart
	for n := 0; n < closeL; n++ {
		if prev, ok := r.stepBackOpenParen(newStart); ok {
			newStart = prev
		} else {
			break
		}
	}
	return newStart
}

func (r *biRewriter) expandOpenRight(startIdx, rStart, rEnd int) int {
	if startIdx < 0 || rStart < 0 || rEnd < 0 || startIdx > rStart || rStart > len(r.src) || rEnd > len(r.src) {
		return rEnd
	}
	j := startIdx
	openR := 0
	for {
		k := r.skipWSAndCommentsFwd(j, rStart)
		if k < rStart && r.src[k] == '(' {
			openR++
			j = k + 1
			continue
		}
		break
	}
	newEnd := rEnd
	for n := 0; n < openR; n++ {
		k := r.skipWSAndCommentsFwd(newEnd, len(r.src))
		if k < len(r.src) && r.src[k] == ')' {
			newEnd = k + 1
		} else {
			break
		}
	}
	return newEnd
}

func biBinaryHelper(tok token.Token) (method string, opStr string, ok bool) {
	switch tok {
	case token.PLUS:
		return "a", "+", true
	case token.MINUS:
		return "s", "-", true
	case token.MULTIPLY:
		return "m", "*", true
	case token.EXPONENT:
		return "p", "**", true
	case token.SHIFT_LEFT:
		return "l", "<<", true
	case token.SHIFT_RIGHT:
		return "r", ">>", true
	default:
		return "", "", false
	}
}

func biAssignHelper(tok token.Token) (method string, opStr string, ok bool) {
	// Goja's parser strips _ASSIGN and stores the base binary token on AssignExpression.Operator.
	switch tok {
	case token.PLUS, token.ADD_ASSIGN:
		return "a", "+=", true
	case token.MINUS, token.SUBTRACT_ASSIGN:
		return "s", "-=", true
	case token.MULTIPLY, token.MULTIPLY_ASSIGN:
		return "m", "*=", true
	case token.EXPONENT, token.EXPONENT_ASSIGN:
		return "p", "**=", true
	case token.SHIFT_LEFT, token.SHIFT_LEFT_ASSIGN:
		return "l", "<<=", true
	case token.SHIFT_RIGHT, token.SHIFT_RIGHT_ASSIGN:
		return "r", ">>=", true
	default:
		return "", "", false
	}
}

func containsAwaitOrYield(expr ast.Expression) bool {
	if expr == nil {
		return false
	}
	switch n := expr.(type) {
	case *ast.AwaitExpression, *ast.YieldExpression:
		return true
	case *ast.FunctionLiteral, *ast.ArrowFunctionLiteral, *ast.ClassLiteral:
		// await/yield inside nested function boundaries belong to the inner function.
		return false
	case *ast.AssignExpression:
		return containsAwaitOrYield(n.Left) || containsAwaitOrYield(n.Right)
	case *ast.BinaryExpression:
		return containsAwaitOrYield(n.Left) || containsAwaitOrYield(n.Right)
	case *ast.UnaryExpression:
		return containsAwaitOrYield(n.Operand)
	case *ast.ConditionalExpression:
		return containsAwaitOrYield(n.Test) || containsAwaitOrYield(n.Consequent) || containsAwaitOrYield(n.Alternate)
	case *ast.SequenceExpression:
		for _, e := range n.Sequence {
			if containsAwaitOrYield(e) {
				return true
			}
		}
	case *ast.CallExpression:
		if containsAwaitOrYield(n.Callee) {
			return true
		}
		for _, a := range n.ArgumentList {
			if containsAwaitOrYield(a) {
				return true
			}
		}
	case *ast.NewExpression:
		if containsAwaitOrYield(n.Callee) {
			return true
		}
		for _, a := range n.ArgumentList {
			if containsAwaitOrYield(a) {
				return true
			}
		}
	case *ast.DotExpression:
		return containsAwaitOrYield(n.Left)
	case *ast.PrivateDotExpression:
		return containsAwaitOrYield(n.Left)
	case *ast.BracketExpression:
		return containsAwaitOrYield(n.Left) || containsAwaitOrYield(n.Member)
	case *ast.ArrayLiteral:
		for _, e := range n.Value {
			if containsAwaitOrYield(e) {
				return true
			}
		}
	case *ast.ObjectLiteral:
		for _, p := range n.Value {
			switch prop := p.(type) {
			case *ast.PropertyKeyed:
				if (prop.Computed && containsAwaitOrYield(prop.Key)) || containsAwaitOrYield(prop.Value) {
					return true
				}
			case *ast.SpreadElement:
				if containsAwaitOrYield(prop.Expression) {
					return true
				}
			}
		}
	case *ast.TemplateLiteral:
		if containsAwaitOrYield(n.Tag) {
			return true
		}
		for _, e := range n.Expressions {
			if containsAwaitOrYield(e) {
				return true
			}
		}
	case *ast.SpreadElement:
		return containsAwaitOrYield(n.Expression)
	case *ast.Optional:
		return containsAwaitOrYield(n.Expression)
	case *ast.OptionalChain:
		return containsAwaitOrYield(n.Expression)
	}
	return false
}

func patternDeclaresName(expr ast.Expression, target string) bool {
	if expr == nil {
		return false
	}
	switch n := expr.(type) {
	case *ast.Identifier:
		return n.Name.String() == target
	case *ast.ArrayPattern:
		for _, e := range n.Elements {
			if patternDeclaresName(e, target) {
				return true
			}
		}
		return patternDeclaresName(n.Rest, target)
	case *ast.ObjectPattern:
		for _, p := range n.Properties {
			switch prop := p.(type) {
			case *ast.PropertyShort:
				if prop.Name.Name.String() == target {
					return true
				}
			case *ast.PropertyKeyed:
				if patternDeclaresName(prop.Value, target) {
					return true
				}
			case *ast.SpreadElement:
				if patternDeclaresName(prop.Expression, target) {
					return true
				}
			}
		}
		return patternDeclaresName(n.Rest, target)
	case *ast.AssignExpression:
		return patternDeclaresName(n.Left, target)
	case *ast.SpreadElement:
		return patternDeclaresName(n.Expression, target)
	}
	return false
}

func paramsShadowEval(pl *ast.ParameterList) bool {
	if pl == nil {
		return false
	}
	for _, b := range pl.List {
		if b != nil && patternDeclaresName(b.Target, "eval") {
			return true
		}
	}
	return patternDeclaresName(pl.Rest, "eval")
}

func (r *biRewriter) addEdit(start, end int, repl string) {
	r.edits = append(r.edits, biEdit{start: start, end: end, repl: repl})
}

func (r *biRewriter) walkStmts(stmts []ast.Statement) {
	for _, stmt := range stmts {
		if r.err != nil {
			return
		}
		r.walkStmt(stmt)
	}
}

func (r *biRewriter) walkBindingPattern(target ast.Expression) {
	if target == nil || r.err != nil {
		return
	}
	switch n := target.(type) {
	case *ast.Identifier:
		r.checkName(n.Name.String())
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			r.walkBindingPattern(el)
		}
		r.walkBindingPattern(n.Rest)
	case *ast.ObjectPattern:
		if n.Rest != nil {
			r.err = fmt.Errorf("unsupported object rest pattern")
			return
		}
		for _, p := range n.Properties {
			switch prop := p.(type) {
			case *ast.PropertyKeyed:
				if prop.Computed {
					r.walkExpr(prop.Key)
				}
				r.walkBindingPattern(prop.Value)
			case *ast.PropertyShort:
				r.checkName(prop.Name.Name.String())
				if prop.Initializer != nil {
					r.walkExpr(prop.Initializer)
				}
			case *ast.SpreadElement:
				r.err = fmt.Errorf("unsupported object rest pattern")
				return
			}
		}
	case *ast.AssignExpression:
		r.walkBindingPattern(n.Left)
		r.walkExpr(n.Right)
	case *ast.SpreadElement:
		r.walkBindingPattern(n.Expression)
	default:
		r.walkExpr(target)
	}
}

func (r *biRewriter) walkFunc(fn *ast.FunctionLiteral) {
	if fn == nil || r.err != nil {
		return
	}
	prevShadow := r.evalShadowed
	prevStrict := r.strict
	if fn.Body != nil && hasUseStrictDirective(fn.Body.List) {
		r.strict = true
	}
	r.scopeDepth++
	if fn.Name != nil {
		r.checkName(fn.Name.Name.String())
		if fn.Name.Name.String() == "eval" {
			r.evalShadowed = true
		}
	}
	if paramsShadowEval(fn.ParameterList) {
		r.evalShadowed = true
	}
	var paramRestDecls []string
	var fnTemps []string
	prevTemps := r.scopeTemps
	r.scopeTemps = &fnTemps
	if fn.ParameterList != nil {
		r.walkParamsWithObjectRest(fn.ParameterList, &paramRestDecls)
	}
	if fn.Body != nil {
		r.walkBlockWithPreambleAndVars(fn.Body, paramRestDecls, &fnTemps)
	}
	r.scopeTemps = prevTemps
	r.scopeDepth--
	r.strict = prevStrict
	r.evalShadowed = prevShadow
}

func (r *biRewriter) walkClass(cl *ast.ClassLiteral) {
	if cl == nil || r.err != nil {
		return
	}
	prevShadow := r.evalShadowed
	prevStrict := r.strict
	r.strict = true
	r.scopeDepth++
	if cl.Name != nil {
		r.checkName(cl.Name.Name.String())
		if cl.Name.Name.String() == "eval" {
			r.evalShadowed = true
		}
	}
	if cl.SuperClass != nil {
		r.walkExpr(cl.SuperClass)
	}
	for _, elem := range cl.Body {
		if elem == nil || r.err != nil {
			continue
		}
		switch e := elem.(type) {
		case *ast.FieldDefinition:
			if e.Computed {
				r.walkExpr(e.Key)
			}
			if e.Initializer != nil {
				r.walkExpr(e.Initializer)
			}
		case *ast.MethodDefinition:
			if e.Computed {
				r.walkExpr(e.Key)
			}
			r.walkFunc(e.Body)
		case *ast.ClassStaticBlock:
			if e.Block != nil {
				r.walkStmts(e.Block.List)
			}
		}
	}
	r.scopeDepth--
	r.strict = prevStrict
	r.evalShadowed = prevShadow
}

func (r *biRewriter) walkStmt(stmt ast.Statement) {
	if stmt == nil || r.err != nil {
		return
	}
	switch n := stmt.(type) {
	case *ast.BlockStatement:
		prevShadow := r.evalShadowed
		r.scopeDepth++
		for _, st := range n.List {
			if ld, ok := st.(*ast.LexicalDeclaration); ok {
				for _, b := range ld.List {
					if b != nil && patternDeclaresName(b.Target, "eval") {
						r.evalShadowed = true
					}
				}
			}
		}
		r.walkStmts(n.List)
		r.scopeDepth--
		r.evalShadowed = prevShadow
	case *ast.ExpressionStatement:
		r.walkExpr(n.Expression)
	case *ast.VariableStatement:
		r.walkBindingsWithObjectRest(n.List)
	case *ast.LexicalDeclaration:
		r.walkBindingsWithObjectRest(n.List)
	case *ast.FunctionDeclaration:
		r.walkFunc(n.Function)
	case *ast.ClassDeclaration:
		r.walkClass(n.Class)
	case *ast.ReturnStatement:
		r.walkExpr(n.Argument)
	case *ast.ThrowStatement:
		r.walkExpr(n.Argument)
	case *ast.IfStatement:
		r.walkExpr(n.Test)
		r.walkStmt(n.Consequent)
		r.walkStmt(n.Alternate)
	case *ast.ForStatement:
		r.scopeDepth++
		switch init := n.Initializer.(type) {
		case *ast.ForLoopInitializerExpression:
			r.walkExpr(init.Expression)
		case *ast.ForLoopInitializerLexicalDecl:
			r.walkBindingsWithObjectRest(init.LexicalDeclaration.List)
		case *ast.ForLoopInitializerVarDeclList:
			r.walkBindingsWithObjectRest(init.List)
		}
		r.walkExpr(n.Test)
		r.walkExpr(n.Update)
		r.walkStmt(n.Body)
		r.scopeDepth--
	case *ast.ForInStatement:
		r.scopeDepth++
		r.walkForEachWithObjectRest(n.Into, n.Source, n.Body)
		r.scopeDepth--
	case *ast.ForOfStatement:
		r.scopeDepth++
		r.walkForEachWithObjectRest(n.Into, n.Source, n.Body)
		r.scopeDepth--
	case *ast.WhileStatement:
		r.walkExpr(n.Test)
		r.walkStmt(n.Body)
	case *ast.DoWhileStatement:
		r.walkStmt(n.Body)
		r.walkExpr(n.Test)
	case *ast.SwitchStatement:
		r.walkExpr(n.Discriminant)
		r.scopeDepth++
		for _, c := range n.Body {
			if c == nil || r.err != nil {
				continue
			}
			r.walkExpr(c.Test)
			r.walkStmts(c.Consequent)
		}
		r.scopeDepth--
	case *ast.CaseStatement:
		r.walkExpr(n.Test)
		r.walkStmts(n.Consequent)
	case *ast.TryStatement:
		if n.Body != nil {
			r.scopeDepth++
			r.walkStmts(n.Body.List)
			r.scopeDepth--
		}
		if n.Catch != nil {
			prevShadow := r.evalShadowed
			r.scopeDepth++
			if patternDeclaresName(n.Catch.Parameter, "eval") {
				r.evalShadowed = true
			}
			var catchDecls []string
			r.walkParamTargetWithObjectRest(n.Catch.Parameter, &catchDecls)
			if n.Catch.Body != nil {
				r.walkBlockWithPreamble(n.Catch.Body, catchDecls)
			}
			r.scopeDepth--
			r.evalShadowed = prevShadow
		}
		if n.Finally != nil {
			r.scopeDepth++
			r.walkStmts(n.Finally.List)
			r.scopeDepth--
		}
	case *ast.CatchStatement:
		prevShadow := r.evalShadowed
		r.scopeDepth++
		if patternDeclaresName(n.Parameter, "eval") {
			r.evalShadowed = true
		}
		var catchDecls []string
		r.walkParamTargetWithObjectRest(n.Parameter, &catchDecls)
		if n.Body != nil {
			r.walkBlockWithPreamble(n.Body, catchDecls)
		}
		r.scopeDepth--
		r.evalShadowed = prevShadow
	case *ast.LabelledStatement:
		r.walkStmt(n.Statement)
	case *ast.WithStatement:
		r.scopeDepth++
		mark := len(r.edits)
		oStart, oEnd := r.walkExpr(n.Object)
		oCode := r.render(oStart, oEnd, mark)
		r.edits = r.edits[:mark]
		r.addEdit(oStart, oEnd, r.helperName+".w("+oCode+")")
		r.walkStmt(n.Body)
		r.scopeDepth--
	}
}

func (r *biRewriter) walkAssignTarget(expr ast.Expression) (int, int) {
	if expr == nil || r.err != nil {
		return 0, 0
	}
	switch n := expr.(type) {
	case *ast.Identifier:
		r.checkName(n.Name.String())
		return int(n.Idx0()) - 1, int(n.Idx1()) - 1
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			r.walkAssignTarget(el)
		}
		r.walkAssignTarget(n.Rest)
		return int(n.Idx0()) - 1, int(n.Idx1()) - 1
	case *ast.ObjectPattern:
		if n.Rest != nil {
			r.err = fmt.Errorf("unsupported object rest pattern")
			return int(n.Idx0()) - 1, int(n.Idx1()) - 1
		}
		for _, p := range n.Properties {
			switch prop := p.(type) {
			case *ast.PropertyKeyed:
				if prop.Computed {
					r.walkExpr(prop.Key)
				}
				r.walkAssignTarget(prop.Value)
			case *ast.PropertyShort:
				r.checkName(prop.Name.Name.String())
				if prop.Initializer != nil {
					r.walkExpr(prop.Initializer)
				}
			case *ast.SpreadElement:
				r.err = fmt.Errorf("unsupported object rest pattern")
				return int(n.Idx0()) - 1, int(n.Idx1()) - 1
			}
		}
		return int(n.Idx0()) - 1, int(n.Idx1()) - 1
	case *ast.AssignExpression:
		r.walkAssignTarget(n.Left)
		r.walkExpr(n.Right)
		return int(n.Idx0()) - 1, int(n.Idx1()) - 1
	case *ast.SpreadElement:
		r.walkAssignTarget(n.Expression)
		return int(n.Idx0()) - 1, int(n.Idx1()) - 1
	default:
		return r.walkExpr(expr)
	}
}

func (r *biRewriter) rewriteDirectEvalCall(n *ast.CallExpression) (int, int) {
	start := int(n.Idx0()) - 1
	end := int(n.Idx1()) - 1
	if len(n.ArgumentList) == 0 {
		return start, end
	}
	hasAwaitOrYield := false
	hasSpread := false
	for _, a := range n.ArgumentList {
		if containsAwaitOrYield(a) {
			hasAwaitOrYield = true
		}
		if _, isSp := a.(*ast.SpreadElement); isSp {
			hasSpread = true
		}
	}
	useDirectArrow := !r.strict && (r.scopeDepth > 0 || r.isInsideDirectEval) && !hasAwaitOrYield
	h := r.helperName
	directArrow := "(eval, " + h + "_a) => eval(" + h + "_a)"

	evalCheck := "eval === " + h + ".wE"
	if r.isInsideDirectEval {
		evalCheck = h + ".i(eval)"
	}

	if hasSpread {
		var sb strings.Builder
		for i, a := range n.ArgumentList {
			if i > 0 {
				sb.WriteString(", ")
			}
			mark := len(r.edits)
			as, ae := r.walkExpr(a)
			ac := r.render(as, ae, mark)
			r.edits = r.edits[:mark]
			if _, isSp := a.(*ast.SpreadElement); isSp {
				sb.WriteString("...(")
				sb.WriteString(ac)
				sb.WriteString(")")
			} else {
				sb.WriteString(ac)
			}
		}
		if useDirectArrow {
			arrArg := h + ".ea([" + sb.String() + "], false)"
			r.addEdit(start, end, "("+evalCheck+" ? "+h+".d("+directArrow+", ..."+arrArg+") : eval(..."+arrArg+"))")
		} else if r.isInsideDirectEval {
			r.addEdit(start, end, h+".wE(..."+h+".ea(["+sb.String()+"], false))")
		} else {
			r.addEdit(start, end, "eval(..."+h+".ea(["+sb.String()+"], false))")
		}
		return start, end
	}

	mark0 := len(r.edits)
	a0s, a0e := r.walkExpr(n.ArgumentList[0])
	a0Code := r.render(a0s, a0e, mark0)
	r.edits = r.edits[:mark0]

	var rest strings.Builder
	for i := 1; i < len(n.ArgumentList); i++ {
		mark := len(r.edits)
		as, ae := r.walkExpr(n.ArgumentList[i])
		ac := r.render(as, ae, mark)
		r.edits = r.edits[:mark]
		rest.WriteString(", ")
		rest.WriteString(ac)
	}
	if useDirectArrow {
		r.addEdit(start, end, "("+evalCheck+" ? "+h+".d("+directArrow+", "+a0Code+rest.String()+") : eval("+a0Code+rest.String()+"))")
	} else if r.isInsideDirectEval {
		// wrappedEval already rewrites its source argument; do not pre-rewrite with h.e.
		r.addEdit(start, end, h+".wE("+a0Code+rest.String()+")")
	} else {
		// globalThis.eval is wrappedEval, which already rewrites its source argument once.
		r.addEdit(start, end, "eval("+a0Code+rest.String()+")")
	}
	return start, end
}

func (r *biRewriter) walkExpr(expr ast.Expression) (int, int) {
	if expr == nil || r.err != nil {
		return 0, 0
	}
	rawStart := int(expr.Idx0()) - 1
	rawEnd := int(expr.Idx1()) - 1
	switch n := expr.(type) {
	case *ast.Identifier:
		name := n.Name.String()
		r.checkName(name)
		if r.isInsideDirectEval && !r.evalShadowed && name == "eval" {
			r.addEdit(rawStart, rawEnd, r.helperName+".wE")
		}
		return rawStart, rawEnd

	case *ast.NumberLiteral:
		if r.rewriteBigInt {
			if bi, ok := n.Value.(*big.Int); ok && int64(bi.BitLen()) > r.maxBits {
				r.addEdit(rawStart, rawEnd, r.helperName+".x()")
			}
		}
		return rawStart, rawEnd

	case *ast.BinaryExpression:
		if r.rewriteBigInt {
			if method, opStr, ok := biBinaryHelper(n.Operator); ok {
			lMark := len(r.edits)
			lStart, lEnd := r.walkExpr(n.Left)
			leftCode := r.render(lStart, lEnd, lMark)
			r.edits = r.edits[:lMark]

			rMark := len(r.edits)
			rStart, rEnd := r.walkExpr(n.Right)
			rightCode := r.render(rStart, rEnd, rMark)
			r.edits = r.edits[:rMark]

			pStart, pEnd, afterL, beforeR := r.expandBinarySpan(lStart, lEnd, rStart, rEnd, opStr)
			fullLeft := r.src[pStart:lStart] + leftCode + r.src[lEnd:afterL]
			fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
				r.addEdit(pStart, pEnd, r.helperName+"."+method+"("+fullLeft+" , "+fullRight+")")
				return pStart, pEnd
			}
		}
		lStart, lEnd := r.walkExpr(n.Left)
		rStart, rEnd := r.walkExpr(n.Right)
		pStart, pEnd, _, _ := r.expandBinarySpan(lStart, lEnd, rStart, rEnd, n.Operator.String())
		return pStart, pEnd

	case *ast.AssignExpression:
		if n.Operator == token.ASSIGN && patternHasObjectRest(n.Left) {
			return r.rewriteObjectRestAssign(n, rawStart, rawEnd)
		}
		if method, opStr, ok := biAssignHelper(n.Operator); ok && r.rewriteBigInt {
			h := r.helperName
			// Simple identifier target: x = h.op(x, rhs). Arg 0 reads old x before rhs runs.
			if id, isID := n.Left.(*ast.Identifier); isID {
				name := id.Name.String()
				r.checkName(name)
				lStart, lEnd := int(id.Idx0())-1, int(id.Idx1())-1
				rMark := len(r.edits)
				rStart, rEnd := r.walkExpr(n.Right)
				rightCode := r.render(rStart, rEnd, rMark)
				r.edits = r.edits[:rMark]
				pStart, pEnd, _, beforeR := r.expandBinarySpan(lStart, lEnd, rStart, rEnd, opStr)
				fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
				r.addEdit(pStart, pEnd, name+" = "+h+"."+method+"("+name+" , "+fullRight+")")
				return pStart, pEnd
			}
			// Member targets: use arrow IIFE to preserve single evaluation order unless rhs has await/yield.
			if !containsAwaitOrYield(n.Right) {
				if dot, isDot := n.Left.(*ast.DotExpression); isDot {
					if _, isSuper := dot.Left.(*ast.SuperExpression); !isSuper {
						oMark := len(r.edits)
						oStart, oEnd := r.walkExpr(dot.Left)
						oCode := r.render(oStart, oEnd, oMark)
						r.edits = r.edits[:oMark]
						oStart = r.expandCloseLeft(oStart, oEnd, int(dot.Identifier.Idx)-1)
						lEnd := int(dot.Idx1()) - 1
						rMark := len(r.edits)
						rStart, rEnd := r.walkExpr(n.Right)
						rightCode := r.render(rStart, rEnd, rMark)
						r.edits = r.edits[:rMark]
						pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
						fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
						prop := dot.Identifier.Name.String()
						tmpO := h + "_o"
						r.addEdit(pStart, pEnd, "(("+tmpO+") => "+tmpO+"."+prop+" = "+h+"."+method+"("+tmpO+"."+prop+" , "+fullRight+"))("+h+".o("+oCode+"))")
						return pStart, pEnd
					}
				}
				if pdot, isPDot := n.Left.(*ast.PrivateDotExpression); isPDot {
					oMark := len(r.edits)
					oStart, oEnd := r.walkExpr(pdot.Left)
					oCode := r.render(oStart, oEnd, oMark)
					r.edits = r.edits[:oMark]
					oStart = r.expandCloseLeft(oStart, oEnd, int(pdot.Identifier.Idx)-1)
					lEnd := int(pdot.Idx1()) - 1
					rMark := len(r.edits)
					rStart, rEnd := r.walkExpr(n.Right)
					rightCode := r.render(rStart, rEnd, rMark)
					r.edits = r.edits[:rMark]
					pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
					fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
					prop := "#" + pdot.Identifier.Name.String()
					tmpO := h + "_o"
					r.addEdit(pStart, pEnd, "(("+tmpO+") => "+tmpO+"."+prop+" = "+h+"."+method+"("+tmpO+"."+prop+" , "+fullRight+"))("+h+".o("+oCode+"))")
					return pStart, pEnd
				}
				if br, isBr := n.Left.(*ast.BracketExpression); isBr {
					if _, isSuper := br.Left.(*ast.SuperExpression); !isSuper {
						oMark := len(r.edits)
						oStart, oEnd := r.walkExpr(br.Left)
						oCode := r.render(oStart, oEnd, oMark)
						r.edits = r.edits[:oMark]
						oStart = r.expandCloseLeft(oStart, oEnd, int(br.LeftBracket)-1)
						kMark := len(r.edits)
						kStart, kEnd := r.walkExpr(br.Member)
						kCode := r.render(kStart, kEnd, kMark)
						r.edits = r.edits[:kMark]
						lEnd := int(br.Idx1()) - 1
						rMark := len(r.edits)
						rStart, rEnd := r.walkExpr(n.Right)
						rightCode := r.render(rStart, rEnd, rMark)
						r.edits = r.edits[:rMark]
						pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
						fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
						tmpO := h + "_o"
						tmpK := h + "_k"
						r.addEdit(pStart, pEnd, "(("+tmpO+", "+tmpK+") => "+tmpO+"["+tmpK+"] = "+h+"."+method+"("+tmpO+"["+tmpK+"] , "+fullRight+"))("+h+".o("+oCode+"), "+h+".k("+kCode+"))")
						return pStart, pEnd
					}
				}
			}
			// Single-evaluation fallback for super.* / super[k] or RHS containing await/yield
			// using function-scoped hoisted temp vars so targets evaluate once even across suspension.
			if dot, isDot := n.Left.(*ast.DotExpression); isDot {
				prop := dot.Identifier.Name.String()
				if _, isSuper := dot.Left.(*ast.SuperExpression); isSuper {
					lStart, lEnd := int(dot.Idx0())-1, int(dot.Idx1())-1
					rMark := len(r.edits)
					rStart, rEnd := r.walkExpr(n.Right)
					rightCode := r.render(rStart, rEnd, rMark)
					r.edits = r.edits[:rMark]
					pStart, pEnd, _, beforeR := r.expandBinarySpan(lStart, lEnd, rStart, rEnd, opStr)
					fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
					tmpV := r.allocScopeTemp()
					r.addEdit(pStart, pEnd, "(("+tmpV+" = super."+prop+"), (super."+prop+" = "+h+"."+method+"("+tmpV+" , "+fullRight+")))")
					return pStart, pEnd
				}
				oMark := len(r.edits)
				oStart, oEnd := r.walkExpr(dot.Left)
				oCode := r.render(oStart, oEnd, oMark)
				r.edits = r.edits[:oMark]
				oStart = r.expandCloseLeft(oStart, oEnd, int(dot.Identifier.Idx)-1)
				lEnd := int(dot.Idx1()) - 1
				rMark := len(r.edits)
				rStart, rEnd := r.walkExpr(n.Right)
				rightCode := r.render(rStart, rEnd, rMark)
				r.edits = r.edits[:rMark]
				pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
				fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
				tmpO := r.allocScopeTemp()
				tmpV := r.allocScopeTemp()
				r.addEdit(pStart, pEnd, "(("+tmpO+" = "+h+".o("+oCode+")), ("+tmpV+" = "+tmpO+"."+prop+"), ("+tmpO+"."+prop+" = "+h+"."+method+"("+tmpV+" , "+fullRight+")))")
				return pStart, pEnd
			}
			if pdot, isPDot := n.Left.(*ast.PrivateDotExpression); isPDot {
				oMark := len(r.edits)
				oStart, oEnd := r.walkExpr(pdot.Left)
				oCode := r.render(oStart, oEnd, oMark)
				r.edits = r.edits[:oMark]
				oStart = r.expandCloseLeft(oStart, oEnd, int(pdot.Identifier.Idx)-1)
				lEnd := int(pdot.Idx1()) - 1
				rMark := len(r.edits)
				rStart, rEnd := r.walkExpr(n.Right)
				rightCode := r.render(rStart, rEnd, rMark)
				r.edits = r.edits[:rMark]
				pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
				fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
				prop := "#" + pdot.Identifier.Name.String()
				tmpO := r.allocScopeTemp()
				tmpV := r.allocScopeTemp()
				r.addEdit(pStart, pEnd, "(("+tmpO+" = "+h+".o("+oCode+")), ("+tmpV+" = "+tmpO+"."+prop+"), ("+tmpO+"."+prop+" = "+h+"."+method+"("+tmpV+" , "+fullRight+")))")
				return pStart, pEnd
			}
			if br, isBr := n.Left.(*ast.BracketExpression); isBr {
				if _, isSuper := br.Left.(*ast.SuperExpression); isSuper {
					oStart := int(br.Left.Idx0()) - 1
					kMark := len(r.edits)
					kStart, kEnd := r.walkExpr(br.Member)
					kCode := r.render(kStart, kEnd, kMark)
					r.edits = r.edits[:kMark]
					lEnd := int(br.Idx1()) - 1
					rMark := len(r.edits)
					rStart, rEnd := r.walkExpr(n.Right)
					rightCode := r.render(rStart, rEnd, rMark)
					r.edits = r.edits[:rMark]
					pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
					fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
					tmpK := r.allocScopeTemp()
					tmpV := r.allocScopeTemp()
					r.addEdit(pStart, pEnd, "(("+tmpK+" = "+h+".k("+kCode+")), ("+tmpV+" = super["+tmpK+"]), (super["+tmpK+"] = "+h+"."+method+"("+tmpV+" , "+fullRight+")))")
					return pStart, pEnd
				}
				oMark := len(r.edits)
				oStart, oEnd := r.walkExpr(br.Left)
				oCode := r.render(oStart, oEnd, oMark)
				r.edits = r.edits[:oMark]
				oStart = r.expandCloseLeft(oStart, oEnd, int(br.LeftBracket)-1)
				kMark := len(r.edits)
				kStart, kEnd := r.walkExpr(br.Member)
				kCode := r.render(kStart, kEnd, kMark)
				r.edits = r.edits[:kMark]
				lEnd := int(br.Idx1()) - 1
				rMark := len(r.edits)
				rStart, rEnd := r.walkExpr(n.Right)
				rightCode := r.render(rStart, rEnd, rMark)
				r.edits = r.edits[:rMark]
				pStart, pEnd, _, beforeR := r.expandBinarySpan(oStart, lEnd, rStart, rEnd, opStr)
				fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
				tmpO := r.allocScopeTemp()
				tmpK := r.allocScopeTemp()
				tmpV := r.allocScopeTemp()
				r.addEdit(pStart, pEnd, "(("+tmpO+" = "+h+".o("+oCode+")), ("+tmpK+" = "+h+".k("+kCode+")), ("+tmpV+" = "+tmpO+"["+tmpK+"]), ("+tmpO+"["+tmpK+"] = "+h+"."+method+"("+tmpV+" , "+fullRight+")))")
				return pStart, pEnd
			}
			// Fallback for any other non-member assignment target.
			lMark := len(r.edits)
			lStart, lEnd := r.walkAssignTarget(n.Left)
			leftCode := r.render(lStart, lEnd, lMark)
			r.edits = r.edits[:lMark]
			rMark := len(r.edits)
			rStart, rEnd := r.walkExpr(n.Right)
			rightCode := r.render(rStart, rEnd, rMark)
			r.edits = r.edits[:rMark]
			pStart, pEnd, afterL, beforeR := r.expandBinarySpan(lStart, lEnd, rStart, rEnd, opStr)
			fullLeft := r.src[pStart:lStart] + leftCode + r.src[lEnd:afterL]
			fullRight := r.src[beforeR:rStart] + rightCode + r.src[rEnd:pEnd]
			r.addEdit(pStart, pEnd, fullLeft+" = "+h+"."+method+"("+fullLeft+" , "+fullRight+")")
			return pStart, pEnd
		}
		lStart, lEnd := r.walkAssignTarget(n.Left)
		rStart, rEnd := r.walkExpr(n.Right)
		pStart, pEnd, _, _ := r.expandBinarySpan(lStart, lEnd, rStart, rEnd, n.Operator.String())
		return pStart, pEnd

	case *ast.CallExpression:
		if r.rewriteBigInt {
			if id, isID := n.Callee.(*ast.Identifier); isID && id.Name.String() == "eval" && !r.evalShadowed {
				return r.rewriteDirectEvalCall(n)
			}
		}
		cs, ce := r.walkExpr(n.Callee)
		pStart := r.expandCloseLeft(cs, ce, int(n.LeftParenthesis)-1)
		for _, a := range n.ArgumentList {
			r.walkExpr(a)
		}
		return pStart, rawEnd

	case *ast.DotExpression:
		ls, le := r.walkExpr(n.Left)
		pStart := r.expandCloseLeft(ls, le, int(n.Identifier.Idx)-1)
		return pStart, rawEnd

	case *ast.PrivateDotExpression:
		ls, le := r.walkExpr(n.Left)
		pStart := r.expandCloseLeft(ls, le, int(n.Identifier.Idx)-1)
		return pStart, rawEnd

	case *ast.BracketExpression:
		ls, le := r.walkExpr(n.Left)
		pStart := r.expandCloseLeft(ls, le, int(n.LeftBracket)-1)
		r.walkExpr(n.Member)
		return pStart, rawEnd

	case *ast.UnaryExpression:
		if n.Postfix {
			os, oe := r.walkAssignTarget(n.Operand)
			pStart := r.expandCloseLeft(os, oe, int(n.Idx1())-1)
			return pStart, rawEnd
		}
		var os, oe int
		if n.Operator == token.INCREMENT || n.Operator == token.DECREMENT || n.Operator == token.DELETE {
			os, oe = r.walkAssignTarget(n.Operand)
		} else {
			os, oe = r.walkExpr(n.Operand)
		}
		pEnd := r.expandOpenRight(rawStart, os, oe)
		return rawStart, pEnd

	case *ast.ConditionalExpression:
		ts, te := r.walkExpr(n.Test)
		cs, ce := r.walkExpr(n.Consequent)
		as, ae := r.walkExpr(n.Alternate)
		pStart, _, _, _ := r.expandBinarySpan(ts, te, cs, ce, "?")
		_, pEnd, _, _ := r.expandBinarySpan(cs, ce, as, ae, ":")
		return pStart, pEnd

	case *ast.SequenceExpression:
		if len(n.Sequence) == 0 {
			return rawStart, rawEnd
		}
		prevS, prevE := r.walkExpr(n.Sequence[0])
		pStart := prevS
		pEnd := prevE
		for i := 1; i < len(n.Sequence); i++ {
			ns, ne := r.walkExpr(n.Sequence[i])
			ps, pe, _, _ := r.expandBinarySpan(prevS, prevE, ns, ne, ",")
			if i == 1 {
				pStart = ps
			}
			pEnd = pe
			prevS, prevE = ns, ne
		}
		return pStart, pEnd

	case *ast.NewExpression:
		cs, ce := r.walkExpr(n.Callee)
		pEnd := r.expandOpenRight(int(n.New)-1, cs, ce)
		if n.RightParenthesis > 0 {
			pEnd = int(n.RightParenthesis)
		}
		for _, a := range n.ArgumentList {
			r.walkExpr(a)
		}
		return rawStart, pEnd

	case *ast.ArrayLiteral:
		for _, el := range n.Value {
			r.walkExpr(el)
		}
		return rawStart, rawEnd

	case *ast.ObjectLiteral:
		if objectLiteralHasSpread(n) {
			return r.rewriteObjectLiteralSpread(n, rawStart, rawEnd)
		}
		r.walkObjectLiteralProps(n.Value)
		return rawStart, rawEnd

	case *ast.FunctionLiteral:
		r.walkFunc(n)
		return rawStart, rawEnd

	case *ast.ArrowFunctionLiteral:
		prevShadow := r.evalShadowed
		prevStrict := r.strict
		if blk, ok := n.Body.(*ast.BlockStatement); ok && hasUseStrictDirective(blk.List) {
			r.strict = true
		}
		r.scopeDepth++
		if paramsShadowEval(n.ParameterList) {
			r.evalShadowed = true
		}
		var paramRestDecls []string
		var fnTemps []string
		prevTemps := r.scopeTemps
		r.scopeTemps = &fnTemps
		if n.ParameterList != nil {
			r.walkParamsWithObjectRest(n.ParameterList, &paramRestDecls)
		}
		switch body := n.Body.(type) {
		case *ast.BlockStatement:
			r.walkBlockWithPreambleAndVars(body, paramRestDecls, &fnTemps)
		case *ast.ExpressionBody:
			r.walkExprBodyWithPreambleAndVars(body, paramRestDecls, &fnTemps)
		}
		r.scopeTemps = prevTemps
		r.scopeDepth--
		r.strict = prevStrict
		r.evalShadowed = prevShadow
		return rawStart, rawEnd

	case *ast.ClassLiteral:
		r.walkClass(n)
		return rawStart, rawEnd

	case *ast.TemplateLiteral:
		r.walkExpr(n.Tag)
		for _, e := range n.Expressions {
			r.walkExpr(e)
		}
		return rawStart, rawEnd

	case *ast.SpreadElement:
		r.walkExpr(n.Expression)
		return rawStart, rawEnd

	case *ast.Optional:
		return r.walkExpr(n.Expression)

	case *ast.OptionalChain:
		return r.walkExpr(n.Expression)

	case *ast.AwaitExpression:
		os, oe := r.walkExpr(n.Argument)
		pEnd := r.expandOpenRight(rawStart, os, oe)
		return rawStart, pEnd

	case *ast.YieldExpression:
		if n.Argument != nil {
			os, oe := r.walkExpr(n.Argument)
			pEnd := r.expandOpenRight(rawStart, os, oe)
			return rawStart, pEnd
		}
		return rawStart, rawEnd

	case *ast.MetaProperty:
		s := rawStart
		if n.Meta != nil && n.Meta.Idx > 0 {
			s = int(n.Meta.Idx0()) - 1
		}
		e := rawEnd
		if n.Property != nil && n.Property.Idx > 0 {
			e = int(n.Property.Idx1()) - 1
		}
		return s, e

	case *ast.Binding:
		r.walkBindingPattern(n.Target)
		r.walkExpr(n.Initializer)
		return rawStart, rawEnd

	case *ast.ArrayPattern, *ast.ObjectPattern:
		return r.walkAssignTarget(n)

	default:
		return rawStart, rawEnd
	}
}
