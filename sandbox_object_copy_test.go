package main

import (
	"strings"
	"testing"

	"github.com/dop251/goja"
)

func TestObjectCopyStringSpreadRestAndAssignMax(t *testing.T) {
	ws := t.TempDir()
	code := `
		const empty = { ..."" };
		const shortObj = { ..."hi" };
		const { 0: first, ...rest } = "abc";
		({
			emptyKeys: Object.keys(empty).length,
			short0: shortObj[0],
			short1: shortObj[1],
			shortLen: Object.keys(shortObj).length,
			first,
			restKeys: Object.keys(rest).sort().join(","),
			rest1: rest[1],
			rest2: rest[2],
		});
	`
	res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: code})
	if res.Error != "" {
		t.Fatalf("string spread/rest failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["emptyKeys"] != int64(0) || m["short0"] != "h" || m["short1"] != "i" || m["shortLen"] != int64(2) ||
		m["first"] != "a" || m["restKeys"] != "1,2" || m["rest1"] != "b" || m["rest2"] != "c" {
		t.Fatalf("unexpected string spread/rest result: %+v", m)
	}

	// Hit *copied >= assignMax mid-loop in copyEnumerableDataProps for primitive strings.
	vm := goja.New()
	budget := newVMRegExpBudget()
	rangeCtor := budget.ensureRangeErrorCtor(vm)
	getTAMeta := lazyTAMetaGetter(budget)
	target := vm.NewObject()
	var copied int64
	err := tryGoja(vm, func() {
		copyEnumerableDataProps(
			vm, rangeCtor, getTAMeta, budget,
			budget.ensureReflectOwnKeys(vm), nil,
			1024, 3, "object rest",
			target, vm.ToValue("abcde"),
			map[string]bool{"nonIndex1": true, "nonIndex2": true}, nil,
			&copied,
		)
	})
	if err == nil || !strings.Contains(err.Error(), "RangeError") {
		t.Fatalf("expected RangeError on mid-loop assignMax cap, got %v (copied=%d)", err, copied)
	}
	if copied != 3 {
		t.Fatalf("expected copied=3 when hitting assignMax=3 mid-loop, got %d", copied)
	}
}

func TestObjectCopySpreadLiteralFormsAndForOfRest(t *testing.T) {
	ws := t.TempDir()
	code := `
		let keyCalls = 0;
		const dynKey = () => { keyCalls++; return "dyn"; };
		const sh = 9;
		const base = { x: 1, y: 2 };
		const leadAndTrail = { pre: 0, ...base, sh, idKey: 3, 2: "two", [dynKey()]: 4 };
		const protoStr = { ...base, "__proto__": { inheritedVal: 7 } };

		let exA = 0, exR = null;
		for ({ a: exA, ...exR } of [{ a: 1, b: 10 }, { a: 2, b: 20 }]) {}

		let varSum = 0;
		for (var { a: va, ...vr } of [{ a: 3, c: 30 }]) { varSum += va + vr.c; }

		let singleSum = 0;
		for (const { a: sa, ...sr } of [{ a: 4, d: 40 }, { a: 5, d: 50 }]) singleSum += sa + sr.d;

		const noSpread = { plain: 1, nested: 2 };
		({
			pre: leadAndTrail.pre,
			x: leadAndTrail.x,
			sh: leadAndTrail.sh,
			idKey: leadAndTrail.idKey,
			numKey: leadAndTrail[2],
			dyn: leadAndTrail.dyn,
			keyCalls,
			protoInherited: protoStr.inheritedVal,
			protoOwn: Object.prototype.hasOwnProperty.call(protoStr, "__proto__"),
			exA,
			exRB: exR.b,
			varSum,
			singleSum,
			noSpreadPlain: noSpread.plain,
		});
	`
	res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: code})
	if res.Error != "" {
		t.Fatalf("spread literal / for-of rest test failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["pre"] != int64(0) || m["x"] != int64(1) || m["sh"] != int64(9) || m["idKey"] != int64(3) ||
		m["numKey"] != "two" || m["dyn"] != int64(4) || m["keyCalls"] != int64(1) ||
		m["protoInherited"] != int64(7) || m["protoOwn"] != false ||
		m["exA"] != int64(2) || m["exRB"] != int64(20) || m["varSum"] != int64(33) ||
		m["singleSum"] != int64(99) || m["noSpreadPlain"] != int64(1) {
		t.Fatalf("unexpected spread/for-of result: %+v", m)
	}
}

func TestInstallObjectCopyAllocLimitsHelperKeyAndReuse(t *testing.T) {
	// Guarded nil/zero inputs must be safe no-ops.
	installObjectCopyAllocLimits(nil, 1024, nil)

	vm := goja.New()
	budget := newVMRegExpBudget()
	installObjectCopyAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	if budget.helperObj == nil {
		t.Fatalf("expected budget.helperObj to be initialized")
	}
	helperName := budget.ensureBigIntHelperName()
	// Re-installing must reuse budget.helperObj cleanly.
	firstHelper := budget.helperObj
	installObjectCopyAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	if budget.helperObj != firstHelper {
		t.Fatalf("expected second installObjectCopyAllocLimits call to reuse helperObj")
	}

	v, err := vm.RunString(`
		(() => {
			const sym = Symbol("k");
			const toPrimSym = { [Symbol.toPrimitive]() { return sym; } };
			const toStrObj = { toString() { return "objKey"; } };
			const helper = globalThis["` + helperName + `"];
			return {
				symSame: helper.k(sym) === sym,
				strVal: helper.k("abc"),
				primSymSame: helper.k(toPrimSym) === sym,
				objStr: helper.k(toStrObj),
			};
		})();
	`)
	if err != nil {
		t.Fatalf("h.k helper evaluation failed: %v", err)
	}
	m := v.Export().(map[string]any)
	if m["symSame"] != true || m["strVal"] != "abc" || m["primSymSame"] != true || m["objStr"] != "objKey" {
		t.Fatalf("unexpected h.k helper results: %+v", m)
	}
}
