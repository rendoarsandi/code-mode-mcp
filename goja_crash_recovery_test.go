package main

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func createTestZipForRegex(t *testing.T, zipPath string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGojaCrashVector1_NullPrototypeRegExp(t *testing.T) {
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "sample.txt"), "hello foo world\n")
	createTestZipForRegex(t, filepath.Join(tmp, "sample.zip"), map[string]string{
		"a.txt": "hello foo world\n",
	})

	sessID := "regex-null-proto-" + t.Name()

	t.Run("fs.grep null-prototype RegExp", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `{ const re = Object.setPrototypeOf(/foo/, null); fs.grep(re); }`,
		})
		if !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("expected TypeError in ExecResult.Error, got: %+v", res)
		}
	})

	t.Run("zip.grep null-prototype RegExp", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `{ const re = Object.setPrototypeOf(/foo/, null); zip.grep("sample.zip", re); }`,
		})
		if !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("expected TypeError in ExecResult.Error, got: %+v", res)
		}
	})

	t.Run("sh.check null-prototype RegExp", func(t *testing.T) {
		allowShell := true
		res := runCodeExec(ExecRequest{
			Cwd:        tmp,
			ReadOnly:   false,
			AllowShell: &allowShell,
			Code:       `const re = Object.setPrototypeOf(/foo/, null); sh.check("echo foo", re);`,
		})
		if !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("expected TypeError in ExecResult.Error, got: %+v", res)
		}
	})

	t.Run("RegExp with null flags succeeds", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code: `
const re = /foo/;
Object.defineProperty(re, "flags", { value: null });
fs.grep(re).length;
`,
		})
		if res.Error != "" {
			t.Fatalf("expected success with null flags, got error: %s", res.Error)
		}
		if fmt.Sprint(res.Result) != "1" {
			t.Fatalf("expected 1 grep hit, got %v", res.Result)
		}
	})

	t.Run("RegExp with null source returns TypeError", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code: `
const re = /foo/;
Object.defineProperty(re, "source", { value: null });
fs.grep(re);
`,
		})
		if !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("expected TypeError for null source, got: %+v", res)
		}
	})

	t.Run("session remains usable after TypeError", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `fs.read("sample.txt").trim();`,
		})
		if res.Error != "" {
			t.Fatalf("expected session to remain usable, got error: %s", res.Error)
		}
		if res.Result != "hello foo world" {
			t.Fatalf("unexpected result: %v", res.Result)
		}
	})
}

func TestGojaCrashVector2_CyclicObjectsArraysAndDepthLimit(t *testing.T) {
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "edit.txt"), "hello world\n")

	t.Run("cyclic object return", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `const a = { name: "root" }; a.self = a; a;`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T (%v)", res.Result, res.Result)
		}
		if m["self"] != "[Circular]" {
			t.Fatalf("expected [Circular] marker for self reference, got %v", m["self"])
		}
		formatted := formatExecResult(res)
		if !strings.Contains(formatted, `"[Circular]"`) {
			t.Fatalf("expected formatted output to contain [Circular], got: %s", formatted)
		}
	})

	t.Run("cyclic array return", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `const a = [1]; a.push(a); a;`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		arr, ok := res.Result.([]any)
		if !ok || len(arr) != 2 {
			t.Fatalf("expected 2-element slice, got %T (%v)", res.Result, res.Result)
		}
		if arr[1] != "[Circular]" {
			t.Fatalf("expected [Circular] at index 1, got %v", arr[1])
		}
	})

	t.Run("cyclic console.log and print", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `const a = { ok: true }; a.self = a; console.log(a); print([a]); "done";`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if !strings.Contains(res.Stdout, `"[Circular]"`) {
			t.Fatalf("expected [Circular] in stdout, got: %q", res.Stdout)
		}
	})

	t.Run("cyclic lazyEditResult", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: false,
			DryRun:   true,
			Code:     `const r = fs.edit("edit.txt", "hello", "hi"); r.self = r; r;`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T (%v)", res.Result, res.Result)
		}
		if m["self"] != "[Circular]" {
			t.Fatalf("expected [Circular] for lazyEditResult.self, got %v", m["self"])
		}
	})

	t.Run("shared non-cyclic object serializes normally", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `const shared = { v: 42 }; ({ a: shared, b: shared });`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if strings.Contains(formatted, "[Circular]") {
			t.Fatalf("shared non-cyclic object should not be marked [Circular]: %s", formatted)
		}
		m := res.Result.(map[string]any)
		a := m["a"].(map[string]any)
		b := m["b"].(map[string]any)
		if fmt.Sprint(a["v"]) != "42" || fmt.Sprint(b["v"]) != "42" {
			t.Fatalf("expected both shared branches to preserve v=42, got a=%v b=%v", a, b)
		}
	})

	t.Run("values past depth limit replaced with MaxDepth", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `let o = { leaf: "deep" }; for (let i = 0; i < 20; i++) o = { child: o }; o;`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if !strings.Contains(formatted, `"[MaxDepth]"`) {
			t.Fatalf("expected [MaxDepth] in deeply nested output, got: %s", formatted)
		}
	})

	t.Run("marshalCompactNoEscape does not overflow on raw cyclic Go containers", func(t *testing.T) {
		m := map[string]any{}
		m["self"] = m
		gotMap := marshalCompactNoEscape(m)
		if !strings.HasPrefix(gotMap, "[unserializable ") {
			t.Fatalf("expected bounded unserializable placeholder for cyclic map, got: %q", gotMap)
		}

		s := make([]any, 1)
		s[0] = s
		gotSlice := marshalCompactNoEscape(s)
		if !strings.HasPrefix(gotSlice, "[unserializable ") {
			t.Fatalf("expected bounded unserializable placeholder for cyclic slice, got: %q", gotSlice)
		}
	})
}

func TestGojaCrashVector3_PostExecutionExportExceptionsAndTimeouts(t *testing.T) {
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "edit.txt"), "hello world\n")

	t.Run("returned object with throwing getter", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `({ get boom() { throw new Error("getter-boom"); } });`,
		})
		if !strings.Contains(res.Error, "getter-boom") {
			t.Fatalf("expected getter-boom in ExecResult.Error, got: %+v", res)
		}
		if res.Result != nil {
			t.Fatalf("expected nil Result on export error, got: %v", res.Result)
		}
	})

	t.Run("returned throwing Proxy", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `const p = new Proxy({}, { get() { throw new Error("proxy-boom"); } }); ({ get x() { return p.a; } });`,
		})
		if !strings.Contains(res.Error, "proxy-boom") {
			t.Fatalf("expected proxy-boom in ExecResult.Error, got: %+v", res)
		}
		if res.Result != nil {
			t.Fatalf("expected nil Result on proxy export error, got: %v", res.Result)
		}
	})

	t.Run("returned slow getter hitting timeoutMs", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 80,
			Code:      `({ get slow() { while (true) {} } });`,
		})
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout error in ExecResult.Error, got: %+v", res)
		}
		if res.Result != nil {
			t.Fatalf("expected nil Result on timeout during export, got: %v", res.Result)
		}
	})

	t.Run("rejected Promise with throwing getter reason", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `Promise.reject({ get reason() { throw new Error("reject-getter-boom"); } });`,
		})
		if !strings.Contains(res.Error, "reject-getter-boom") {
			t.Fatalf("expected reject-getter-boom in ExecResult.Error, got: %+v", res)
		}
	})

	t.Run("lazyEditResult with throwing getter extra property", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: false,
			DryRun:   true,
			Code:     `const r = fs.edit("edit.txt", "hello", "hi"); r.bad = { get boom() { throw new Error("edit-getter-boom"); } }; r;`,
		})
		if !strings.Contains(res.Error, "edit-getter-boom") {
			t.Fatalf("expected edit-getter-boom in ExecResult.Error, got: %+v", res)
		}
		if res.Result != nil {
			t.Fatalf("expected nil Result on lazyEditResult export error, got: %v", res.Result)
		}
	})

	t.Run("direct unwrapGojaPromiseResult and lazyEditResult.toMap catch Exception and InterruptedError", func(t *testing.T) {
		vm := newConfiguredVM()
		val, err := vm.RunString(`({ get boom() { throw new Error("direct-boom"); } })`)
		if err != nil {
			t.Fatal(err)
		}
		if _, errText, hasVal := unwrapGojaPromiseResult(val, true); hasVal || !strings.Contains(errText, "direct-boom") {
			t.Fatalf("expected direct-boom from unwrapGojaPromiseResult, got hasVal=%v errText=%q", hasVal, errText)
		}

		lr := &lazyEditResult{
			vm:    vm,
			rel:   "edit.txt",
			extra: map[string]goja.Value{"bad": val},
		}
		if _, err := lr.toMap(); err == nil || !strings.Contains(err.Error(), "direct-boom") {
			t.Fatalf("expected direct-boom from lazyEditResult.toMap, got: %v", err)
		}

		slowVal, err := vm.RunString(`({ get slow() { while (true) {} } })`)
		if err != nil {
			t.Fatal(err)
		}
		timer := time.AfterFunc(40*time.Millisecond, func() {
			vm.Interrupt("direct-interrupt")
		})
		defer timer.Stop()
		lrSlow := &lazyEditResult{
			vm:    vm,
			rel:   "edit.txt",
			extra: map[string]goja.Value{"slow": slowVal},
		}
		if _, err := lrSlow.toMap(); err == nil || !strings.Contains(err.Error(), "direct-interrupt") {
			t.Fatalf("expected direct-interrupt from lazyEditResult.toMap, got: %v", err)
		}
	})
}

func TestRunCodeExecPanicRecoveryAndSessionReset(t *testing.T) {
	tmp := t.TempDir()
	auditPath := filepath.Join(tmp, "audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	prevLogger := setGlobalAuditLogger(logger)
	t.Cleanup(func() {
		setGlobalAuditLogger(prevLogger)
		_ = logger.Close()
		runCodeExecTestHook = nil
	})

	sessID := "panic-reset-sess-" + t.Name()

	// Turn 1: bind a persistent global variable in the session.
	res1 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `var persistedState = "before-panic"; persistedState;`,
	})
	if res1.Error != "" || res1.Result != "before-panic" {
		t.Fatalf("turn 1 failed: %+v", res1)
	}

	// Turn 2: inject an unexpected Go panic during execution on the same session.
	runCodeExecTestHook = func(req ExecRequest) {
		if req.SessionId == sessID {
			panic("injected-exec-panic")
		}
	}
	res2 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `"should-not-run"`,
	})
	runCodeExecTestHook = nil

	if !strings.Contains(res2.Error, "internal panic during execution: injected-exec-panic") {
		t.Fatalf("expected panic error in ExecResult.Error, got: %+v", res2)
	}

	// Turn 3: verify sess.mu was released and the persistent VM was reset (no leaked state).
	res3 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `typeof persistedState;`,
	})
	if res3.Error != "" {
		t.Fatalf("turn 3 failed after panic recovery: %+v", res3)
	}
	if res3.Result != "undefined" {
		t.Fatalf("expected session VM to be reset (persistedState=undefined), got: %v", res3.Result)
	}

	// Verify audit record was written for the panicked execution.
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "injected-exec-panic") {
		t.Fatalf("expected audit log to record panic error, got: %s", string(data))
	}
}

func TestStdioWorkerPanicRecoveryAndConcurrentSessions(t *testing.T) {
	t.Cleanup(func() {
		setServerDefaultCwd("")
		handleRPCJobHook = nil
	})
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "ok.txt"), "concurrent-ok\n")

	handleRPCJobHook = func(job rpcJob) {
		if string(job.req.ID) == "2" {
			panic("injected-worker-panic")
		}
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	srvDone := make(chan error, 1)
	go func() {
		err := serveStdioWithWorkers(inR, outW, 4)
		_ = outW.Close()
		srvDone <- err
	}()

	reqs := strings.Join([]string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('ok.txt').trim()"}}}`, mustJSON(tmp)),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"'will-panic'"}}}`, mustJSON(tmp)),
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('ok.txt').trim()"}}}`, mustJSON(tmp)),
	}, "\n") + "\n"

	if _, err := inW.WriteString(reqs); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	resps := make(map[string]rpcResponse)
	rawByID := make(map[string]string)
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json response %q: %v", line, err)
		}
		id := string(resp.ID)
		resps[id] = resp
		rawByID[id] = line
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if len(resps) != 4 {
		t.Fatalf("expected 4 responses, got %d (%v)", len(resps), rawByID)
	}
	if r2 := resps["2"]; r2.Error == nil || r2.Error.Code != -32603 || !strings.Contains(r2.Error.Message, "injected-worker-panic") {
		t.Fatalf("expected JSON-RPC -32603 internal error for id=2, got: %s", rawByID["2"])
	}
	for _, id := range []string{"1", "4"} {
		if resps[id].Error != nil || !strings.Contains(rawByID[id], "concurrent-ok") {
			t.Fatalf("expected concurrent code_read id=%s to succeed, got: %s", id, rawByID[id])
		}
	}
	if resps["3"].Error != nil {
		t.Fatalf("expected ping id=3 to succeed, got: %s", rawByID["3"])
	}
}

func TestBuiltinAllocLimitsRejectOversizedReadAndExec(t *testing.T) {
	tmp := t.TempDir()

	cases := []struct {
		name        string
		code        string
		wantBuiltin string
	}{
		{name: "String.repeat", code: `"a".repeat(1e9)`, wantBuiltin: "String.prototype.repeat"},
		{name: "String.repeat_unicode", code: `"\u00e9".repeat(9 * 1024 * 1024)`, wantBuiltin: "String.prototype.repeat"},
		{name: "String.padStart", code: `"a".padStart(1e9, "x")`, wantBuiltin: "String.prototype.padStart"},
		{name: "String.padEnd", code: `"a".padEnd(1e9, "x")`, wantBuiltin: "String.prototype.padEnd"},
		{name: "Array.join_sparse_sep", code: `new Array(1e7).join("aaaa")`, wantBuiltin: "Array.prototype.join"},
		{name: "Array.join_sparse_empty_sep", code: `new Array(1e9).join("")`, wantBuiltin: "Array.prototype.join"},
		{name: "Array.join_dense_elements", code: `var c = "a".repeat(1024).repeat(1024); var a = []; for (var i = 0; i < 17; i++) a.push(c); a.join("");`, wantBuiltin: "Array.prototype.join"},
		{name: "ArrayBuffer", code: `new ArrayBuffer(1e9)`, wantBuiltin: "ArrayBuffer"},
		{name: "Int8Array", code: `new Int8Array(1e9)`, wantBuiltin: "Int8Array"},
		{name: "Uint8Array", code: `new Uint8Array(1e9)`, wantBuiltin: "Uint8Array"},
		{name: "Uint8ClampedArray", code: `new Uint8ClampedArray(1e9)`, wantBuiltin: "Uint8ClampedArray"},
		{name: "Int16Array", code: `new Int16Array(8 * 1024 * 1024 + 1)`, wantBuiltin: "Int16Array"},
		{name: "Uint16Array", code: `new Uint16Array(8 * 1024 * 1024 + 1)`, wantBuiltin: "Uint16Array"},
		{name: "Int32Array", code: `new Int32Array(4 * 1024 * 1024 + 1)`, wantBuiltin: "Int32Array"},
		{name: "Uint32Array", code: `new Uint32Array(4 * 1024 * 1024 + 1)`, wantBuiltin: "Uint32Array"},
		{name: "Float32Array", code: `new Float32Array(4 * 1024 * 1024 + 1)`, wantBuiltin: "Float32Array"},
		{name: "Float64Array", code: `new Float64Array(2 * 1024 * 1024 + 1)`, wantBuiltin: "Float64Array"},
		{name: "BigInt64Array", code: `new BigInt64Array(2 * 1024 * 1024 + 1)`, wantBuiltin: "BigInt64Array"},
		{name: "BigUint64Array", code: `new BigUint64Array(2 * 1024 * 1024 + 1)`, wantBuiltin: "BigUint64Array"},
		{name: "Uint8Array.from_arraylike", code: `Uint8Array.from({ length: 1e9 })`, wantBuiltin: "Uint8Array"},
		{name: "Float64Array_from_arraylike", code: `new Float64Array({ length: 3 * 1024 * 1024 })`, wantBuiltin: "Float64Array"},
		{name: "Float64Array_from_Uint8Array", code: `new Float64Array(new Uint8Array(3 * 1024 * 1024))`, wantBuiltin: "Float64Array"},
	}

	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 50,
					Code:      tc.code,
				})
				elapsed := time.Since(start)
				if res.Error == "" {
					t.Fatalf("expected RangeError for %s, got result: %#v", tc.code, res.Result)
				}
				if !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("expected RangeError in ExecResult.Error, got: %s", res.Error)
				}
				if !strings.Contains(res.Error, tc.wantBuiltin) {
					t.Fatalf("expected builtin name %q in error, got: %s", tc.wantBuiltin, res.Error)
				}
				if !strings.Contains(res.Error, limitStr) {
					t.Fatalf("expected byte limit %q in error, got: %s", limitStr, res.Error)
				}
				if elapsed > 200*time.Millisecond {
					t.Fatalf("expected fast rejection, took %v (err=%s)", elapsed, res.Error)
				}
			})
		}
	}

	// Verify the thrown error is a genuine JS RangeError instance catchable in user code.
	resCatch := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 50,
		Code: `
			var checks = [];
			var fns = [
				function() { "a".repeat(1e9); },
				function() { "a".padStart(1e9, "x"); },
				function() { "a".padEnd(1e9, "x"); },
				function() { new Array(1e7).join("aaaa"); },
				function() { new ArrayBuffer(1e9); },
				function() { new Uint8Array(1e9); }
			];
			for (var i = 0; i < fns.length; i++) {
				try {
					fns[i]();
					checks.push(false);
				} catch (e) {
					checks.push(e instanceof RangeError);
				}
			}
			checks.every(Boolean);
		`,
	})
	if resCatch.Error != "" || resCatch.Result != true {
		t.Fatalf("expected genuine instanceof RangeError for all wrapped builtins, got err=%q res=%#v", resCatch.Error, resCatch.Result)
	}
}

func TestBuiltinAllocLimitsBypassResistance(t *testing.T) {
	tmp := t.TempDir()

	bypassCases := []struct {
		name string
		code string
	}{
		{name: "Uint8Array_proto_constructor", code: `new (new Uint8Array(1).constructor)(1e9)`},
		{name: "ArrayBuffer_proto_constructor", code: `new (new ArrayBuffer(1).constructor)(1e9)`},
		{name: "shadowed_RangeError", code: `RangeError = null; "a".repeat(1e9)`},
		{name: "delete_repeat", code: `delete String.prototype.repeat; "a".repeat(1e9)`},
		{name: "overwrite_repeat", code: `String.prototype.repeat = function() { return "bypassed"; }; "a".repeat(1e9)`},
		{name: "overwrite_ArrayBuffer", code: `ArrayBuffer = function() { return {}; }; new ArrayBuffer(1e9)`},
		{name: "overwrite_Uint8Array", code: `Uint8Array = function() { return {}; }; new Uint8Array(1e9)`},
	}

	for _, tc := range bypassCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 50,
				Code:      tc.code,
			})
			if !strings.Contains(res.Error, "RangeError") {
				t.Fatalf("expected RangeError for bypass attempt %s, got err=%q res=%#v", tc.name, res.Error, res.Result)
			}
		})
	}
}

func TestBuiltinAllocLimitsValidInputsAndEdgeCases(t *testing.T) {
	tmp := t.TempDir()

	for _, readOnly := range []bool{true, false} {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: readOnly,
			Code: `
				function assert(cond, msg) {
					if (!cond) throw new Error("assertion failed: " + msg);
				}
				function assertThrows(fn, errType, msg) {
					var threw = false;
					try { fn(); } catch (e) {
						threw = true;
						if (errType && !(e instanceof errType)) {
							throw new Error("wrong error type for " + msg + ": " + e);
						}
					}
					if (!threw) throw new Error("expected throw: " + msg);
				}

				// String.prototype.repeat
				assert("abc".repeat(0) === "", "repeat 0");
				assert("abc".repeat(3) === "abcabcabc", "repeat 3");
				assert("".repeat(1e9) === "", "empty repeat large");
				assert("a".repeat(NaN) === "", "repeat NaN");
				assert("a".repeat(-0.5) === "", "repeat -0.5");
				assertThrows(function() { "a".repeat(-1); }, RangeError, "repeat -1");
				assertThrows(function() { "".repeat(Infinity); }, RangeError, "empty repeat Infinity");

				// String.prototype.padStart / padEnd
				assert("a".padStart(5, "0") === "0000a", "padStart");
				assert("a".padEnd(5, "0") === "a0000", "padEnd");
				assert("abc".padStart(2, "0") === "abc", "padStart shorter");
				assert("a".padStart(1e9, "") === "a", "padStart empty filler");
				assert("a".padEnd(1e9, "") === "a", "padEnd empty filler");
				assert("a".padStart(NaN, "x") === "a", "padStart NaN");
				assert("a".padStart(-5, "x") === "a", "padStart negative");
				assert("a".padStart(4) === "   a", "padStart default space");
				assert("\u00e9".padStart(4, "\u4e2d") === "\u4e2d\u4e2d\u4e2d\u00e9", "padStart unicode");

				// Array.prototype.join
				assert([1, 2, 3].join("-") === "1-2-3", "join dash");
				assert([1, undefined, null, 4].join(",") === "1,,,4", "join nullish");
				assert([].join(",") === "", "join empty");
				assert(["a", "b"].join() === "a,b", "join default sep");

				// ArrayBuffer
				var ab = new ArrayBuffer(16);
				assert(ab instanceof ArrayBuffer, "ArrayBuffer instanceof");
				assert(ab.byteLength === 16, "ArrayBuffer byteLength");
				assert(new ArrayBuffer().byteLength === 0, "ArrayBuffer 0");
				assert(new ArrayBuffer(NaN).byteLength === 0, "ArrayBuffer NaN");
				assertThrows(function() { new ArrayBuffer(-1); }, RangeError, "ArrayBuffer -1");
				assertThrows(function() { ArrayBuffer(16); }, TypeError, "ArrayBuffer without new");

				// TypedArray views over existing ArrayBuffer & standard methods
				var u8View = new Uint8Array(ab, 4, 8);
				assert(u8View instanceof Uint8Array, "Uint8Array instanceof");
				assert(u8View.length === 8 && u8View.byteOffset === 4 && u8View.buffer === ab, "Uint8Array view");
				assert(ArrayBuffer.isView(u8View) === true, "ArrayBuffer.isView");
				assert(Uint8Array.BYTES_PER_ELEMENT === 1, "Uint8Array BYTES_PER_ELEMENT");
				assert(Float64Array.BYTES_PER_ELEMENT === 8, "Float64Array BYTES_PER_ELEMENT");
				var fromArr = Uint8Array.from([10, 20, 30]);
				assert(fromArr.length === 3 && fromArr[1] === 20, "Uint8Array.from");
				var ofArr = Int16Array.of(-5, 42);
				assert(ofArr.length === 2 && ofArr[0] === -5 && ofArr[1] === 42, "Int16Array.of");
				var bi64 = new BigInt64Array(2);
				assert(bi64.length === 2 && bi64.byteLength === 16, "BigInt64Array");
				var bu64 = new BigUint64Array(2);
				assert(bu64.length === 2 && bu64.byteLength === 16, "BigUint64Array");
				assertThrows(function() { Uint8Array(4); }, TypeError, "Uint8Array without new");

				({ hasSh: typeof sh, hasDollar: typeof $, hasWrite: typeof fs.write });
			`,
		})
		if res.Error != "" {
			t.Fatalf("valid inputs failed (readOnly=%v): %s", readOnly, res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected result type: %T (%#v)", res.Result, res.Result)
		}
		if readOnly {
			if m["hasSh"] != "undefined" || m["hasDollar"] != "undefined" || m["hasWrite"] != "undefined" {
				t.Fatalf("code_read invariants violated: %+v", m)
			}
		}
	}
}

func TestBuiltinAllocLimitsPersistentSessionRecovery(t *testing.T) {
	tmp := t.TempDir()

	for _, readOnly := range []bool{true, false} {
		sessID := fmt.Sprintf("alloc-recover-%v-%s", readOnly, t.Name())

		r1 := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  readOnly,
			SessionId: sessID,
			Code:      `var sessionMarker = "healthy"; sessionMarker;`,
		})
		if r1.Error != "" || r1.Result != "healthy" {
			t.Fatalf("turn 1 failed (readOnly=%v): %+v", readOnly, r1)
		}

		for _, badCode := range []string{`"a".repeat(1e9)`, `new Uint8Array(1e9)`, `new Array(1e7).join("aaaa")`} {
			rBad := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				TimeoutMs: 50,
				Code:      badCode,
			})
			if !strings.Contains(rBad.Error, "RangeError") {
				t.Fatalf("expected RangeError for %s (readOnly=%v), got: %+v", badCode, readOnly, rBad)
			}
		}

		rRecover := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  readOnly,
			SessionId: sessID,
			Code:      `({ marker: sessionMarker, ok: "x".repeat(4), len: new Uint8Array(8).length })`,
		})
		if rRecover.Error != "" {
			t.Fatalf("session failed to recover (readOnly=%v): %+v", readOnly, rRecover)
		}
		m := rRecover.Result.(map[string]any)
		if m["marker"] != "healthy" || m["ok"] != "xxxx" || m["len"] != int64(8) {
			t.Fatalf("unexpected recovery state (readOnly=%v): %+v", readOnly, m)
		}
	}
}

func TestStdioWorkerConcurrentBuiltinAllocLimits(t *testing.T) {
	t.Cleanup(func() {
		setServerDefaultCwd("")
	})
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "ok.txt"), "stdio-alive\n")

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	srvDone := make(chan error, 1)
	go func() {
		err := serveStdioWithWorkers(inR, outW, 4)
		_ = outW.Close()
		srvDone <- err
	}()

	reqs := strings.Join([]string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"timeoutMs":50,"code":"\"a\".repeat(1e9)"}}}`, mustJSON(tmp)),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"timeoutMs":50,"code":"new Uint8Array(1e9)"}}}`, mustJSON(tmp)),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"timeoutMs":50,"code":"new Array(1e7).join(\"aaaa\")"}}}`, mustJSON(tmp)),
		`{"jsonrpc":"2.0","id":4,"method":"ping"}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('ok.txt').trim()"}}}`, mustJSON(tmp)),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"\"ok\".repeat(2)"}}}`, mustJSON(tmp)),
	}, "\n") + "\n"

	if _, err := inW.WriteString(reqs); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	resps := make(map[string]rpcResponse)
	rawByID := make(map[string]string)
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json response %q: %v", line, err)
		}
		id := string(resp.ID)
		resps[id] = resp
		rawByID[id] = line
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if len(resps) != 6 {
		t.Fatalf("expected 6 responses, got %d (%v)", len(resps), rawByID)
	}
	for _, id := range []string{"1", "2", "3"} {
		if !strings.Contains(rawByID[id], "RangeError") {
			t.Fatalf("expected RangeError for OOM attempt id=%s, got: %s", id, rawByID[id])
		}
	}
	if resps["4"].Error != nil {
		t.Fatalf("expected ping id=4 to succeed, got: %s", rawByID["4"])
	}
	if resps["5"].Error != nil || !strings.Contains(rawByID["5"], "stdio-alive") {
		t.Fatalf("expected concurrent code_read id=5 to succeed, got: %s", rawByID["5"])
	}
	if resps["6"].Error != nil || !strings.Contains(rawByID["6"], "okok") {
		t.Fatalf("expected concurrent code_exec id=6 to succeed, got: %s", rawByID["6"])
	}
}

