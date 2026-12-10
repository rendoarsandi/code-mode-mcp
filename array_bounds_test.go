package main

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dop251/goja"
)

func TestJSArrayLengthValidation(t *testing.T) {
	vm := goja.New()

	validCases := []struct {
		name string
		val  any
		want int
	}{
		{"zero", 0, 0},
		{"one", 1, 1},
		{"exact_max", maxJSArrayLen, maxJSArrayLen},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			obj := vm.NewObject()
			_ = obj.Set("length", tc.val)
			got := jsArrayLength(vm, obj, maxJSArrayLen, "test.fn")
			if got != tc.want {
				t.Fatalf("jsArrayLength(%v) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name string
		val  any
	}{
		{"sparse_uint32_max", uint32(4294967295)},
		{"oversized", maxJSArrayLen + 1},
		{"negative", -1},
		{"nan", math.NaN()},
		{"pos_inf", math.Inf(1)},
		{"neg_inf", math.Inf(-1)},
		{"fractional", 3.5},
		{"undefined", goja.Undefined()},
		{"null", goja.Null()},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			obj := vm.NewObject()
			_ = obj.Set("length", tc.val)
			var panicked any
			func() {
				defer func() {
					panicked = recover()
				}()
				_ = jsArrayLength(vm, obj, maxJSArrayLen, "test.fn")
			}()
			if panicked == nil {
				t.Fatalf("expected TypeError panic for length=%v, got none", tc.val)
			}
			errObj, ok := panicked.(*goja.Object)
			if !ok {
				t.Fatalf("expected *goja.Object TypeError panic for length=%v, got %T (%v)", tc.val, panicked, panicked)
			}
			if !strings.Contains(errObj.String(), "TypeError") {
				t.Fatalf("expected TypeError for length=%v, got %q", tc.val, errObj.String())
			}
		})
	}
}

func TestExtractStringSliceContextCanceled(t *testing.T) {
	vm := goja.New()
	arrVal, err := vm.RunString(`["a", "b", "c"]`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var panicked any
	func() {
		defer func() {
			panicked = recover()
		}()
		_ = extractStringSlice(vm, ctx, arrVal, "test.fn")
	}()
	if panicked == nil {
		t.Fatal("expected context cancellation panic, got none")
	}
	errObj, ok := panicked.(*goja.Object)
	if !ok || !strings.Contains(errObj.String(), "context canceled") {
		t.Fatalf("expected context canceled GoError, got %T (%v)", panicked, panicked)
	}
}

func TestCodeReadBoundedArrays(t *testing.T) {
	dir := t.TempDir()
	sample := "package sample\n\nfunc Alpha() int { return 1 }\nfunc Beta() int { return 2 }\n"
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(sample), 0644); err != nil {
		t.Fatal(err)
	}

	allowFalse := false

	rejectCases := []struct {
		name string
		code string
	}{
		{
			name: "fs.glob sparse array",
			code: `const a = []; a.length = 4294967295; fs.glob("*", { ignore: a });`,
		},
		{
			name: "fs.glob oversized array",
			code: `const a = new Array(10001); fs.glob("*", { ignore: a });`,
		},
		{
			name: "fs.grep sparse array",
			code: `const a = []; a.length = 4294967295; fs.grep("Alpha", { ignore: a });`,
		},
		{
			name: "fs.readSmart sparse array",
			code: `const a = []; a.length = 4294967295; fs.readSmart(a);`,
		},
		{
			name: "fs.readSmart oversized array",
			code: `const a = new Array(10001); fs.readSmart(a);`,
		},
		{
			name: "fs.readFn sparse array",
			code: `const a = []; a.length = 4294967295; fs.readFn("sample.go", a);`,
		},
		{
			name: "fs.readFn oversized array",
			code: `const a = new Array(10001); fs.readFn("sample.go", a);`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Code:       tc.code,
				Cwd:        dir,
				ReadOnly:   true,
				AllowShell: &allowFalse,
				TimeoutMs:  3000,
			})
			if res.Error == "" {
				t.Fatalf("expected TypeError for %s, got success: %+v", tc.name, res)
			}
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "exceeds maximum") {
				t.Fatalf("expected bounded TypeError for %s, got: %s", tc.name, res.Error)
			}
		})
	}

	// Valid bounded array calls in code_read continue to work.
	t.Run("valid code_read arrays", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `
				const files = fs.glob("*", { ignore: ["ignored.txt"] });
				const smart = fs.readSmart(["sample.go"]);
				const fns = fs.readFn("sample.go", ["Alpha", null, "Beta"]);
				return {
					filesLen: files.length,
					hasAlpha: smart.includes("Alpha"),
					fnsLen: fns.length,
					fn0: fns[0].found,
					fn2: fns[2].found,
				};
			`,
			Cwd:        dir,
			ReadOnly:   true,
			AllowShell: &allowFalse,
			TimeoutMs:  3000,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T (%#v)", res.Result, res.Result)
		}
		if m["filesLen"] != int64(1) || m["hasAlpha"] != true || m["fnsLen"] != int64(3) || m["fn0"] != true || m["fn2"] != true {
			t.Fatalf("unexpected result: %#v", m)
		}
	})
}

func TestCodeExecBoundedArraysAndRecursion(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}

	allowFalse := false
	allowTrue := true

	rejectCases := []struct {
		name       string
		allowShell bool
		code       string
		wantSubstr string
	}{
		{
			name:       "fs.edit sparse array",
			allowShell: false,
			code:       `const a = []; a.length = 4294967295; fs.edit("sample.txt", a);`,
			wantSubstr: "exceeds maximum",
		},
		{
			name:       "fs.edit oversized array",
			allowShell: false,
			code:       `const a = new Array(10001); fs.edit("sample.txt", a);`,
			wantSubstr: "exceeds maximum",
		},
		{
			name:       "sh.quote sparse array",
			allowShell: false,
			code:       `const a = []; a.length = 4294967295; sh.quote(a);`,
			wantSubstr: "exceeds maximum",
		},
		{
			name:       "sh.quote self-referential cyclic array",
			allowShell: false,
			code:       `const a = []; a.push(a); sh.quote(a);`,
			wantSubstr: "cyclic array reference",
		},
		{
			name:       "sh.quote mutually cyclic arrays",
			allowShell: false,
			code:       `const a = []; const b = [a]; a.push(b); sh.quote(a);`,
			wantSubstr: "cyclic array reference",
		},
		{
			name:       "sh.quote deeply nested array (depth 17)",
			allowShell: false,
			code:       `let a = "leaf"; for (let i = 0; i < 17; i++) a = [a]; sh.quote(a);`,
			wantSubstr: "nesting depth exceeds maximum",
		},
		{
			name:       "sh.quote exponential DAG blowup",
			allowShell: false,
			code:       `let a = ["x"]; for (let i = 0; i < 15; i++) a = [a, a]; sh.quote(a);`,
			wantSubstr: "exceed maximum",
		},
		{
			name:       "sh.$ sparse template array",
			allowShell: true,
			code:       `const a = []; a.length = 4294967295; sh.$(a);`,
			wantSubstr: "exceeds maximum",
		},
		{
			name:       "sh.$ cyclic interpolated array",
			allowShell: true,
			code:       `const a = []; a.push(a); sh.$` + "`echo ${a}`" + `;`,
			wantSubstr: "cyclic array reference",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			allow := &allowFalse
			if tc.allowShell {
				allow = &allowTrue
			}
			res := runCodeExec(ExecRequest{
				Code:       tc.code,
				Cwd:        dir,
				ReadOnly:   false,
				AllowShell: allow,
				TimeoutMs:  3000,
			})
			if res.Error == "" {
				t.Fatalf("expected error for %s, got success: %+v", tc.name, res)
			}
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantSubstr) {
				t.Fatalf("expected TypeError containing %q for %s, got: %s", tc.wantSubstr, tc.name, res.Error)
			}
		})
	}

	// Valid sh.quote edge cases: depth 16, shared non-cyclic sibling arrays (DAG), and valid sh.$ with sparse array within cap.
	t.Run("valid sh.quote depth 16 and shared siblings", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `
				let deep = "ok";
				for (let i = 0; i < 16; i++) deep = [deep];
				const shared = ["a", "b"];
				return {
					deep: sh.quote(deep),
					dag: sh.quote([shared, shared]),
				};
			`,
			Cwd:        dir,
			ReadOnly:   false,
			AllowShell: &allowFalse,
			TimeoutMs:  3000,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T (%#v)", res.Result, res.Result)
		}
		if m["deep"] != "'ok'" {
			t.Fatalf("deep = %q, want %q", m["deep"], "'ok'")
		}
		if m["dag"] != "'a' 'b' 'a' 'b'" {
			t.Fatalf("dag = %q, want %q", m["dag"], "'a' 'b' 'a' 'b'")
		}
	})

	t.Run("sh.$ small sparse array does not nil-panic", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:       `const a = []; a.length = 3; a[0] = "echo hi"; const r = sh.$(a); return r.stdout.trim();`,
			Cwd:        dir,
			ReadOnly:   false,
			AllowShell: &allowTrue,
			TimeoutMs:  3000,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if res.Result != "hi" {
			t.Fatalf("result = %#v, want %q", res.Result, "hi")
		}
	})

	t.Run("fs.grep ignores cyclic object in glob/pattern option without stack overflow", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `
				const cyc = {}; cyc.self = cyc;
				const h1 = fs.grep("hello", { glob: cyc, maxHits: 5 });
				const h2 = fs.grep("hello", { pattern: cyc, maxHits: 5 });
				return Array.isArray(h1) && Array.isArray(h2);
			`,
			Cwd:       dir,
			ReadOnly:  true,
			TimeoutMs: 3000,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if res.Result != true {
			t.Fatalf("result = %#v, want true", res.Result)
		}
	})
}
