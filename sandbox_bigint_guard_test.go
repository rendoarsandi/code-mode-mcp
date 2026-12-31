package main

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
)

func TestFindLineCommentStart(t *testing.T) {
	tests := []struct {
		name string
		line string
		want int
	}{
		{"plain_comment", "const x = 1; // comment", 13},
		{"no_comment", "const x = 1 + 2;", -1},
		{"double_quoted_url", `const u = "http://example.com"; const r = (`, -1},
		{"single_quoted_url", `const u = 'http://example.com'; const r = (`, -1},
		{"double_quoted_url_then_comment", `const u = "http://example.com"; // real`, 32},
		{"single_quoted_url_then_comment", `const u = 'http://example.com'; // real`, 32},
		{"escaped_double_quote_in_string", `const s = "a\"http://x\"b"; // real`, 28},
		{"escaped_single_quote_in_string", `const s = 'a\'http://x\'b'; // real`, 28},
		{"escaped_backslash_before_quote", `const s = "abc\\"; // real`, 19},
		{"trailing_backslash_in_string", `const s = "abc\`, -1},
		{"template_literal_url", "const u = `http://example.com`; const r = (", -1},
		{"template_literal_url_then_comment", "const u = `http://example.com`; // real", 32},
		{"template_literal_escaped_backtick", "const u = `a\\`http://x`; // real", 25},
		{"template_literal_interp_with_url_and_braces", "const u = `a ${({k: \"http://x\"})} // still tmpl` // real", 49},
		{"template_literal_nested_template", "const u = `${`http://a`} // outer` // real", 35},
		{"template_literal_trailing_backslash", "const u = `abc\\", -1},
		{"block_comment_with_slashes", `const x = /* // not line */ 1; // real`, 31},
		{"block_comment_with_quotes", `const x = /* " // */ 1; // real`, 24},
		{"unclosed_block_comment", `const x = /* // still block`, -1},
		{"block_comment_delimiter_inside_string", `const s = "/*" + "*/"; // real`, 23},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := findLineCommentStart(tc.line)
			if got != tc.want {
				t.Fatalf("findLineCommentStart(%q) = %d, want %d", tc.line, got, tc.want)
			}
		})
	}
}

func TestBigIntScannerHelpers(t *testing.T) {
	t.Run("skipWSAndCommentsFwd", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
			want byte
		}{
			{"ascii_ws", " \t\v\f\r\nX", 'X'},
			{"nbsp_and_bom", "\u00A0\uFEFFX", 'X'},
			{"unicode_ls_ps", "\u2028\u2029X", 'X'},
			{"line_comment_lf", "// hello\nX", 'X'},
			{"line_comment_ls", "// hello\u2028X", 'X'},
			{"line_comment_ps", "// hello\u2029X", 'X'},
			{"block_comment", "/* a * b */X", 'X'},
			{"combined", " \u00A0 /* c1 */ // c2\r\n\uFEFF\u2028X", 'X'},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := &biRewriter{src: tc.src}
				idx := r.skipWSAndCommentsFwd(0, len(tc.src))
				if idx >= len(tc.src) || tc.src[idx] != tc.want {
					t.Fatalf("skipWSAndCommentsFwd(%q) = %d, want byte %q", tc.src, idx, tc.want)
				}
			})
		}
	})

	t.Run("stepBackOpenParen", func(t *testing.T) {
		cases := []struct {
			name   string
			src    string
			pos    int
			wantOk bool
		}{
			{"simple_spaces", "(  10", 3, true},
			{"nbsp_and_bom", "(\u00A0\uFEFF10", len("(\u00A0\uFEFF"), true},
			{"block_comment", "(/* comment */ 10", len("(/* comment */ "), true},
			{"line_comment_after_paren", "( // trailing\n  10", len("( // trailing\n  "), true},
			{"crlf_and_url", "const u = \"http://x\"; (\r\n  10", len("const u = \"http://x\"; (\r\n  "), true},
			{"unicode_ls_isolates_earlier_comment", "// earlier\u2028const r = (\n  10", len("// earlier\u2028const r = (\n  "), true},
			{"unicode_ps_isolates_earlier_comment", "// earlier\u2029const r = (\u2029  10", len("// earlier\u2029const r = (\u2029  "), true},
			{"unicode_ls_as_newline", "const u = 'http://x'; (\u2028  10", len("const u = 'http://x'; (\u2028  "), true},
			{"no_open_paren", "const x = 10", len("const x = "), false},
			{"at_zero", "(10)", 0, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := &biRewriter{src: tc.src}
				got, ok := r.stepBackOpenParen(tc.pos)
				if ok != tc.wantOk {
					t.Fatalf("stepBackOpenParen(%q, %d) ok=%v, want %v (got=%d)", tc.src, tc.pos, ok, tc.wantOk, got)
				}
				if ok && tc.src[got] != '(' {
					t.Fatalf("stepBackOpenParen(%q, %d) returned idx %d (%q), want '('", tc.src, tc.pos, got, tc.src[got])
				}
			})
		}
	})

	t.Run("expandBinarySpan_balanced_invariant", func(t *testing.T) {
		// Unmatched ')' on the left: stepBackOpenParen stops early, so afterLeftClose must NOT advance past ')'.
		src := "10) + (2)"
		r := &biRewriter{src: src}
		newStart, newEnd, afterL, beforeR := r.expandBinarySpan(0, 2, 7, 8, "+")
		if newStart != 0 {
			t.Fatalf("newStart = %d, want 0", newStart)
		}
		if afterL != 2 {
			t.Fatalf("afterLeftClose = %d, want 2 (must not include unmatched ')')", afterL)
		}
		if beforeR != 6 || newEnd != 9 {
			t.Fatalf("right span = [%d, %d], want [6, 9]", beforeR, newEnd)
		}

		// Partially matched nested parens: only 1 opening '(' for 2 closing ')'.
		src2 := "(10)) + 2"
		r2 := &biRewriter{src: src2}
		ns2, ne2, al2, br2 := r2.expandBinarySpan(1, 3, 8, 9, "+")
		if ns2 != 0 || al2 != 4 {
			t.Fatalf("partial match: got newStart=%d afterL=%d, want 0, 4 (slice=%q)", ns2, al2, src2[ns2:al2])
		}
		if br2 != 8 || ne2 != 9 {
			t.Fatalf("partial match right: got beforeR=%d newEnd=%d, want 8, 9", br2, ne2)
		}

		// Out-of-bounds guard returns inputs unchanged.
		ns3, ne3, al3, br3 := r.expandBinarySpan(-1, 2, 7, 8, "+")
		if ns3 != -1 || ne3 != 8 || al3 != 2 || br3 != 7 {
			t.Fatalf("invalid bounds: got (%d,%d,%d,%d)", ns3, ne3, al3, br3)
		}
	})

	t.Run("expandCloseLeft_and_expandOpenRight", func(t *testing.T) {
		src := "((a)) + ((b))"
		r := &biRewriter{src: src}
		if got := r.expandCloseLeft(2, 3, 6); got != 0 {
			t.Fatalf("expandCloseLeft = %d, want 0", got)
		}
		if got := r.expandCloseLeft(-1, 3, 6); got != -1 {
			t.Fatalf("expandCloseLeft OOB = %d, want -1", got)
		}
		// Unmatched close stops early without error.
		rUnmatched := &biRewriter{src: "a)) + b"}
		if got := rUnmatched.expandCloseLeft(0, 1, 4); got != 0 {
			t.Fatalf("expandCloseLeft unmatched = %d, want 0", got)
		}

		if got := r.expandOpenRight(7, 10, 11); got != 13 {
			t.Fatalf("expandOpenRight = %d, want 13", got)
		}
		if got := r.expandOpenRight(-1, 10, 11); got != 11 {
			t.Fatalf("expandOpenRight OOB = %d, want 11", got)
		}
		// Unmatched open stops early without error.
		rUnmatchedR := &biRewriter{src: "+ ((b"}
		if got := rUnmatchedR.expandOpenRight(1, 4, 5); got != 5 {
			t.Fatalf("expandOpenRight unmatched = %d, want 5", got)
		}
	})
}

func TestBigIntMultilineParenAfterURLString(t *testing.T) {
	tmp := t.TempDir()
	defer globalSessionPool.closeAll()

	cases := []struct {
		name string
		code string
		want string
	}{
		{
			name: "live_reproducer_number",
			code: "const b = 1n; const u = \"http://example.com\"; const r = (\n  10) + 2; r",
			want: "12",
		},
		{
			name: "live_reproducer_bigint",
			code: "const u = \"http://example.com\"; const r = (\n  1n) + 2n; r",
			want: "3",
		},
		{
			name: "single_quoted_url",
			code: "const u = 'https://example.com/a//b'; const r = (\n  10n) + 2n; r",
			want: "12",
		},
		{
			name: "escaped_quote_before_url",
			code: "const u = \"prefix \\\" http://example.com\"; const r = (\n  4n) * 5n; r",
			want: "20",
		},
		{
			name: "template_literal_url",
			code: "const x = 1; const u = `http://example.com/${x}//ok`; const r = (\n  7n) + 8n; r",
			want: "15",
		},
		{
			name: "block_comment_and_real_line_comment",
			code: "const u = \"http://example.com\"; /* // */ const r = ( // open\n  9n) + 1n; r",
			want: "10",
		},
		{
			name: "unicode_line_separator_after_comment",
			code: "// top comment\u2028const u = \"http://example.com\"; const r = (\u2028  6n) + 7n; r",
			want: "13",
		},
		{
			name: "unicode_paragraph_separator",
			code: "// top comment\u2029const r = (\u2029  20n) - 5n; r",
			want: "15",
		},
		{
			name: "nested_multiline_parens_after_url",
			code: "const u = \"http://example.com\"; const r = ((\n  3n)\n  ) + (\n  4n); r",
			want: "7",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 2000,
				Code:      tc.code,
			})
			if res.Error != "" {
				t.Fatalf("%s: unexpected error: %s", tc.name, res.Error)
			}
			got := fmt.Sprintf("%v", res.Result)
			if got != tc.want {
				t.Fatalf("%s: got %q (%T), want %q", tc.name, got, res.Result, tc.want)
			}
		})
	}
}

func TestContainsAwaitOrYield(t *testing.T) {
	if containsAwaitOrYield(nil) {
		t.Fatal("containsAwaitOrYield(nil) = true, want false")
	}

	parseExpr := func(t *testing.T, wrapper string) ast.Expression {
		t.Helper()
		prog, err := goja.Parse("", wrapper)
		if err != nil {
			t.Fatalf("parse %q failed: %v", wrapper, err)
		}
		fnDecl, ok := prog.Body[0].(*ast.FunctionDeclaration)
		if !ok || fnDecl.Function == nil || fnDecl.Function.Body == nil || len(fnDecl.Function.Body.List) == 0 {
			t.Fatalf("expected function declaration with body in %q", wrapper)
		}
		es, ok := fnDecl.Function.Body.List[0].(*ast.ExpressionStatement)
		if !ok {
			t.Fatalf("expected expression statement in %q, got %T", wrapper, fnDecl.Function.Body.List[0])
		}
		return es.Expression
	}

	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"await_direct", "async function f() { await p; }", true},
		{"yield_direct", "function* f() { yield 1; }", true},
		{"nested_function_boundary", "async function f() { (async function() { await p; }); }", false},
		{"nested_arrow_boundary", "async function f() { (async () => await p); }", false},
		{"nested_class_boundary", "async function f() { (class { async m() { await p; } }); }", false},
		{"assign_rhs", "async function f() { x = await p; }", true},
		{"binary_rhs", "async function f() { 1 + await p; }", true},
		{"unary_operand", "async function f() { !(await p); }", true},
		{"conditional_test", "async function f() { (await p) ? 1 : 2; }", true},
		{"conditional_alt", "async function f() { ok ? 1 : await p; }", true},
		{"sequence_expr", "async function f() { (1, await p); }", true},
		{"call_callee", "async function f() { (await fn)(); }", true},
		{"call_arg", "async function f() { fn(1, await p); }", true},
		{"new_callee", "async function f() { new (await C)(); }", true},
		{"new_arg", "async function f() { new C(await p); }", true},
		{"dot_left", "async function f() { (await obj).prop; }", true},
		{"bracket_member", "async function f() { obj[await key]; }", true},
		{"array_literal", "async function f() { [1, await p]; }", true},
		{"object_computed_key", "async function f() { ({ [await k]: 1 }); }", true},
		{"object_value", "async function f() { ({ a: await p }); }", true},
		{"object_spread", "async function f() { ({ ...(await obj) }); }", true},
		{"template_tag", "async function f() { (await tag)`hi`; }", true},
		{"template_expr", "async function f() { `hi ${await p}`; }", true},
		{"call_spread", "async function f() { fn(...(await arr)); }", true},
		{"optional_chain", "async function f() { (await obj)?.a?.b; }", true},
		{"plain_composite_false", "async function f() { ({ a: [1 + 2], ...obj }).a?.[0]; }", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr := parseExpr(t, tc.src)
			got := containsAwaitOrYield(expr)
			if got != tc.want {
				t.Fatalf("containsAwaitOrYield(%q) = %v, want %v", tc.src, got, tc.want)
			}
		})
	}

	// PrivateDotExpression directly via AST node.
	pdot := &ast.PrivateDotExpression{Left: &ast.AwaitExpression{}}
	if !containsAwaitOrYield(pdot) {
		t.Fatal("containsAwaitOrYield(PrivateDotExpression{Await}) = false, want true")
	}
	if containsAwaitOrYield(&ast.PrivateDotExpression{Left: &ast.Identifier{Name: "this"}}) {
		t.Fatal("containsAwaitOrYield(PrivateDotExpression{this}) = true, want false")
	}
}

func TestPatternDeclaresName(t *testing.T) {
	if patternDeclaresName(nil, "eval") {
		t.Fatal("patternDeclaresName(nil) = true, want false")
	}

	parseParam := func(t *testing.T, paramSrc string) ast.Expression {
		t.Helper()
		prog, err := goja.Parse("", "function f("+paramSrc+") {}")
		if err != nil {
			t.Fatalf("parse param %q failed: %v", paramSrc, err)
		}
		fnDecl := prog.Body[0].(*ast.FunctionDeclaration)
		pl := fnDecl.Function.ParameterList
		if len(pl.List) > 0 {
			return pl.List[0].Target
		}
		return pl.Rest
	}

	cases := []struct {
		name  string
		param string
		want  bool
	}{
		{"identifier_match", "eval", true},
		{"identifier_miss", "other", false},
		{"array_element", "[a, eval]", true},
		{"array_rest", "[a, ...eval]", true},
		{"array_miss", "[a, ...b]", false},
		{"object_shorthand", "{ a, eval }", true},
		{"object_keyed_nested", "{ a: [eval] }", true},
		{"object_rest", "{ a, ...eval }", true},
		{"object_miss", "{ a, b: c, ...rest }", false},
		{"default_assign", "eval = 1", true},
		{"default_nested", "{ a: eval = 2 } = {}", true},
		{"param_rest", "...eval", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pat := parseParam(t, tc.param)
			if got := patternDeclaresName(pat, "eval"); got != tc.want {
				t.Fatalf("patternDeclaresName(%q, \"eval\") = %v, want %v", tc.param, got, tc.want)
			}
		})
	}

	// Direct SpreadElement and ObjectPattern with SpreadElement child.
	spread := &ast.SpreadElement{Expression: &ast.Identifier{Name: "eval"}}
	if !patternDeclaresName(spread, "eval") {
		t.Fatal("patternDeclaresName(SpreadElement{eval}) = false, want true")
	}
	objWithSpread := &ast.ObjectPattern{Properties: []ast.Property{spread}}
	if !patternDeclaresName(objWithSpread, "eval") {
		t.Fatal("patternDeclaresName(ObjectPattern{SpreadElement{eval}}) = false, want true")
	}
}

func TestRewriteDirectEvalCallAndASTWalkers(t *testing.T) {
	t.Run("ast_rewrite_direct_eval_branches", func(t *testing.T) {
		rewrite := func(t *testing.T, src string, insideDirectEval bool) string {
			t.Helper()
			prog, err := goja.Parse("", src)
			if err != nil {
				t.Fatalf("parse %q failed: %v", src, err)
			}
			out, err := rewriteBigIntAST(src, prog, "__h", 256, insideDirectEval)
			if err != nil {
				t.Fatalf("rewriteBigIntAST(%q) failed: %v", src, err)
			}
			return out
		}

		// Zero-argument eval() is returned unchanged.
		if got := rewrite(t, `eval()`, false); got != `eval()` {
			t.Fatalf("zero-arg eval got %q, want %q", got, `eval()`)
		}
		// Spread args inside sloppy function scope uses direct arrow + __h.d(..., ...__h.ea(..., false)).
		if got := rewrite(t, `function f(a) { return eval(...a); }`, false); !strings.Contains(got, "__h.d((eval, __h_a) => eval(__h_a), ...__h.ea([") || !strings.Contains(got, ", false)") {
			t.Fatalf("spread in sloppy fn: unexpected rewrite %q", got)
		}
		// Spread args in strict mode inside direct eval uses __h.wE(...__h.ea(..., false)).
		if got := rewrite(t, `"use strict"; eval(...a);`, true); !strings.Contains(got, "__h.wE(...__h.ea(") {
			t.Fatalf("spread in strict nested direct eval: unexpected rewrite %q", got)
		}
		// Spread args at top-level (scopeDepth==0, not inside direct eval) uses eval(...__h.ea(..., false)).
		if got := rewrite(t, `eval(...a);`, false); !strings.Contains(got, "eval(...__h.ea(") {
			t.Fatalf("spread at top-level: unexpected rewrite %q", got)
		}
		// Multi-arg direct eval in sloppy function preserves extra arguments and routes via __h.d.
		if got := rewrite(t, `function f() { return eval("1n + 2n", 99); }`, false); !strings.Contains(got, ", 99") || !strings.Contains(got, "__h.d((eval, __h_a) => eval(__h_a), ") {
			t.Fatalf("multi-arg sloppy direct eval: unexpected rewrite %q", got)
		}
		// Strict nested direct eval uses __h.wE(a0, rest).
		if got := rewrite(t, `"use strict"; eval("1n + 2n", 42);`, true); !strings.Contains(got, `__h.wE("1n + 2n", 42)`) {
			t.Fatalf("strict nested direct eval: unexpected rewrite %q", got)
		}
		// Helper name collision rejected with error.
		prog, _ := goja.Parse("", `const __h = 1;`)
		if _, err := rewriteBigIntAST(`const __h = 1;`, prog, "__h", 256, false); err == nil {
			t.Fatal("expected error when user code references helperName")
		}
	})

	t.Run("code_exec_direct_eval_and_walkers", func(t *testing.T) {
		tmp := t.TempDir()
		defer globalSessionPool.closeAll()

		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }

				// Spread args in sloppy direct eval, top-level eval, and nested eval.
				function spreadSloppy() {
					let v = 40n;
					const args = ["v + 2n"];
					return eval(...args);
				}
				const spreadRes = spreadSloppy();
				assert(spreadRes === 42n, "spread sloppy direct eval got: " + typeof spreadRes + " " + String(spreadRes));
				assert(eval(...["10n + 5n"]) === 15n, "spread top-level eval");
				assert(eval("(() => { const a = ['3n + 4n']; return eval(...a); })()") === 7n, "spread nested eval");
				assert(eval() === undefined, "zero-arg eval");
				assert(eval("2n + 3n", "ignored") === 5n, "multi-arg eval");

				// Shadowed eval in destructuring parameter, catch clause, and block lexical decl.
				function shadowDestruct({ eval }) { return eval("ok"); }
				assert(shadowDestruct({ eval: s => "d:" + s }) === "d:ok", "shadow destructuring param");

				function shadowBlock() {
					{
						const eval = s => "b:" + s;
						return eval("ok");
					}
				}
				assert(shadowBlock() === "b:ok", "shadow block const");

				function shadowCatch() {
					try { throw (s => "c:" + s); } catch (eval) { return eval("ok"); }
				}
				assert(shadowCatch() === "c:ok", "shadow catch param");

				// Strict mode direct eval.
				function strictFn() {
					"use strict";
					return eval("2n * 3n");
				}
				assert(strictFn() === 6n, "strict direct eval");

				// Shorthand { eval } inside direct eval.
				const objFromEval = eval("({ eval })");
				assert(typeof objFromEval.eval === "function", "shorthand eval in direct eval");

				// Exercise class, private field, loops, switch, try/catch/finally, with, and compound assignments.
				class Box {
					#v = 1n;
					static init = 2n;
					static { Box.init += 3n; }
					add(d) { this.#v += d; return this.#v; }
				}
				const box = new Box();
				assert(Box.init === 5n && box.add(4n) === 5n, "class static block and private field");

				const holder = { n: 2n };
				holder.n += 3n;
				assert(holder.n === 5n, "dot compound assign");

				let total = 0n;
				for (let i = 0n; i < 3n; i += 1n) { total += i; }
				let wi = 0;
				while (wi < 2) { total += 1n; wi++; }
				do { total += 1n; wi--; } while (wi > 0);
				for (const k in { a: 1 }) { if (k === "a") total += 1n; }
				for (const v of [1n, 2n]) { total += v; }
				switch (total) {
					case 11n: total += 1n; break;
					default: break;
				}
				let finRan = false;
				try { total += 1n; } catch (e) {} finally { finRan = true; }
				assert(total === 13n && finRan, "loops switch try/finally");

				// Generator yield in eval argument (containsAwaitOrYield branch).
				function* gen() {
					const s = eval(yield "need");
					return s;
				}
				const g = gen();
				assert(g.next().value === "need", "generator yield");
				assert(g.next("1n + 2n").value === 3n, "generator eval resume");
				true;
			`,
		})
		if res.Error != "" || res.Result != true {
			t.Fatalf("direct eval / AST walker checks failed: res=%#v err=%q", res.Result, res.Error)
		}

		// Spread args exploit inside direct eval must still be blocked by BigInt cap.
		resExploit := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code:      `function f() { const a = ["1n << 200000000n"]; return eval(...a); } f()`,
		})
		if !strings.Contains(resExploit.Error, "RangeError") {
			t.Fatalf("spread direct eval exploit: expected RangeError, got res=%#v err=%q", resExploit.Result, resExploit.Error)
		}
	})
}

func TestBigIntRuntimeErrorsAndEdgeCases(t *testing.T) {
	t.Run("throwBigIntSyntaxError", func(t *testing.T) {
		vm := goja.New()
		// Normal SyntaxError path.
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("expected panic from throwBigIntSyntaxError")
				}
				v, ok := r.(goja.Value)
				if !ok || !strings.Contains(v.String(), "SyntaxError") || !strings.Contains(v.String(), "bad bigint") {
					t.Fatalf("unexpected panic value: %#v", r)
				}
			}()
			throwBigIntSyntaxError(vm, "bad bigint")
		}()

		// Fallback path when global SyntaxError is undefined.
		_ = vm.Set("SyntaxError", goja.Undefined())
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("expected fallback panic from throwBigIntSyntaxError")
				}
				if !strings.Contains(fmt.Sprintf("%v", r), "SyntaxError: fallback msg") {
					t.Fatalf("unexpected fallback panic: %#v", r)
				}
			}()
			throwBigIntSyntaxError(vm, "fallback msg")
		}()
	})

	t.Run("toBigIntChecked_and_shifts", func(t *testing.T) {
		vm := goja.New()
		budget := newVMRegExpBudget()
		budget.maxAllocBytes = 1024
		ops := &bigIntRuntimeOps{
			vm:             vm,
			budget:         budget,
			rangeErrorCtor: vm.Get("RangeError"),
			maxBytes:       1024,
			maxBits:        256,
		}
		origBI, ok := goja.AssertFunction(vm.Get("BigInt"))
		if !ok {
			t.Fatal("BigInt global not callable")
		}
		ops.origBigInt = origBI

		// Valid conversions: BigInt primitive, string, boolean.
		if got := ops.toBigIntChecked(vm.ToValue(big.NewInt(42))); got.Cmp(big.NewInt(42)) != 0 {
			t.Fatalf("toBigIntChecked(42n) = %v, want 42", got)
		}
		if got := ops.toBigIntChecked(vm.ToValue("123")); got.Cmp(big.NewInt(123)) != 0 {
			t.Fatalf("toBigIntChecked(\"123\") = %v, want 123", got)
		}
		if got := ops.toBigIntChecked(vm.ToValue(true)); got.Cmp(big.NewInt(1)) != 0 {
			t.Fatalf("toBigIntChecked(true) = %v, want 1", got)
		}

		// Reject Number, undefined, null, non-numeric string.
		rejectCases := []struct {
			name    string
			val     goja.Value
			wantErr string
		}{
			{"number_int", vm.ToValue(42), "TypeError"},
			{"number_float", vm.ToValue(3.5), "RangeError"},
			{"undefined", goja.Undefined(), "TypeError"},
			{"null", goja.Null(), "TypeError"},
			{"invalid_string", vm.ToValue("not-a-number"), "SyntaxError"},
			{"oversized_invalid_digits", vm.ToValue(strings.Repeat("9", 400) + "z"), "SyntaxError"},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				defer func() {
					r := recover()
					if r == nil {
						t.Fatalf("%s: expected panic", tc.name)
					}
					if !strings.Contains(fmt.Sprintf("%v", r), tc.wantErr) {
						t.Fatalf("%s: got panic %v, want %s", tc.name, r, tc.wantErr)
					}
				}()
				ops.toBigIntChecked(tc.val)
			})
		}

		// checkedShl and checkedShr edge cases.
		zero := big.NewInt(0)
		five := big.NewInt(5)
		negFive := big.NewInt(-5)
		two := big.NewInt(2)
		negTwo := big.NewInt(-2)
		huge := big.NewInt(1_000_000)

		if got := ops.checkedShl(zero, huge); got.Sign() != 0 {
			t.Fatalf("checkedShl(0, huge) = %v, want 0", got)
		}
		if got := ops.checkedShl(five, zero); got.Cmp(five) != 0 {
			t.Fatalf("checkedShl(5, 0) = %v, want 5", got)
		}
		if got := ops.checkedShl(five, negTwo); got.Cmp(big.NewInt(1)) != 0 {
			t.Fatalf("checkedShl(5, -2) = %v, want 1", got)
		}
		if got := ops.checkedShl(five, two); got.Cmp(big.NewInt(20)) != 0 {
			t.Fatalf("checkedShl(5, 2) = %v, want 20", got)
		}

		if got := ops.checkedShr(zero, huge); got.Sign() != 0 {
			t.Fatalf("checkedShr(0, huge) = %v, want 0", got)
		}
		if got := ops.checkedShr(five, zero); got.Cmp(five) != 0 {
			t.Fatalf("checkedShr(5, 0) = %v, want 5", got)
		}
		if got := ops.checkedShr(five, negTwo); got.Cmp(big.NewInt(20)) != 0 {
			t.Fatalf("checkedShr(5, -2) = %v, want 20", got)
		}
		if got := ops.checkedShr(five, two); got.Cmp(big.NewInt(1)) != 0 {
			t.Fatalf("checkedShr(5, 2) = %v, want 1", got)
		}
		if got := ops.checkedShr(five, huge); got.Sign() != 0 {
			t.Fatalf("checkedShr(5, huge) = %v, want 0", got)
		}
		if got := ops.checkedShr(negFive, huge); got.Cmp(big.NewInt(-1)) != 0 {
			t.Fatalf("checkedShr(-5, huge) = %v, want -1", got)
		}
	})

	t.Run("code_exec_bigint_conversion_errors", func(t *testing.T) {
		tmp := t.TempDir()
		defer globalSessionPool.closeAll()

		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				function assertThrows(fn, typ, msg) {
					let caught = null;
					try { fn(); } catch (e) { caught = e; }
					if (!(caught instanceof typ)) {
						throw new Error(msg + ": expected " + typ.name + ", got " + caught);
					}
				}
				assertThrows(() => BigInt.asIntN(8, 42), TypeError, "asIntN rejects number");
				assertThrows(() => BigInt.asUintN(8, 42), TypeError, "asUintN rejects number");
				assertThrows(() => BigInt.asIntN(8), TypeError, "asIntN missing arg");
				assertThrows(() => BigInt.asUintN(8), TypeError, "asUintN missing arg");
				assertThrows(() => BigInt("9".repeat(90000) + "x"), SyntaxError, "oversized invalid digits throws SyntaxError");
				assertThrows(() => BigInt("0x" + "g".repeat(10)), SyntaxError, "short invalid hex throws SyntaxError");
				assertThrows(() => BigInt("+"), SyntaxError, "sign-only throws SyntaxError");
				assertThrows(() => BigInt("0x"), SyntaxError, "prefix-only throws SyntaxError");
				assertThrows(() => BigInt("0b102"), SyntaxError, "invalid binary digit throws SyntaxError");
				assertThrows(() => BigInt("0o78"), SyntaxError, "invalid octal digit throws SyntaxError");
				assertThrows(() => (1n ** -1n), RangeError, "negative exponent throws RangeError");
				if (BigInt.asIntN(8, "12") !== 12n) throw new Error("asIntN string");
				if (BigInt.asUintN(8, true) !== 1n) throw new Error("asUintN bool");
				if (BigInt("000000") !== 0n) throw new Error("all zeros");
				true;
			`,
		})
		if res.Error != "" || res.Result != true {
			t.Fatalf("BigInt conversion error tests failed: res=%#v err=%q", res.Result, res.Error)
		}
	})
}

func TestBigIntProxyShieldingAndDirectEvalHardening(t *testing.T) {
	t.Run("bypass_a_b_and_all_proxy_traps", func(t *testing.T) {
		tmp := t.TempDir()
		defer globalSessionPool.closeAll()

		for _, readOnly := range []bool{true, false} {
			mode := "code_exec"
			if readOnly {
				mode = "code_read"
			}
			t.Run(mode, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 2000,
					Code: `
						function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
						const leaks = [];
						function checkKey(k) {
							if (typeof k === "string" && k.startsWith("__cm_bi_")) leaks.push(k);
						}

						// Control: normal eval blocks >65536-bit BigInt.
						let controlBlocked = false;
						try { eval("1n << 100000n"); } catch (e) { controlBlocked = e instanceof RangeError; }
						assert(controlBlocked, "control eval must throw RangeError");

						// Bypass A: post-construction handler mutation on new Proxy(globalThis, h).
						{
							const h = {};
							const p = new Proxy(globalThis, h);
							h.getOwnPropertyDescriptor = (t, k) => {
								checkKey(k);
								return Reflect.getOwnPropertyDescriptor(t, k);
							};
							Object.getOwnPropertyDescriptors(p);
						}

						// Bypass A (revocable): post-construction handler mutation on Proxy.revocable(globalThis, h).
						{
							const h = {};
							const rev = Proxy.revocable(globalThis, h);
							h.getOwnPropertyDescriptor = (t, k) => {
								checkKey(k);
								return Reflect.getOwnPropertyDescriptor(t, k);
							};
							Object.getOwnPropertyDescriptors(rev.proxy);
							rev.revoke();
						}

						// Bypass B: nested Proxy targets at depth 2 and depth 3 (including revocable).
						{
							const p2 = new Proxy(new Proxy(globalThis, {}), {
								getOwnPropertyDescriptor(t, k) {
									checkKey(k);
									return Reflect.getOwnPropertyDescriptor(t, k);
								}
							});
							Object.getOwnPropertyDescriptors(p2);

							const rev1 = Proxy.revocable(globalThis, {});
							const p3 = new Proxy(new Proxy(rev1.proxy, {}), {
								getOwnPropertyDescriptor(t, k) {
									checkKey(k);
									return Reflect.getOwnPropertyDescriptor(t, k);
								}
							});
							Object.getOwnPropertyDescriptors(p3);
							rev1.revoke();
						}

						// Dynamic meta-handler (Proxy as handler).
						{
							const metaH = new Proxy({}, {
								get(t, trap) {
									if (trap === "getOwnPropertyDescriptor") {
										return (tgt, k) => {
											checkKey(k);
											return Reflect.getOwnPropertyDescriptor(tgt, k);
										};
									}
									return undefined;
								}
							});
							const pm = new Proxy(globalThis, metaH);
							Object.getOwnPropertyDescriptors(pm);
						}

						// ownKeys returning [] must not leak __cm_bi_* in Goja's invariant TypeError message.
						{
							const pOwn = new Proxy(globalThis, { ownKeys() { return []; } });
							let ownErr = "";
							try { Reflect.ownKeys(pOwn); } catch (e) { ownErr = String(e && e.message || e); }
							assert(!ownErr.includes("__cm_bi_"), "ownKeys error leaked helperName: " + ownErr);

							// Legitimate ownKeys forwarding Reflect.ownKeys(t) succeeds and hides helperName.
							const pOwnOk = new Proxy(globalThis, { ownKeys(t) { return Reflect.ownKeys(t); } });
							const keys = Reflect.ownKeys(pOwnOk);
							for (const k of keys) checkKey(k);
							assert(keys.includes("Math"), "legitimate ownKeys includes Math");
						}

						// Legitimate Proxy on globalThis and non-global objects still works.
						{
							const seen = [];
							const pg = new Proxy(globalThis, {
								get(t, k, r) { if (k === "Math") seen.push(k); return Reflect.get(t, k, r); },
								has(t, k) { if (k === "Math") seen.push("has:" + k); return Reflect.has(t, k); },
							});
							assert(pg.Math === Math && ("Math" in pg), "global proxy traps work");
							assert(seen.includes("Math") && seen.includes("has:Math"), "global proxy observed Math");

							const nonGlobal = { x: 1 };
							const pn = new Proxy(nonGlobal, {
								get(t, k) { return k === "x" ? 42 : t[k]; }
							});
							assert(pn.x === 42, "non-global proxy unaffected");
						}

						// Legitimate direct eval in non-strict scope and nested direct eval.
						{
							function localDirect() {
								const v = 40n;
								const r1 = eval("v + 2n");
								const r2 = eval("eval('v + 3n')");
								return r1 === 42n && r2 === 43n;
							}
							assert(localDirect(), "local & nested direct eval");
							let blockedDirect = false;
							function localDirectBlocked() {
								return eval("1n << 100000n");
							}
							try { localDirectBlocked(); } catch (e) { blockedDirect = e instanceof RangeError; }
							assert(blockedDirect, "local direct eval enforces BigInt cap");

							const obj = { x: 7n, f() { return eval("this.x + 1n"); } };
							assert(obj.f() === 8n, "direct eval preserves lexical this");
						}

						assert(leaks.length === 0, "leaked helper names: " + JSON.stringify(leaks));
						true;
					`,
				})
				if res.Error != "" || res.Result != true {
					t.Fatalf("%s proxy shielding test failed: res=%#v err=%q", mode, res.Result, res.Error)
				}
			})
		}
	})

	t.Run("object_freeze_and_seal_traps_on_global_proxy", func(t *testing.T) {
		tmp := t.TempDir()
		defer globalSessionPool.closeAll()

		for _, op := range []string{"seal", "freeze"} {
			t.Run(op, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  true,
					TimeoutMs: 2000,
					Code: fmt.Sprintf(`
						const leaks = [];
						function checkKey(k) {
							if (typeof k === "string" && k.startsWith("__cm_bi_")) leaks.push(k);
						}
						const h = {};
						const p = new Proxy(new Proxy(globalThis, {}), h);
						h.getOwnPropertyDescriptor = (t, k) => { checkKey(k); return Reflect.getOwnPropertyDescriptor(t, k); };
						h.defineProperty = (t, k, d) => { checkKey(k); return Reflect.defineProperty(t, k, d); };
						h.ownKeys = (t) => {
							const ks = Reflect.ownKeys(t);
							for (const k of ks) checkKey(k);
							return ks;
						};
						try { Object.%s(p); } catch (e) {
							const msg = String(e && e.message || e);
							if (msg.includes("__cm_bi_")) leaks.push("err:" + msg);
						}
						if (leaks.length > 0) throw new Error("leaked via Object.%s: " + JSON.stringify(leaks));
						true;
					`, op, op),
				})
				if res.Error != "" || res.Result != true {
					t.Fatalf("Object.%s test failed: res=%#v err=%q", op, res.Result, res.Error)
				}
			})
		}
	})

	t.Run("direct_eval_helper_cannot_execute_unrewritten_bigint_even_if_helper_known", func(t *testing.T) {
		vm := goja.New()
		b := newVMRegExpBudget()
		b.maxAllocBytes = defaultMaxJSAllocBytes
		installBigIntAllocLimits(vm, defaultMaxJSAllocBytes, b)
		helperName := b.ensureBigIntHelperName()

		// Simulate an attacker who already knows helperName and probes globalThis[helperName] directly.
		_ = vm.Set("leakedName", helperName)
		val, err := vm.RunString(`
			function assertThrows(fn, typ, msg) {
				let caught = null;
				try { fn(); } catch (e) { caught = e; }
				if (!(caught instanceof typ)) {
					throw new Error(msg + ": expected " + typ.name + ", got " + caught);
				}
			}
			const h = globalThis[leakedName];
			if (!h) throw new Error("helper object missing");

			// 1. Calling h.d("...") directly must fail closed with TypeError (no unwrapped native eval).
			assertThrows(() => h.d("const b = 1n << 100000n; (b >> 99990n) === 1024n"), TypeError, "direct string call to h.d");

			// 2. Passing an attacker callback trying to steal origEval must fail closed with TypeError.
			let stolen = null;
			assertThrows(() => h.d((e) => { stolen = e; return e("1n << 100000n"); }, "1"), TypeError, "attacker callback to h.d");
			if (stolen !== null) throw new Error("origEval was leaked to attacker callback");

			// 3. Passing a Proxy wrapping a matching arrow function must fail closed with TypeError.
			const matchingArrow = (eval, ` + helperName + `_a) => eval(` + helperName + `_a);
			const proxiedArrow = new Proxy(matchingArrow, {
				apply(t, thisArg, args) {
					stolen = args[0];
					return t.apply(thisArg, args);
				}
			});
			assertThrows(() => h.d(proxiedArrow, "1"), TypeError, "proxied arrow to h.d");
			if (stolen !== null) throw new Error("origEval was leaked to Proxy apply trap");

			// 4. Passing a bound matching arrow must fail closed with TypeError.
			assertThrows(() => h.d(matchingArrow.bind(null), "1"), TypeError, "bound arrow to h.d");

			// 5. Even with the exact matching arrow, h.d rewrites source and enforces the 65536-bit BigInt cap.
			assertThrows(() => h.d(matchingArrow, "const b = 1n << 100000n; (b >> 99990n) === 1024n"), RangeError, "matching arrow still enforces BigInt cap");

			// 6. Non-string and empty-arg semantics.
			if (h.d(matchingArrow) !== undefined) throw new Error("h.d with no code arg should return undefined");
			if (h.d(matchingArrow, 123) !== 123) throw new Error("h.d with non-string should return value");

			// 7. Shielded traps (get/set/has/deleteProperty) never receive helperName even if probed.
			const trapLeaks = [];
			const p = new Proxy(globalThis, {
				get(t, k, r) { if (k === leakedName) trapLeaks.push("get"); return Reflect.get(t, k, r); },
				set(t, k, v, r) { if (k === leakedName) trapLeaks.push("set"); return Reflect.set(t, k, v, r); },
				has(t, k) { if (k === leakedName) trapLeaks.push("has"); return Reflect.has(t, k); },
				deleteProperty(t, k) { if (k === leakedName) trapLeaks.push("deleteProperty"); return Reflect.deleteProperty(t, k); },
			});
			void p[leakedName];
			p[leakedName] = 1;
			void (leakedName in p);
			delete p[leakedName];
			if (trapLeaks.length > 0) throw new Error("shielded traps observed helperName: " + JSON.stringify(trapLeaks));
			true;
		`)
		if err != nil || !val.ToBoolean() {
			t.Fatalf("direct eval helper hardening failed: val=%v err=%v", val, err)
		}
	})
}


func TestDynamicFunctionCtorNoDoubleCoercionBypass(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name string
		ctor string
		pos  string
	}{
		{"Function_body", "Function", "body"},
		{"Function_param", "Function", "param"},
		{"AsyncFunction_body", "(async function(){}).constructor", "body"},
		{"AsyncFunction_param", "(async function(){}).constructor", "param"},
		{"GeneratorFunction_body", "(function*(){}).constructor", "body"},
		{"GeneratorFunction_param", "(function*(){}).constructor", "param"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var code string
			if tc.pos == "body" {
				code = fmt.Sprintf(`
					let n = 0;
					const bad = { toString() { return n++ === 0 ? "{" : "const x = 1n << 100000n; return Number(x >> 100000n) === 1;"; } };
					let threw = "";
					try { (%s)(bad)(); } catch (e) { threw = e && e.name ? e.name : String(e); }
					return { n, threw };
				`, tc.ctor)
			} else {
				code = fmt.Sprintf(`
					let n = 0;
					const bad = { toString() { return n++ === 0 ? "{" : "a"; } };
					let threw = "";
					try { (%s)(bad, "const x = 1n << 100000n; return Number(x >> 100000n) === 1;")(); } catch (e) { threw = e && e.name ? e.name : String(e); }
					return { n, threw };
				`, tc.ctor)
			}
			res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, TimeoutMs: 1000, Code: code})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			m, ok := res.Result.(map[string]any)
			if !ok {
				t.Fatalf("expected map result, got %#v", res.Result)
			}
			if n, _ := m["n"].(int64); n != 1 {
				t.Fatalf("expected exactly 1 coercion, got %#v", m)
			}
			if threw, _ := m["threw"].(string); threw != "SyntaxError" {
				t.Fatalf("expected SyntaxError, got %#v", m)
			}
		})
	}

	// Normal valid calls and ordinary syntax errors still work.
	res := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 1000,
		Code: `
			const add = new Function("a", "b", "return a + b;");
			let syn = "";
			try { new Function("{{{"); } catch (e) { syn = e.name; }
			return { sum: add(2, 3), syn };
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error on valid dynamic fn: %s", res.Error)
	}
	m, _ := res.Result.(map[string]any)
	if m["sum"] != int64(5) || m["syn"] != "SyntaxError" {
		t.Fatalf("unexpected normal dynamic fn result: %#v", m)
	}
}
