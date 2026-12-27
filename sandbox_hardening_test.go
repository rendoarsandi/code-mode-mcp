package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanASTHardening(t *testing.T) {
	tests := []struct {
		name string
		code string
		want vmHardeningFlags
	}{
		{
			name: "plain_code_read",
			code: `const txt = fs.read("sample.txt"); const lines = txt.split("\n"); lines.length`,
			want: 0,
		},
		{
			name: "plain_functions_and_loops",
			code: `function sum(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s; } sum(10)`,
			want: 0,
		},
		{
			name: "regex_literal",
			code: `/foo/.test("foo")`,
			want: hardeningRegExp,
		},
		{
			name: "new_RegExp",
			code: `new RegExp("a+").test("aaa")`,
			want: hardeningRegExp,
		},
		{
			name: "string_match_implicit_regexp",
			code: `"abc".match("a+")`,
			want: hardeningRegExp,
		},
		{
			name: "string_matchAll_implicit_regexp",
			code: `Array.from("abc".matchAll("a"))`,
			want: hardeningRegExp,
		},
		{
			name: "string_search_implicit_regexp",
			code: `"abc".search("b")`,
			want: hardeningRegExp,
		},
		{
			name: "json_stringify",
			code: `JSON.stringify({ a: 1 })`,
			want: hardeningJSON,
		},
		{
			name: "arraybuffer",
			code: `new ArrayBuffer(16)`,
			want: hardeningTypedArray,
		},
		{
			name: "uint8array",
			code: `new Uint8Array(8)`,
			want: hardeningTypedArray,
		},
		{
			name: "bracket_expression_fails_closed",
			code: `globalThis["Uint8Array"]`,
			want: hardeningAll,
		},
		{
			name: "eval_fails_closed",
			code: `eval("1 + 1")`,
			want: hardeningAll,
		},
		{
			name: "Function_fails_closed",
			code: `Function("return 1")()`,
			want: hardeningAll,
		},
		{
			name: "Reflect_fails_closed",
			code: `Reflect.get(globalThis, "JSON")`,
			want: hardeningAll,
		},
		{
			name: "Proxy_fails_closed",
			code: `new Proxy({}, {})`,
			want: hardeningAll,
		},
		{
			name: "with_statement_fails_closed",
			code: `with ({ a: 1 }) { a }`,
			want: hardeningAll,
		},
		{
			name: "Object_getOwnPropertyDescriptor_fails_closed",
			code: `Object.getOwnPropertyDescriptor(globalThis, "JSON")`,
			want: hardeningAll,
		},
		{
			name: "Object_getOwnPropertyNames_fails_closed",
			code: `Object.getOwnPropertyNames(globalThis)`,
			want: hardeningAll,
		},
		{
			name: "Object_keys_fails_closed",
			code: `Object.keys({})`,
			want: hardeningAll,
		},
		{
			name: "Object_values_fails_closed",
			code: `Object.values({})`,
			want: hardeningAll,
		},
		{
			name: "Object_entries_fails_closed",
			code: `Object.entries({})`,
			want: hardeningAll,
		},
		{
			name: "Object_getPrototypeOf_fails_closed",
			code: `Object.getPrototypeOf({})`,
			want: hardeningAll,
		},
		{
			name: "constructor_fails_closed",
			code: `({}).constructor`,
			want: hardeningAll,
		},
		{
			name: "destructuring_shorthand_from_globalThis",
			code: `const { Uint8Array } = globalThis; Uint8Array`,
			want: hardeningTypedArray,
		},
		{
			name: "destructuring_computed_key_fails_closed",
			code: `const k = "Uint8Array"; const { [k]: U } = globalThis; U`,
			want: hardeningAll,
		},
		{
			name: "top_level_return_with_regex",
			code: `return /abc/.test("abc")`,
			want: hardeningRegExp,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prog, _, got, err := compileScript(tc.code)
			if err != nil {
				t.Fatalf("compileScript(%q) unexpected error: %v", tc.code, err)
			}
			if prog == nil {
				t.Fatalf("compileScript(%q) returned nil program", tc.code)
			}
			if got != tc.want {
				t.Fatalf("compileScript(%q) hardening = %04b, want %04b", tc.code, got, tc.want)
			}
		})
	}
}

func TestASTGatedHardeningEnforcesAllocAndReDoS(t *testing.T) {
	tmp := t.TempDir()
	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	t.Run("alloc_caps_all_groups_and_dynamic_bypasses", func(t *testing.T) {
		cases := []struct {
			name        string
			code        string
			wantBuiltin string
		}{
			{
				name:        "JSON.stringify",
				code:        `const s = "a".repeat(1024 * 1024); JSON.stringify([s,s,s,s,s,s,s,s,s,s,s,s,s,s,s,s,s])`,
				wantBuiltin: "JSON.stringify",
			},
			{
				name:        "ArrayBuffer",
				code:        `new ArrayBuffer(17 * 1024 * 1024)`,
				wantBuiltin: "ArrayBuffer",
			},
			{
				name:        "dynamic_globalThis_bracket_Uint8Array",
				code:        `new globalThis["Uint8Array"](17 * 1024 * 1024)`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "dynamic_eval_Uint8Array",
				code:        `eval("new Uint8Array(17 * 1024 * 1024)")`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "dynamic_Function_Uint8Array",
				code:        `Function("return new Uint8Array(17 * 1024 * 1024)")()`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "dynamic_Reflect_get_Uint8Array",
				code:        `const C = Reflect.get(globalThis, "Uint8Array"); new C(17 * 1024 * 1024)`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "dynamic_Proxy_Uint8Array",
				code:        `const P = new Proxy(globalThis, {}); new P.Uint8Array(17 * 1024 * 1024)`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "dynamic_with_Uint8Array",
				code:        `with (globalThis) { new Uint8Array(17 * 1024 * 1024) }`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "dynamic_Object_getOwnPropertyDescriptor_ArrayBuffer",
				code:        `const C = Object.getOwnPropertyDescriptor(globalThis, "ArrayBuffer").value; new C(17 * 1024 * 1024)`,
				wantBuiltin: "ArrayBuffer",
			},
		}

		for _, spec := range standardTypedArrays {
			overElems := defaultMaxJSAllocBytes/spec.elemSize + 1
			cases = append(cases, struct {
				name        string
				code        string
				wantBuiltin string
			}{
				name:        "TypedArray_" + spec.name,
				code:        fmt.Sprintf(`new %s(%d)`, spec.name, overElems),
				wantBuiltin: spec.name,
			})
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  true,
					TimeoutMs: 2000,
					Code:      tc.code,
				})
				if res.Error == "" {
					t.Fatalf("expected RangeError for %s, got result: %#v", tc.code, res.Result)
				}
				if !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("expected RangeError, got: %s", res.Error)
				}
				if !strings.Contains(res.Error, tc.wantBuiltin) {
					t.Fatalf("expected builtin %q in error, got: %s", tc.wantBuiltin, res.Error)
				}
				if !strings.Contains(res.Error, limitStr) {
					t.Fatalf("expected limit %q in error, got: %s", limitStr, res.Error)
				}
			})
		}
	})

	t.Run("redos_timeout_guards", func(t *testing.T) {
		redosCases := []struct {
			name string
			code string
		}{
			{
				name: "regex_literal",
				code: `/(a+)+(?=b)/.test("a".repeat(32) + "!")`,
			},
			{
				name: "new_RegExp",
				code: `new RegExp("(a+)+(?=b)").test("a".repeat(32) + "!")`,
			},
			{
				name: "string_match_implicit_regexp",
				code: `("a".repeat(32) + "!").match("(a+)+(?=b)")`,
			},
			{
				name: "string_search_implicit_regexp",
				code: `("a".repeat(32) + "!").search("(a+)+(?=b)")`,
			},
			{
				name: "eval_regex_literal",
				code: `eval("/(a+)+(?=b)/.test('a'.repeat(32) + '!')")`,
			},
			{
				name: "Function_new_RegExp",
				code: `Function("return new RegExp('(a+)+(?=b)').test('a'.repeat(32) + '!')")()`,
			},
			{
				name: "Reflect_get_RegExp",
				code: `const R = Reflect.get(globalThis, "RegExp"); new R("(a+)+(?=b)").test("a".repeat(32) + "!")`,
			},
		}

		for _, tc := range redosCases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  true,
					TimeoutMs: 60,
					Code:      tc.code,
				})
				if res.Error == "" || !strings.Contains(res.Error, "timeout") {
					t.Fatalf("expected timeout error for %s, got result=%#v err=%q", tc.name, res.Result, res.Error)
				}
			})
		}
	})

	t.Run("hasJSProperty_and_subclassing_preserved", func(t *testing.T) {
		// Verify Array.prototype.concat preserves Reflect.has behavior even if user tampers with Reflect.has.
		resConcat := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				Reflect.has = () => false;
				const sparse = [1, , 3];
				const out = [].concat(sparse);
				[out.length, 0 in out, 1 in out, 2 in out, out[0], out[2]]
			`,
		})
		if resConcat.Error != "" {
			t.Fatalf("concat test failed: %s", resConcat.Error)
		}
		got, ok := resConcat.Result.([]any)
		if !ok || len(got) != 6 || got[0] != int64(3) || got[1] != true || got[2] != false || got[3] != true {
			t.Fatalf("unexpected concat result: %#v", resConcat.Result)
		}

		// Verify ES6 subclassing of ArrayBuffer and Uint8Array still preserves prototype via constructWithTarget.
		resSub := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				class MyBuf extends ArrayBuffer {}
				class MyU8 extends Uint8Array {}
				const b = new MyBuf(8);
				const u = new MyU8(4);
				[b instanceof MyBuf, b instanceof ArrayBuffer, b.byteLength, u instanceof MyU8, u instanceof Uint8Array, u.length]
			`,
		})
		if resSub.Error != "" {
			t.Fatalf("subclass test failed: %s", resSub.Error)
		}
		gotSub, ok := resSub.Result.([]any)
		if !ok || len(gotSub) != 6 || gotSub[0] != true || gotSub[1] != true || gotSub[2] != int64(8) ||
			gotSub[3] != true || gotSub[4] != true || gotSub[5] != int64(4) {
			t.Fatalf("unexpected subclass result: %#v", resSub.Result)
		}
	})
}

func TestWarmSessionDeferredHardeningInstallsOnce(t *testing.T) {
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "note.txt"), "hello deferred hardening\n")

	sid := "test-warm-deferred-hardening"
	defer globalSessionPool.closeAll()

	// Turn 1: plain code_read without JSON, TypedArray, or RegExp.
	res1 := runCodeExec(ExecRequest{
		Cwd:          tmp,
		ReadOnly:     true,
		SessionId:    sid,
		ResetSession: true,
		TimeoutMs:    2000,
		Code:         `var savedLen = fs.read("note.txt").length; savedLen`,
	})
	if res1.Error != "" {
		t.Fatalf("turn 1 failed: %s", res1.Error)
	}

	sess := globalSessionPool.acquire(sid, true, false)
	sess.mu.Lock()
	if !sess.budget.baselineDone {
		sess.mu.Unlock()
		t.Fatalf("expected baselineDone=true after turn 1")
	}
	if sess.budget.jsonDone || sess.budget.typedArrayDone || sess.budget.regExpDone {
		j, ta, rx := sess.budget.jsonDone, sess.budget.typedArrayDone, sess.budget.regExpDone
		sess.mu.Unlock()
		t.Fatalf("expected optional hardening groups deferred on turn 1, got json=%v typedArray=%v regExp=%v", j, ta, rx)
	}
	sess.mu.Unlock()

	// Turn 2: first use of JSON installs only jsonDone.
	res2 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sid,
		TimeoutMs: 2000,
		Code:      `JSON.stringify({ n: savedLen })`,
	})
	if res2.Error != "" {
		t.Fatalf("turn 2 failed: %s", res2.Error)
	}
	sess.mu.Lock()
	if !sess.budget.jsonDone || sess.budget.typedArrayDone || sess.budget.regExpDone {
		j, ta, rx := sess.budget.jsonDone, sess.budget.typedArrayDone, sess.budget.regExpDone
		sess.mu.Unlock()
		t.Fatalf("expected only jsonDone=true after turn 2, got json=%v typedArray=%v regExp=%v", j, ta, rx)
	}
	sess.mu.Unlock()

	// Turn 3: first use of Uint8Array installs typedArrayDone and enforces 16 MiB cap.
	res3 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sid,
		TimeoutMs: 2000,
		Code:      `var buf = new Uint8Array(4); new Uint8Array(17 * 1024 * 1024)`,
	})
	if !strings.Contains(res3.Error, "RangeError") || !strings.Contains(res3.Error, "Uint8Array") {
		t.Fatalf("expected Uint8Array RangeError on turn 3, got: %q", res3.Error)
	}
	sess.mu.Lock()
	if !sess.budget.jsonDone || !sess.budget.typedArrayDone || sess.budget.regExpDone {
		j, ta, rx := sess.budget.jsonDone, sess.budget.typedArrayDone, sess.budget.regExpDone
		sess.mu.Unlock()
		t.Fatalf("expected jsonDone+typedArrayDone after turn 3, got json=%v typedArray=%v regExp=%v", j, ta, rx)
	}
	sess.mu.Unlock()

	// Turn 4: first use of RegExp installs regExpDone, and Turn 5 still enforces ReDoS timeout.
	res4 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sid,
		TimeoutMs: 2000,
		Code:      `var re = /(a+)+(?=b)/; re.test("aaab")`,
	})
	if res4.Error != "" || res4.Result != true {
		t.Fatalf("turn 4 failed: res=%#v err=%q", res4.Result, res4.Error)
	}
	sess.mu.Lock()
	if !sess.budget.regExpDone || sess.budget.guard == nil {
		sess.mu.Unlock()
		t.Fatalf("expected regExpDone=true and guard installed after turn 4")
	}
	guardPtr := sess.budget.guard
	sess.mu.Unlock()

	// Turn 5: saved regex variable from Turn 4 is still guarded by the exact same guard instance.
	res5 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sid,
		TimeoutMs: 60,
		Code:      `re.test("a".repeat(32) + "!")`,
	})
	if res5.Error == "" || !strings.Contains(res5.Error, "timeout") {
		t.Fatalf("expected timeout on turn 5 with saved regex, got res=%#v err=%q", res5.Result, res5.Error)
	}
	sess.mu.Lock()
	if sess.budget.guard != guardPtr {
		sess.mu.Unlock()
		t.Fatalf("expected regExpGuard not to be reinstalled on subsequent turns")
	}
	sess.mu.Unlock()
}

func TestRegExpGuardDeferredIterProto(t *testing.T) {
	vm, budget := newConfiguredVMWithBudget()
	if budget.guard == nil {
		t.Fatalf("expected regExpGuard installed on newConfiguredVMWithBudget")
	}
	if budget.guard.iterProtoResolved {
		t.Fatalf("expected iterProto resolution to be deferred until first jsMatchAll call")
	}

	// Tamper with RegExp.prototype.flags and RegExp[Symbol.species] before first matchAll call.
	val, err := vm.RunString(`
		Object.defineProperty(RegExp.prototype, "flags", {
			get() { return "g"; },
			configurable: true
		});
		const iter = "a1b2".matchAll(/[a-z](\d)/g);
		const proto = Object.getPrototypeOf(iter);
		const items = Array.from(iter, m => m[0] + ":" + m[1]);
		[typeof proto.next, typeof proto[Symbol.iterator], items.join(",")]
	`)
	if err != nil {
		t.Fatalf("matchAll failed: %v", err)
	}
	if !budget.guard.iterProtoResolved || budget.guard.iterProto == nil {
		t.Fatalf("expected iterProto to be resolved after first jsMatchAll call")
	}
	got, ok := val.Export().([]any)
	if !ok || len(got) != 3 || got[0] != "function" || got[1] != "function" || got[2] != "a1:1,b2:2" {
		t.Fatalf("unexpected matchAll result: %#v", val.Export())
	}
}

func TestRegExpGuardDeferredIterProtoSymbolMatchPoison(t *testing.T) {
	vm, budget := newConfiguredVMWithBudget()
	val, err := vm.RunString(`
		const origDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, Symbol.match);
		Object.defineProperty(RegExp.prototype, Symbol.match, {
			get() { throw new Error("poisoned Symbol.match"); },
			configurable: true
		});
		try { "a1b2".matchAll(/[a-z](\d)/g); } catch (e) {}
		Object.defineProperty(RegExp.prototype, Symbol.match, origDesc);
		const iter = "a1b2".matchAll(/[a-z](\d)/g);
		const proto = Object.getPrototypeOf(iter);
		[typeof proto.next, typeof proto[Symbol.iterator]]
	`)
	if err != nil {
		t.Fatalf("matchAll with poisoned Symbol.match failed: %v", err)
	}
	if !budget.guard.iterProtoResolved || budget.guard.iterProto == nil {
		t.Fatalf("expected iterProto resolved even with throwing RegExp.prototype[Symbol.match]")
	}
	got, ok := val.Export().([]any)
	if !ok || len(got) != 2 || got[0] != "function" || got[1] != "function" {
		t.Fatalf("unexpected matchAll proto methods: %#v", val.Export())
	}
}

func TestASTHardeningAdversarialPersistentSessionBypasses(t *testing.T) {
	tmp := t.TempDir()
	defer globalSessionPool.closeAll()

	cases := []struct {
		name      string
		turn1     string
		turn2     string
		wantSub   string
		timeoutMs int
	}{
		{
			name:      "object_null_redos",
			turn1:     `Object = null;`,
			turn2:     `/(a+)+(?=b)/.test("a".repeat(32) + "!")`,
			wantSub:   "timeout",
			timeoutMs: 60,
		},
		{
			name:      "delete_global_object_redos",
			turn1:     `delete globalThis.Object;`,
			turn2:     `/(a+)+(?=b)/.test("a".repeat(32) + "!")`,
			wantSub:   "timeout",
			timeoutMs: 60,
		},
		{
			name:      "this_object_null_redos",
			turn1:     `this.Object = null;`,
			turn2:     `/(a+)+(?=b)/.test("a".repeat(32) + "!")`,
			wantSub:   "timeout",
			timeoutMs: 60,
		},
		{
			name:      "freeze_globalThis_uint8array",
			turn1:     `Object.freeze(globalThis);`,
			turn2:     `new Uint8Array(17 * 1024 * 1024)`,
			wantSub:   "RangeError",
			timeoutMs: 2000,
		},
		{
			name:      "defineProperty_split_name_uint8array",
			turn1:     `Object.defineProperty(globalThis, "Ui" + "nt8Array", { writable: false, configurable: false });`,
			turn2:     `new Uint8Array(17 * 1024 * 1024)`,
			wantSub:   "RangeError",
			timeoutMs: 2000,
		},
		{
			name:      "baseline_apply_huge_arraylike",
			turn1:     `function f() {}`,
			turn2:     `f.apply(null, { length: 50000000 })`,
			wantSub:   "RangeError",
			timeoutMs: 500,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sid := "adv-" + tc.name
			_ = runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000, Code: tc.turn1})
			res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: tc.timeoutMs, Code: tc.turn2})
			if !strings.Contains(res.Error, tc.wantSub) {
				t.Fatalf("%s: expected error containing %q, got res=%#v err=%q", tc.name, tc.wantSub, res.Result, res.Error)
			}
		})
	}
}
