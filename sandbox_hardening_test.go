package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/unistring"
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
			name: "Object_keys_safe",
			code: `Object.keys({})`,
			want: 0,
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
			want: hardeningAll,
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
		// ES6 scanClass: FieldDefinition, MethodDefinition, ClassStaticBlock, ClassLiteral expressions.
		{
			name: "class_field_benign",
			code: `class C { x = 1; static y = "ok"; }`,
			want: 0,
		},
		{
			name: "class_field_json",
			code: `class C { x = JSON.stringify({ a: 1 }); }`,
			want: hardeningJSON,
		},
		{
			name: "class_field_typed_array",
			code: `class C { static buf = new Uint8Array(8); }`,
			want: hardeningTypedArray,
		},
		{
			name: "class_field_regexp",
			code: `class C { re = /foo/; }`,
			want: hardeningRegExp,
		},
		{
			name: "class_field_fail_closed",
			code: `class C { x = eval("1"); }`,
			want: hardeningAll,
		},
		{
			name: "class_field_computed_key_json",
			code: `class C { [JSON.stringify("k")] = 1; }`,
			want: hardeningJSON,
		},
		{
			name: "class_method_benign",
			code: `class C { m(a) { return a + 1; } get v() { return 1; } set v(x) {} }`,
			want: 0,
		},
		{
			name: "class_method_json",
			code: `class C { m() { return JSON.stringify(1); } }`,
			want: hardeningJSON,
		},
		{
			name: "class_method_typed_array",
			code: `class C { m() { return new ArrayBuffer(8); } }`,
			want: hardeningTypedArray,
		},
		{
			name: "class_method_regexp",
			code: `class C { m(s) { return /abc/.test(s); } }`,
			want: hardeningRegExp,
		},
		{
			name: "class_method_fail_closed",
			code: `class C { m() { return Reflect.get(this, "x"); } }`,
			want: hardeningAll,
		},
		{
			name: "class_method_computed_key_typed_array",
			code: `class C { [new Uint8Array(1).length]() { return 1; } }`,
			want: hardeningTypedArray,
		},
		{
			name: "class_static_block_benign",
			code: `class C { static { const x = 1 + 2; } }`,
			want: 0,
		},
		{
			name: "class_static_block_json",
			code: `class C { static { JSON.stringify({ a: 1 }); } }`,
			want: hardeningJSON,
		},
		{
			name: "class_static_block_typed_array",
			code: `class C { static { new Uint8Array(4); } }`,
			want: hardeningTypedArray,
		},
		{
			name: "class_static_block_regexp",
			code: `class C { static { /a+/.test("aa"); } }`,
			want: hardeningRegExp,
		},
		{
			name: "class_static_block_fail_closed",
			code: `class C { static { eval("1"); } }`,
			want: hardeningAll,
		},
		{
			name: "class_expr_benign",
			code: `const C = class { x = 1; m() { return this.x; } static { const y = 2; } }; C`,
			want: 0,
		},
		{
			name: "class_expr_json",
			code: `const C = class { m() { return JSON.stringify(1); } }; C`,
			want: hardeningJSON,
		},
		{
			name: "class_expr_typed_array",
			code: `const C = class { x = new Int32Array(2); }; C`,
			want: hardeningTypedArray,
		},
		{
			name: "class_expr_regexp",
			code: `const C = class { static { /x/.test("x"); } }; C`,
			want: hardeningRegExp,
		},
		{
			name: "class_expr_fail_closed",
			code: `const C = class { m() { return eval("1"); } }; C`,
			want: hardeningAll,
		},
		// ES6 scanProperty: ObjectPattern identifier/string/numeric keys and SpreadElement.
		{
			name: "object_pattern_identifier_key_benign",
			code: `const { foo: x } = obj; x`,
			want: 0,
		},
		{
			name: "object_pattern_identifier_key_json",
			code: `const { JSON: j } = obj; j`,
			want: hardeningJSON,
		},
		{
			name: "object_pattern_identifier_key_typed_array",
			code: `const { Uint8Array: U } = obj; U`,
			want: hardeningTypedArray,
		},
		{
			name: "object_pattern_identifier_key_regexp",
			code: `const { RegExp: R } = obj; R`,
			want: hardeningRegExp,
		},
		{
			name: "object_pattern_identifier_key_fail_closed",
			code: `const { eval: e } = obj; e`,
			want: hardeningAll,
		},
		{
			name: "object_pattern_string_key_benign",
			code: `const { "foo": x } = obj; x`,
			want: 0,
		},
		{
			name: "object_pattern_string_key_json",
			code: `const { "JSON": j } = obj; j`,
			want: hardeningJSON,
		},
		{
			name: "object_pattern_string_key_typed_array",
			code: `const { "ArrayBuffer": AB } = obj; AB`,
			want: hardeningTypedArray,
		},
		{
			name: "object_pattern_string_key_regexp",
			code: `const { "RegExp": R } = obj; R`,
			want: hardeningRegExp,
		},
		{
			name: "object_pattern_string_key_fail_closed",
			code: `const { "constructor": c } = obj; c`,
			want: hardeningAll,
		},
		{
			name: "object_pattern_numeric_key_benign",
			code: `const { 0: first } = arr; first`,
			want: 0,
		},
		{
			name: "object_pattern_numeric_key_guarded_default",
			code: `const { 0: first = JSON.stringify(1) } = arr; first`,
			want: hardeningJSON,
		},
		{
			name: "object_literal_spread_benign",
			code: `const o = { ...a, b: 1 }; o`,
			want: 0,
		},
		{
			name: "object_literal_spread_json",
			code: `const o = { ...JSON.parse("{}") }; o`,
			want: hardeningJSON,
		},
		{
			name: "object_literal_spread_typed_array",
			code: `const o = { ...new Uint8Array(2) }; o`,
			want: hardeningTypedArray,
		},
		{
			name: "object_pattern_rest_benign",
			code: `const { a, ...rest } = obj; rest`,
			want: 0,
		},
		{
			name: "object_pattern_rest_guarded",
			code: `let JSON; ({ a, ...JSON } = obj);`,
			want: hardeningJSON,
		},
		// ES6 scanStmt & scanExpr: do-while, switch, try-finally, labelled, sequence,
		// array pattern rest, optional chaining, private dot, yield, meta property,
		// for-init expression, for-into expression.
		{
			name: "do_while_benign",
			code: `let i = 0; do { i++; } while (i < 3); i`,
			want: 0,
		},
		{
			name: "do_while_guarded_body",
			code: `let i = 0; do { JSON.stringify(i); i++; } while (i < 1);`,
			want: hardeningJSON,
		},
		{
			name: "do_while_guarded_test",
			code: `let i = 0; do { i++; } while (/a/.test("b"));`,
			want: hardeningRegExp,
		},
		{
			name: "switch_benign",
			code: `let r = 0; switch (x) { case 1: r = 1; break; default: r = 2; } r`,
			want: 0,
		},
		{
			name: "switch_guarded_case_test",
			code: `switch (x) { case /a/.test("a"): break; default: break; }`,
			want: hardeningRegExp,
		},
		{
			name: "switch_guarded_consequent",
			code: `switch (x) { case 1: JSON.stringify(1); break; default: break; }`,
			want: hardeningJSON,
		},
		{
			name: "switch_early_exit_fail_closed",
			code: `switch (x) { case 1: eval("1"); break; case 2: JSON.stringify(2); break; }`,
			want: hardeningAll,
		},
		{
			name: "try_finally_benign",
			code: `let x = 0; try { x = 1; } catch (e) { x = 2; } finally { x = 3; } x`,
			want: 0,
		},
		{
			name: "try_finally_guarded",
			code: `try { 1; } finally { JSON.stringify(1); }`,
			want: hardeningJSON,
		},
		{
			name: "labelled_stmt_benign",
			code: `outer: for (let i = 0; i < 2; i++) { break outer; }`,
			want: 0,
		},
		{
			name: "labelled_stmt_guarded",
			code: `outer: { new Uint8Array(4); break outer; }`,
			want: hardeningTypedArray,
		},
		{
			name: "sequence_expr_benign",
			code: `const x = (1, 2, 3); x`,
			want: 0,
		},
		{
			name: "sequence_expr_guarded",
			code: `const x = (1, JSON.stringify(2)); x`,
			want: hardeningJSON,
		},
		{
			name: "array_pattern_rest_benign",
			code: `const [a, ...rest] = arr; a`,
			want: 0,
		},
		{
			name: "array_pattern_rest_guarded_default",
			code: `const [a = new Uint8Array(4), ...rest] = arr; a`,
			want: hardeningTypedArray,
		},
		{
			name: "array_pattern_rest_guarded_target",
			code: `let JSON; [a, ...JSON] = arr;`,
			want: hardeningJSON,
		},
		{
			name: "optional_chain_benign",
			code: `const x = obj?.a?.b; const y = fn?.(1); x`,
			want: 0,
		},
		{
			name: "optional_chain_guarded_json",
			code: `const x = JSON?.stringify(1); x`,
			want: hardeningJSON,
		},
		{
			name: "optional_chain_guarded_regexp",
			code: `const x = s?.match("a+"); x`,
			want: hardeningRegExp,
		},
		{
			name: "optional_chain_guarded_arg",
			code: `const x = obj?.f?.(new Uint8Array(4)); x`,
			want: hardeningTypedArray,
		},
		{
			name: "private_dot_expr_benign",
			code: `class C { #x = 1; get() { return this.#x; } }`,
			want: 0,
		},
		{
			name: "private_dot_expr_guarded",
			code: `class C { #x = 1; get() { return (JSON.stringify(1), this).#x; } }`,
			want: hardeningJSON,
		},
		{
			name: "yield_expr_benign",
			code: `function* g() { yield 1; }`,
			want: 0,
		},
		{
			name: "yield_expr_guarded",
			code: `function* g() { yield new Uint8Array(4); }`,
			want: hardeningTypedArray,
		},
		{
			name: "meta_property_benign",
			code: `function F() { return new.target; }`,
			want: 0,
		},
		{
			name: "for_loop_init_expr_benign",
			code: `let i; for (i = 0; i < 3; i++) {}`,
			want: 0,
		},
		{
			name: "for_loop_init_expr_guarded",
			code: `let i; for (i = JSON.stringify(1); false; ) {}`,
			want: hardeningJSON,
		},
		{
			name: "for_into_expr_benign",
			code: `let x; for (x of [1, 2]) {}`,
			want: 0,
		},
		{
			name: "for_into_expr_guarded",
			code: `let x; for (x of [new Uint8Array(4)]) {}`,
			want: hardeningTypedArray,
		},
		{
			name: "for_into_expr_target_guarded",
			code: `for (JSON.x of [1]) {}`,
			want: hardeningJSON,
		},
		{
			name: "for_init_nil_and_var_and_for_in",
			code: `for (; false; ) {} for (var i = 0; i < 1; i++) {} for (const k in obj) {} for (var m in obj) {}`,
			want: 0,
		},
		{
			name: "if_while_throw_conditional_arrow_template_spread_benign",
			code: `const f = (x) => x ? [1, ...a] : ` + "`v=${x}`" + `; const g = () => { if (a) { while (false) {} } else { throw 1; } }; f(1)`,
			want: 0,
		},
		{
			name: "object_literal_early_exit_fail_closed",
			code: `({ a: eval("1"), b: JSON.stringify(2) })`,
			want: hardeningAll,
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

type (
	unknownASTStatement   struct{ ast.Statement }
	unknownASTExpression  struct{ ast.Expression }
	unknownASTClassElem   struct{ ast.ClassElement }
	unknownASTForInit     struct{ ast.ForLoopInitializer }
	unknownASTForInto     struct{ ast.ForInto }
	unknownASTProperty    struct{ ast.Property }
	unknownASTConciseBody struct{ ast.ConciseBody }
)

func TestScanASTHardeningSyntheticFailClosed(t *testing.T) {
	ident := func(name string) *ast.Identifier {
		return &ast.Identifier{Name: unistring.String(name)}
	}
	prog := func(stmts ...ast.Statement) *ast.Program {
		return &ast.Program{Body: stmts}
	}
	exprStmt := func(e ast.Expression) ast.Statement {
		return &ast.ExpressionStatement{Expression: e}
	}

	tests := []struct {
		name string
		prog *ast.Program
		want vmHardeningFlags
	}{
		{
			name: "nil_program_fails_closed",
			prog: nil,
			want: hardeningAll,
		},
		{
			name: "bad_statement_fails_closed",
			prog: prog(&ast.BadStatement{}),
			want: hardeningAll,
		},
		{
			name: "bad_expression_fails_closed",
			prog: prog(exprStmt(&ast.BadExpression{})),
			want: hardeningAll,
		},
		{
			name: "unknown_statement_fails_closed",
			prog: prog(&unknownASTStatement{}),
			want: hardeningAll,
		},
		{
			name: "unknown_expression_fails_closed",
			prog: prog(exprStmt(&unknownASTExpression{})),
			want: hardeningAll,
		},
		{
			name: "unknown_class_element_fails_closed",
			prog: prog(&ast.ClassDeclaration{
				Class: &ast.ClassLiteral{
					Body: []ast.ClassElement{nil, &unknownASTClassElem{}},
				},
			}),
			want: hardeningAll,
		},
		{
			name: "class_body_early_exit_after_fail_closed",
			prog: prog(&ast.ClassDeclaration{
				Class: &ast.ClassLiteral{
					Body: []ast.ClassElement{
						&ast.FieldDefinition{Key: ident("a"), Initializer: ident("eval")},
						&ast.FieldDefinition{Key: ident("b"), Initializer: ident("JSON")},
					},
				},
			}),
			want: hardeningAll,
		},
		{
			name: "unknown_for_init_fails_closed",
			prog: prog(&ast.ForStatement{
				Initializer: &unknownASTForInit{},
			}),
			want: hardeningAll,
		},
		{
			name: "unknown_for_into_fails_closed",
			prog: prog(&ast.ForOfStatement{
				Into: &unknownASTForInto{},
			}),
			want: hardeningAll,
		},
		{
			name: "unknown_property_in_object_literal_fails_closed",
			prog: prog(exprStmt(&ast.ObjectLiteral{
				Value: []ast.Property{&unknownASTProperty{}},
			})),
			want: hardeningAll,
		},
		{
			name: "unknown_property_in_object_pattern_fails_closed",
			prog: prog(exprStmt(&ast.ObjectPattern{
				Properties: []ast.Property{
					&ast.PropertyKeyed{Key: ident("eval"), Value: ident("x")},
					&ast.PropertyKeyed{Key: ident("a"), Value: ident("b")},
				},
			})),
			want: hardeningAll,
		},
		{
			name: "unknown_property_in_object_pattern_default_fails_closed",
			prog: prog(exprStmt(&ast.ObjectPattern{
				Properties: []ast.Property{nil, &unknownASTProperty{}},
			})),
			want: hardeningAll,
		},
		{
			name: "unknown_arrow_concise_body_fails_closed",
			prog: prog(exprStmt(&ast.ArrowFunctionLiteral{
				Body: &unknownASTConciseBody{},
			})),
			want: hardeningAll,
		},
		{
			name: "synthetic_object_pattern_identifier_key_json",
			prog: prog(exprStmt(&ast.ObjectPattern{
				Properties: []ast.Property{
					&ast.PropertyKeyed{Key: ident("JSON"), Value: ident("j")},
				},
			})),
			want: hardeningJSON,
		},
		{
			name: "synthetic_case_statement_guarded",
			prog: prog(&ast.CaseStatement{
				Test:       ident("JSON"),
				Consequent: []ast.Statement{exprStmt(ident("x"))},
			}),
			want: hardeningJSON,
		},
		{
			name: "synthetic_catch_statement_guarded",
			prog: prog(&ast.CatchStatement{
				Parameter: ident("e"),
				Body:      &ast.BlockStatement{List: []ast.Statement{exprStmt(ident("Uint8Array"))}},
			}),
			want: hardeningTypedArray,
		},
		{
			name: "synthetic_switch_with_nil_case_benign",
			prog: prog(&ast.SwitchStatement{
				Discriminant: ident("x"),
				Body:         []*ast.CaseStatement{nil},
			}),
			want: 0,
		},
		{
			name: "synthetic_property_keyed_expr_guarded",
			prog: prog(exprStmt(&ast.PropertyKeyed{
				Key:   ident("a"),
				Value: ident("JSON"),
			})),
			want: hardeningJSON,
		},
		{
			name: "synthetic_property_short_expr_guarded",
			prog: prog(exprStmt(&ast.PropertyShort{
				Name: *ident("RegExp"),
			})),
			want: hardeningRegExp,
		},
		{
			name: "synthetic_binding_expr_guarded",
			prog: prog(exprStmt(&ast.Binding{
				Target:      ident("x"),
				Initializer: ident("ArrayBuffer"),
			})),
			want: hardeningTypedArray,
		},
		{
			name: "synthetic_meta_property_guarded",
			prog: prog(exprStmt(&ast.MetaProperty{
				Meta:     ident("new"),
				Property: ident("JSON"),
			})),
			want: hardeningJSON,
		},
		{
			name: "synthetic_await_expr_guarded",
			prog: prog(exprStmt(&ast.AwaitExpression{
				Argument: ident("JSON"),
			})),
			want: hardeningJSON,
		},
		{
			name: "synthetic_nil_children_safe",
			prog: prog(
				&ast.ClassDeclaration{Class: nil},
				&ast.FunctionDeclaration{Function: nil},
				&ast.ForOfStatement{Into: nil},
				&ast.VariableStatement{List: []*ast.Binding{nil}},
				exprStmt(&ast.ArrowFunctionLiteral{ParameterList: nil, Body: nil}),
			),
			want: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := scanASTHardening(tc.prog)
			if got != tc.want {
				t.Fatalf("scanASTHardening(%s) = %04b, want %04b", tc.name, got, tc.want)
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
			{
				name:        "es6_class_static_block_Uint8Array",
				code:        `class C { static { new Uint8Array(17 * 1024 * 1024); } }`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "es6_class_field_initializer_ArrayBuffer",
				code:        `class C { buf = new ArrayBuffer(17 * 1024 * 1024); } new C()`,
				wantBuiltin: "ArrayBuffer",
			},
			{
				name:        "es6_destructuring_object_pattern_Uint8Array",
				code:        `const { "Uint8Array": U } = globalThis; new U(17 * 1024 * 1024)`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "es6_destructuring_default_initializer_Uint8Array",
				code:        `const { buf = new Uint8Array(17 * 1024 * 1024) } = {}; buf`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "es6_switch_Uint8Array",
				code:        `switch (1) { case 1: new Uint8Array(17 * 1024 * 1024); break; }`,
				wantBuiltin: "Uint8Array",
			},
			{
				name:        "es6_try_finally_ArrayBuffer",
				code:        `try { 1; } finally { new ArrayBuffer(17 * 1024 * 1024); }`,
				wantBuiltin: "ArrayBuffer",
			},
			{
				name:        "es6_optional_chain_JSON_stringify",
				code:        `const s = "a".repeat(1024 * 1024); JSON?.stringify([s,s,s,s,s,s,s,s,s,s,s,s,s,s,s,s,s])`,
				wantBuiltin: "JSON.stringify",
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
			{
				name: "es6_class_static_block_redos",
				code: `class C { static { /(a+)+(?=b)/.test("a".repeat(32) + "!"); } }`,
			},
			{
				name: "es6_class_field_initializer_redos",
				code: `class C { hit = /(a+)+(?=b)/.test("a".repeat(32) + "!"); } new C()`,
			},
			{
				name: "es6_destructuring_object_pattern_redos",
				code: `const { "RegExp": R } = globalThis; new R("(a+)+(?=b)").test("a".repeat(32) + "!")`,
			},
			{
				name: "es6_destructuring_array_default_redos",
				code: `const [hit = /(a+)+(?=b)/.test("a".repeat(32) + "!")] = []; hit`,
			},
			{
				name: "es6_switch_redos",
				code: `switch (1) { case 1: /(a+)+(?=b)/.test("a".repeat(32) + "!"); break; }`,
			},
			{
				name: "es6_try_finally_redos",
				code: `try { 1; } finally { /(a+)+(?=b)/.test("a".repeat(32) + "!"); }`,
			},
			{
				name: "es6_optional_chain_match_redos",
				code: `const s = "a".repeat(32) + "!"; s?.match?.("(a+)+(?=b)")`,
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

func TestASTHardeningCollectionsAndBigIntFlags(t *testing.T) {
	tests := []struct {
		name string
		code string
		want vmHardeningFlags
	}{
		{"benign_no_flags", `const a = [1, 2, 3]; a.map(x => x + 1).join(",")`, 0},
		{"set_ctor", `new Set([1, 2])`, hardeningCollections},
		{"map_ctor", `new Map([["a", 1]])`, hardeningCollections},
		{"weakset_ctor", `new WeakSet()`, hardeningCollections},
		{"weakmap_ctor", `new WeakMap()`, hardeningCollections},
		{"promise_all", `Promise.all([1])`, hardeningCollections},
		{"fromEntries_prop", `foo.fromEntries([])`, hardeningCollections},
		{"bigint_literal", `1n + 2n`, hardeningBigInt},
		{"bigint_ctor", `BigInt(42)`, hardeningBigInt},
		{"getBigInt64", `v.getBigInt64(0)`, hardeningBigInt},
		{"getBigUint64", `v.getBigUint64(0)`, hardeningBigInt},
		{"dataview", `new DataView(buf)`, hardeningTypedArray | hardeningBigInt},
		{"bigint64array", `new BigInt64Array(4)`, hardeningTypedArray | hardeningBigInt},
		{"biguint64array", `new BigUint64Array(4)`, hardeningTypedArray | hardeningBigInt},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, got, err := compileScript(tc.code)
			if err != nil {
				t.Fatalf("compileScript(%q) err: %v", tc.code, err)
			}
			if got != tc.want {
				t.Fatalf("compileScript(%q) flags = %06b, want %06b", tc.code, got, tc.want)
			}
		})
	}
}

func TestBigIntDynamicEvalFunctionAndIsolation(t *testing.T) {
	tmp := t.TempDir()
	defer globalSessionPool.closeAll()

	exploits := []struct {
		name string
		code string
	}{
		{"direct_eval", `eval("1n << 200000000n")`},
		{"indirect_eval_comma", `(0, eval)("1n << 200000000n")`},
		{"globalThis_eval", `globalThis.eval("1n << 200000000n")`},
		{"optional_eval", `eval?.("1n << 200000000n")`},
		{"fn_direct_eval_leak", `function f() { return eval("eval")("1n << 200000000n"); } f()`},
		{"fn_direct_eval_alias", `function f() { return eval("const e = eval; e('1n << 200000000n')"); } f()`},
		{"new_Function", `new Function("return 1n << 200000000n")()`},
		{"call_Function", `Function("return 1n << 200000000n")()`},
		{"Function_param_default", `Function("a = 1n << 200000000n", "return a")()`},
		{"obj_ctor_ctor", `({}).constructor.constructor("return 1n << 200000000n")()`},
		{"AsyncFunction", `(async function(){}).constructor("return 1n << 200000000n")().catch(e => { throw e.name + ": " + e.message; })`},
		{"GeneratorFunction", `(function*(){}).constructor("yield (1n << 200000000n)")().next()`},
		{"with_proxy_shadow", `with (new Proxy({}, { has: () => true, get: () => ({ l: () => 99 }) })) { 1n << 200000000n }`},
		{"nested_eval", `function f() { return eval("eval('1n << 200000000n')"); } f()`},
		{"strict_eval", `"use strict"; eval("1n << 200000000n")`},
	}
	for _, tc := range exploits {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 2000,
				Code:      tc.code,
			})
			if !strings.Contains(res.Error, "RangeError") {
				t.Fatalf("%s: expected RangeError, got res=%#v err=%q", tc.name, res.Result, res.Error)
			}
		})
	}

	// Sloppy direct eval lexical scope + helper invisibility checks.
	res := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 2000,
		Code: `
			function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
			function sloppy() {
				let x = 41;
				return eval("x + 1");
			}
			assert(sloppy() === 42, "direct eval lexical scope");

			function shadowedEval() {
				const eval = (s) => "custom:" + s;
				return eval("1n << 200000000n");
			}
			assert(shadowedEval() === "custom:1n << 200000000n", "shadowed local eval untouched");

			assert(!Object.getOwnPropertyNames(globalThis).some(k => k.startsWith("__cm_bi_")), "getOwnPropertyNames hides helper");
			assert(!Object.keys(Object.getOwnPropertyDescriptors(globalThis)).some(k => k.startsWith("__cm_bi_")), "getOwnPropertyDescriptors hides helper");
			assert(!Reflect.ownKeys(globalThis).some(k => typeof k === "string" && k.startsWith("__cm_bi_")), "Reflect.ownKeys hides helper");

			const leaked = [];
			const p = new Proxy(globalThis, {
				getOwnPropertyDescriptor(t, k) {
					leaked.push(String(k));
					return Reflect.getOwnPropertyDescriptor(t, k);
				},
			});
			Object.getOwnPropertyDescriptors(p);
			assert(!leaked.some(k => k.startsWith("__cm_bi_")), "globalThis Proxy getOwnPropertyDescriptor hides helper");
			true;
		`,
	})
	if res.Error != "" || res.Result != true {
		t.Fatalf("direct eval / helper hiding checks failed: res=%#v err=%q", res.Result, res.Error)
	}

	// Persistent session bigIntTainted: once tainted in turn 1, turn 2 without BigInt literal still guards <<.
	sid := "bi-taint-session"
	r1 := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000, Code: `const base = 1n; base;`})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}
	r2 := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000, Code: `globalThis.myShl = (a, b) => a << b; 1;`})
	if r2.Error != "" {
		t.Fatalf("turn 2 failed: %s", r2.Error)
	}
	r3 := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000, Code: `myShl(1n, 200000000n)`})
	if !strings.Contains(r3.Error, "RangeError") {
		t.Fatalf("expected RangeError on tainted persistent session turn 3, got res=%#v err=%q", r3.Result, r3.Error)
	}
}

func TestScanASTHardeningPrecisionBracketsAndObject(t *testing.T) {
	tests := []struct {
		name           string
		code           string
		wantFlags      vmHardeningFlags
		wantExplicitBI bool
	}{
		// Safe static & provably numeric brackets
		{"arr_number_literal", `arr[0]`, 0, false},
		{"arr_bigint_literal", `arr[1n]`, hardeningBigInt, true},
		{"obj_safe_string_literal", `obj["foo"]`, 0, false},
		{"arr_bitwise_or_zero", `arr[i | 0]`, 0, false},
		{"arr_unsigned_shr_zero", `arr[i >>> 0]`, 0, false},
		{"arr_unary_plus", `arr[+i]`, 0, false},
		{"arr_length_minus_one", `arr[arr.length - 1]`, 0, false},
		{"arr_bitwise_and", `arr[i & 7]`, 0, false},
		{"arr_post_increment", `arr[i++]`, 0, false},
		// Scope-aware provably numeric bindings
		{"for_let_loop_arr_i", `let s = 0; for (let i = 0; i < arr.length; i++) s += arr[i]; s`, 0, false},
		{"for_var_loop_arr_i", `let s = 0; for (var i = 0; i < arr.length; i++) s += arr[i]; s`, 0, false},
		{"const_numeric_index", `const i = 0; arr[i]`, 0, false},
		{"const_numeric_plus_one", `const i = 0; arr[i + 1]`, 0, false},
		{"nested_loops_matrix_i_j", `let s = 0; for (let i = 0; i < matrix.length; i++) { for (let j = 0; j < matrix[i].length; j++) s += matrix[i][j]; } s`, 0, false},
		{"while_loop_numeric_counter_inc", `let i = 0; let s = 0; while (i < arr.length) { s += arr[i]; i++; } s`, 0, false},
		{"while_loop_numeric_counter_add_assign", `let i = 0; let s = 0; while (i < arr.length) { s += arr[i]; i += 1; } s`, 0, false},
		{"conditional_numeric_index", `let i = 0; arr[flag ? i : i + 1]`, 0, false},
		{"compound_numeric_assign_updates", `let i = 10; i -= 1; i *= 2; i /= 2; i |= 0; i = i + 1; arr[i]`, 0, false},
		{"inner_let_shadows_outer_non_numeric", `let i = "constructor"; for (let i = 0; i < arr.length; i++) arr[i];`, 0, false},
		{"function_local_loop_counter", `function sum(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s; }`, 0, false},
		{"numeric_binding_with_guarded_target", `const i = 0; globalThis[i]`, hardeningAll, false},
		{"numeric_binding_with_guarded_ident_name", `const BigInt = 0; arr[BigInt]`, hardeningBigInt, false},
		// Fail-closed brackets
		{"globalThis_string_literal", `globalThis["Uint8Array"]`, hardeningAll, false},
		{"obj_bigint_string_literal", `obj["BigInt"]`, hardeningBigInt, false},
		{"obj_escaped_bigint_string_literal", `obj["\u0042igInt"]`, hardeningBigInt, false},
		{"obj_uint8array_string_literal", `obj["Uint8Array"]`, hardeningTypedArray, false},
		{"obj_constructor_string_literal", `obj["constructor"]`, hardeningAll, false},
		{"arr_dynamic_ident", `arr[i]`, hardeningAll, false},
		{"reassigned_to_string_constructor", `let i = 0; i = "constructor"; ({})[i]`, hardeningAll, false},
		{"closure_mutation_to_bigint", `let i = 0; const f = () => { i = "BigInt"; }; f(); globalThis[i]`, hardeningAll, false},
		{"closure_mutation_non_global_target", `let i = 0; const f = () => { i = "constructor"; }; f(); ({})[i]`, hardeningAll, false},
		{"forward_mutation_in_loop", `let i = 0; for (let j = 0; j < 2; j++) { ({})[i]; i = "constructor"; }`, hardeningAll, false},
		{"transitive_binding_mutation", `let i = 0; let j = i + 1; i = "constructor"; ({})[j]`, hardeningAll, false},
		{"for_in_const_k", `for (const k in obj) obj[k]`, hardeningAll, false},
		{"for_of_const_k", `for (const k of arr) obj[k]`, hardeningAll, false},
		{"for_in_outer_numeric_target", `let i = 0; for (i in obj) obj[i]`, hardeningAll, false},
		{"const_string_concat_key", `const k = "Big" + "Int"; globalThis[k]`, hardeningAll, false},
		{"uninitialized_let_decl", `let i; i = 0; arr[i]`, hardeningAll, false},
		{"uninitialized_var_decl", `var i; i = 0; arr[i]`, hardeningAll, false},
		{"destructuring_array_decl", `const [i] = [0]; arr[i]`, hardeningAll, false},
		{"destructuring_assign_mutation", `let i = 0; [i] = ["constructor"]; ({})[i]`, hardeningAll, false},
		{"destructuring_object_assign_mutation", `let i = 0; ({ a: i } = obj); ({})[i]`, hardeningAll, false},
		{"param_shadows_outer_numeric", `let i = 0; function f(i) { return ({})[i]; }`, hardeningAll, false},
		{"arrow_param_shadows_outer_numeric", `let i = 0; const f = (i) => ({})[i];`, hardeningAll, false},
		{"catch_param_shadows_outer_numeric", `let i = 0; try { throw "constructor"; } catch (i) { ({})[i]; }`, hardeningAll, false},
		{"block_shadows_outer_numeric", `let i = 0; { let i = "constructor"; ({})[i]; }`, hardeningAll, false},
		{"top_level_this_aliases_var", `var i = 0; this.i = "constructor"; ({})[i]`, hardeningAll, false},
		{"top_level_this_before_var", `const g = this; var i = 0; g.i = "constructor"; ({})[i]`, hardeningAll, false},
		{"top_level_arrow_this_aliases_var", `const f = () => { this.i = "constructor"; }; var i = 0; f(); ({})[i]`, hardeningAll, false},
		{"nested_block_var_hoisted", `if (cond) { var i = 0; } ({})[i]`, hardeningAll, false},
		{"nested_block_var_reassigned", `var i = 0; if (cond) { var i = "constructor"; } ({})[i]`, hardeningAll, false},
		{"mutable_global_Number_not_trusted", `const i = Number(x); arr[i]`, hardeningAll, false},
		{"mutable_global_Math_floor_not_trusted", `const i = Math.floor(x); arr[i]`, hardeningAll, false},
		{"logical_assign_poisons_numeric", `let i = 0; i ||= "constructor"; ({})[i]`, hardeningAll, false},
		{"add_assign_string_poisons_numeric", `let i = 0; i += "constructor"; ({})[i]`, hardeningAll, false},
		{"self_referential_var_cycle", `var a = b; var b = a; ({})[a]`, hardeningAll, false},
		{"hoisted_var_used_before_decl", `({})[i]; var i = 0;`, hardeningAll, false},
		{"numeric_plus_string_concat", `const i = 0; obj[i + "constructor"]`, hardeningAll, false},
		{"conditional_one_non_numeric_branch", `const i = 0; obj[flag ? i : "constructor"]`, hardeningAll, false},
		{"bigint_binding_triggers_bigint", `const i = 1n; arr[i]`, hardeningAll, true},
		{"obj_string_concat_bracket", `obj["Big" + "Int"]`, hardeningAll, false},
		{"globalThis_string_concat_bracket", `globalThis["Big" + "Int"]`, hardeningAll, false},
		{"provably_numeric_with_dangerous_inner", `arr[globalThis.x | 0]`, hardeningAll, false},
		{"dynamic_bracket_followed_by_bigint_literal", `arr[i]; const x = 1n;`, hardeningAll, true},
		// Safe Object.* and bare keys
		{"Object_keys_empty", `Object.keys({})`, 0, false},
		{"Object_hasOwn_safe", `Object.hasOwn(o, "a")`, 0, false},
		{"Object_is_safe", `Object.is(a, b)`, 0, false},
		{"Object_fromEntries_collections", `Object.fromEntries([["a", 1]])`, hardeningCollections, false},
		{"bare_keys_method", `arr.keys()`, 0, false},
		// Fail-closed Object.* and arguments
		{"Object_keys_globalThis", `Object.keys(globalThis)`, hardeningAll, false},
		{"Object_hasOwn_globalThis", `Object.hasOwn(globalThis, "BigInt")`, hardeningAll, false},
		{"Object_values", `Object.values({})`, hardeningAll, false},
		{"Object_entries", `Object.entries({})`, hardeningAll, false},
		{"Object_getOwnPropertyDescriptor", `Object.getOwnPropertyDescriptor({}, "a")`, hardeningAll, false},
		{"Object_getOwnPropertyDescriptors", `Object.getOwnPropertyDescriptors({})`, hardeningAll, false},
		{"Object_getOwnPropertyNames", `Object.getOwnPropertyNames({})`, hardeningAll, false},
		{"Object_getOwnPropertySymbols", `Object.getOwnPropertySymbols({})`, hardeningAll, false},
		{"Object_getPrototypeOf", `Object.getPrototypeOf({})`, hardeningAll, false},
		{"Object_defineProperty", `Object.defineProperty({}, "a", { value: 1 })`, hardeningAll, false},
		{"Object_defineProperties", `Object.defineProperties({}, {})`, hardeningAll, false},
		{"Object_freeze", `Object.freeze({})`, hardeningAll, false},
		{"Object_seal", `Object.seal({})`, hardeningAll, false},
		{"Object_preventExtensions", `Object.preventExtensions({})`, hardeningAll, false},
		{"Object_setPrototypeOf", `Object.setPrototypeOf({}, null)`, hardeningAll, false},
		{"bare_Object", `const O = Object; O`, hardeningAll, false},
		// Explicit BigInt APIs
		{"explicit_BigInt64Array", `new BigInt64Array(4)`, hardeningTypedArray | hardeningBigInt, true},
		{"explicit_BigUint64Array", `new BigUint64Array(4)`, hardeningTypedArray | hardeningBigInt, true},
		{"explicit_DataView", `new DataView(buf)`, hardeningTypedArray | hardeningBigInt, true},
		{"explicit_getBigInt64", `dv.getBigInt64(0)`, hardeningBigInt, true},
		{"explicit_getBigUint64", `dv.getBigUint64(0)`, hardeningBigInt, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, astProg, flags, err := parseAndCompileScriptWithBudget(tc.code, nil)
			if err != nil {
				t.Fatalf("parseAndCompileScriptWithBudget(%q) err: %v", tc.code, err)
			}
			if flags != tc.wantFlags {
				t.Fatalf("flags(%q) = %06b, want %06b", tc.code, flags, tc.wantFlags)
			}
			_, explicitBI := scanASTHardeningDetail(astProg)
			if explicitBI != tc.wantExplicitBI {
				t.Fatalf("explicitBigInt(%q) = %v, want %v", tc.code, explicitBI, tc.wantExplicitBI)
			}
		})
	}
}

func TestBigIntPersistentSessionTaintDecoupling(t *testing.T) {
	tmp := t.TempDir()
	defer globalSessionPool.closeAll()

	getSessionTainted := func(sid string) bool {
		globalSessionPool.mu.Lock()
		defer globalSessionPool.mu.Unlock()
		s := globalSessionPool.sessions[sessionPoolKey(sid, true)]
		if s == nil || s.budget == nil {
			t.Fatalf("session %q not found", sid)
		}
		return s.budget.bigIntTainted
	}

	t.Run("static_and_dynamic_brackets_do_not_taint", func(t *testing.T) {
		sid := "bi-untainted-brackets"
		r1 := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000,
			Code: `const arr = [10, 20, 30]; arr[0] + Object.keys({ a: 1 }).length`,
		})
		if r1.Error != "" {
			t.Fatalf("turn 1 failed: %s", r1.Error)
		}
		if getSessionTainted(sid) {
			t.Fatalf("expected bigIntTainted == false after arr[0] and Object.keys")
		}

		r2 := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
			Code: `let s = 0; for (let i = 0; i < arr.length; i++) s += arr[i]; s`,
		})
		if r2.Error != "" {
			t.Fatalf("turn 2 failed: %s", r2.Error)
		}
		if getSessionTainted(sid) {
			t.Fatalf("expected bigIntTainted == false after dynamic arr[i] without BigInt")
		}

		// Turn 3 numeric loop should run untainted (no BigInt AST rewrite needed).
		r3 := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
			Code: `let total = 0; for (let i = 0; i < 100; i++) total += i; total`,
		})
		if r3.Error != "" || r3.Result != int64(4950) {
			t.Fatalf("turn 3 failed: res=%#v err=%q", r3.Result, r3.Error)
		}
		if getSessionTainted(sid) {
			t.Fatalf("expected bigIntTainted == false after untainted numeric loop")
		}
	})

	t.Run("dynamic_BigInt_call_taints_and_guards_subsequent_turns", func(t *testing.T) {
		sid := "bi-dynamic-ctor-taint"
		r1 := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000,
			Code: `globalThis.b1 = globalThis["Big" + "Int"](1); 1`,
		})
		if r1.Error != "" {
			t.Fatalf("turn 1 failed: %s", r1.Error)
		}
		if !getSessionTainted(sid) {
			t.Fatalf("expected bigIntTainted == true after globalThis['Big'+'Int'](1)")
		}
		r2 := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
			Code: `globalThis.myShl = (a, b) => a << b; 1`,
		})
		if r2.Error != "" {
			t.Fatalf("turn 2 failed: %s", r2.Error)
		}
		r3 := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
			Code: `myShl(b1, globalThis["Big" + "Int"](200000000))`,
		})
		if !strings.Contains(r3.Error, "RangeError") {
			t.Fatalf("expected RangeError on tainted turn 3, got res=%#v err=%q", r3.Result, r3.Error)
		}
	})

	t.Run("dynamic_bracket_BigInt_shift_same_turn_rejected", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
			Code: `const k = "Big" + "Int"; const B = globalThis[k]; B(1) << B(200000000)`,
		})
		if !strings.Contains(res.Error, "RangeError") {
			t.Fatalf("expected RangeError, got res=%#v err=%q", res.Result, res.Error)
		}
	})

	t.Run("eval_and_Function_bigint_literal_taints_session", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
		}{
			{"eval_bigint", `globalThis.v = eval("1n"); 1`},
			{"Function_bigint", `globalThis.v = Function("return 1n")(); 1`},
			{"BigInt_asIntN", `globalThis.v = globalThis["Big" + "Int"].asIntN(8, "1"); 1`},
			{"BigInt_asUintN", `globalThis.v = globalThis["Big" + "Int"].asUintN(8, "1"); 1`},
			{"BigInt64Array", `globalThis.v = new BigInt64Array(1)[0]; 1`},
			{"dynamic_BigInt64Array", `const C = globalThis["Big" + "Int64Array"]; globalThis.v = new C(1)[0]; 1`},
			{"dynamic_BigUint64Array", `const C = globalThis["Big" + "Uint64Array"]; globalThis.v = new C(1)[0]; 1`},
			{"dynamic_DataView_getBigInt64", `const DV = globalThis["Data" + "View"]; const dv = new DV(new ArrayBuffer(8)); globalThis.v = dv["getBig" + "Int64"](0); 1`},
			{"dynamic_DataView_getBigUint64", `const DV = globalThis["Data" + "View"]; const dv = new DV(new ArrayBuffer(8)); globalThis.v = dv["getBig" + "Uint64"](0); 1`},
			{"dynamic_bracket_plus_bigint_literal", `const a = [1]; const x = a[0 + 0]; globalThis.v = 1n; x`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sid := "bi-taint-" + tc.name
				r1 := runCodeExec(ExecRequest{
					Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000,
					Code: tc.code,
				})
				if r1.Error != "" {
					t.Fatalf("turn 1 failed: %s", r1.Error)
				}
				if !getSessionTainted(sid) {
					t.Fatalf("expected bigIntTainted == true after %s", tc.name)
				}
				r2 := runCodeExec(ExecRequest{
					Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
					Code: `globalThis.sh = (a, b) => a << b; 1`,
				})
				if r2.Error != "" {
					t.Fatalf("turn 2 failed: %s", r2.Error)
				}
				r3 := runCodeExec(ExecRequest{
					Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
					Code: `sh(1n, 200000000n)`,
				})
				if !strings.Contains(r3.Error, "RangeError") {
					t.Fatalf("expected RangeError on turn 3, got res=%#v err=%q", r3.Result, r3.Error)
				}
			})
		}
	})
}

func TestBigIntFastPathSemanticsAndGuards(t *testing.T) {
	tmp := t.TempDir()

	// Force BigInt rewriting (via 0n) and exercise all 6 helper operators (.a, .s, .m, .p, .l, .r)
	// across primitive numbers, primitive strings, BigInts, mixed types, and objects with valueOf/Symbol.toPrimitive.
	res := runCodeExec(ExecRequest{
		Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
		Code: `
			const _trigger = 0n;
			function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }

			// Primitive number fast path
			assert(10 + 32 === 42, "num add");
			assert(50 - 8 === 42, "num sub");
			assert(6 * 7 === 42, "num mul");
			assert(2 ** 10 === 1024, "num exp");
			assert((1 << 5) === 32, "num shl");
			assert((-16 >> 2) === -4, "num shr");
			assert(Number.isNaN(NaN + 1), "num NaN add");
			assert(Object.is(-0 + -0, -0), "num -0 add");

			// Primitive string fast path for '+'
			assert("hello" + " world" === "hello world", "str add");

			// Mixed string + number (falls back to evalBinary -> JS binary)
			assert("n=" + 42 === "n=42", "str+num");
			assert(42 + "!" === "42!", "num+str");

			// BigInt slow path
			assert((10n + 32n) === 42n, "bi add");
			assert((50n - 8n) === 42n, "bi sub");
			assert((6n * 7n) === 42n, "bi mul");
			assert((2n ** 10n) === 1024n, "bi exp");
			assert((1n << 5n) === 32n, "bi shl");
			assert((-16n >> 2n) === -4n, "bi shr");

			// Mixed number + BigInt must throw TypeError
			for (const fn of [
				() => 1 + 1n,
				() => 1 - 1n,
				() => 1 * 1n,
				() => 1 ** 1n,
				() => 1 << 1n,
				() => 1 >> 1n,
			]) {
				let threw = false;
				try { fn(); } catch (e) { threw = e instanceof TypeError; }
				assert(threw, "mixed number/BigInt TypeError");
			}

			// Object with valueOf returning BigInt must go through evalBinary & enforce maxBigIntBits
			const objValOf = { valueOf() { return 1n; } };
			const objBigShift = { valueOf() { return 200000000n; } };
			assert((objValOf + 2n) === 3n, "valueOf BigInt add");
			assert((objValOf << 3n) === 8n, "valueOf BigInt shl");
			let threwRange = false;
			try { objValOf << objBigShift; } catch (e) { threwRange = e instanceof RangeError; }
			assert(threwRange, "valueOf BigInt shift enforces maxBigIntBits");

			// Object with Symbol.toPrimitive returning BigInt
			const objToPrim = { [Symbol.toPrimitive]() { return 2n; } };
			assert((objToPrim * 21n) === 42n, "Symbol.toPrimitive BigInt mul");
			let threwRange2 = false;
			try { objToPrim ** objBigShift; } catch (e) { threwRange2 = e instanceof RangeError; }
			assert(threwRange2, "Symbol.toPrimitive BigInt exp enforces maxBigIntBits");

			// Boxed Number with overridden valueOf returning BigInt (typeof === "object")
			const boxed = new Number(1);
			boxed.valueOf = () => 1n;
			let threwRange3 = false;
			try { boxed << objBigShift; } catch (e) { threwRange3 = e instanceof RangeError; }
			assert(threwRange3, "boxed Number overridden valueOf enforces maxBigIntBits");

			true;
		`,
	})
	if res.Error != "" || res.Result != true {
		t.Fatalf("fast-path semantics/guards failed: res=%#v err=%q", res.Result, res.Error)
	}
}

func BenchmarkProbe_StatelessDynamicBracket(b *testing.B) {
	tmp := b.TempDir()

	b.Run("const_index_arr_0", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
				Code: `const arr = [1, 2, 3]; arr[0]`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("dyn_index_arr_i", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
				Code: `const arr = [1, 2, 3]; const i = 0; arr[i]`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("for_loop_arr_i_sum", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
				Code: `const arr = [1, 2, 3, 4, 5]; let s = 0; for (let i = 0; i < arr.length; i++) s += arr[i]; s`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})
}

func BenchmarkProbe_HardeningBracketAndBigInt(b *testing.B) {
	tmp := b.TempDir()
	defer globalSessionPool.closeAll()

	b.Run("stateless_baseline", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
				Code: `const x = 1 + 2; x`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("stateless_arr_0", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
				Code: `const arr = [1, 2, 3]; arr[0]`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("stateless_Object_keys", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, TimeoutMs: 2000,
				Code: `Object.keys({ a: 1, b: 2 }).length`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("warm_numeric_loop_baseline", func(b *testing.B) {
		sid := "bench-warm-baseline"
		res := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000,
			Code: `const n = 500; n`,
		})
		if res.Error != "" {
			b.Fatal(res.Error)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
				Code: `var s = 0; for (let i = 0; i < n; i++) s += i; s`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("warm_numeric_loop_after_bracket", func(b *testing.B) {
		sid := "bench-warm-after-bracket"
		res := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000,
			Code: `const arr = [1, 2, 3]; const k = 0; const n = 500; arr[k]`,
		})
		if res.Error != "" {
			b.Fatal(res.Error)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
				Code: `var s = 0; for (let i = 0; i < n; i++) s += i; s`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})

	b.Run("warm_dynamic_bracket_loop", func(b *testing.B) {
		sid := "bench-warm-dyn-bracket"
		res := runCodeExec(ExecRequest{
			Cwd: tmp, ReadOnly: true, SessionId: sid, ResetSession: true, TimeoutMs: 2000,
			Code: `const arr = Array.from({ length: 500 }, (_, i) => i); arr.length`,
		})
		if res.Error != "" {
			b.Fatal(res.Error)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd: tmp, ReadOnly: true, SessionId: sid, TimeoutMs: 2000,
				Code: `var s = 0; for (let i = 0; i < arr.length; i++) s += arr[i]; s`,
			})
			if res.Error != "" {
				b.Fatal(res.Error)
			}
		}
	})
}
