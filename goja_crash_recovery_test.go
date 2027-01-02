package main

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

func TestGojaRegExpGuard_BacktrackingTimeout(t *testing.T) {
	tmp := t.TempDir()

	t.Run("literal test aborts within 250ms under 50ms timeoutMs", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code:      `/(a+)+\1$/.test("a".repeat(30) + "!")`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected execution timeout error, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected backtracking regex to abort within 250ms, took %v", elapsed)
		}
	})

	entryPoints := []struct {
		name string
		code string
	}{
		{
			name: "new RegExp test",
			code: `new RegExp("(a+)+\\1$").test("a".repeat(30) + "!")`,
		},
		{
			name: "RegExp.prototype.exec",
			code: `/(a+)+\1$/.exec("a".repeat(30) + "!")`,
		},
		{
			name: "String.prototype.match regex",
			code: `("a".repeat(30) + "!").match(/(a+)+\1$/)`,
		},
		{
			name: "String.prototype.match global regex",
			code: `("a".repeat(30) + "!").match(/(a+)+\1$/g)`,
		},
		{
			name: "String.prototype.match string pattern",
			code: `("a".repeat(30) + "!").match("(a+)+\\1$")`,
		},
		{
			name: "String.prototype.matchAll regex",
			code: `[...("a".repeat(30) + "!").matchAll(/(a+)+\1$/g)]`,
		},
		{
			name: "String.prototype.matchAll string pattern",
			code: `[...("a".repeat(30) + "!").matchAll("(a+)+\\1$")]`,
		},
		{
			name: "String.prototype.replace",
			code: `("a".repeat(30) + "!").replace(/(a+)+\1$/, "x")`,
		},
		{
			name: "String.prototype.replaceAll",
			code: `("a".repeat(30) + "!").replaceAll(/(a+)+\1$/g, "x")`,
		},
		{
			name: "String.prototype.search regex",
			code: `("a".repeat(30) + "!").search(/(a+)+\1$/)`,
		},
		{
			name: "String.prototype.search string pattern",
			code: `("a".repeat(30) + "!").search("(a+)+\\1$")`,
		},
		{
			name: "String.prototype.split",
			code: `("a".repeat(30) + "!").split(/(a+)+\1$/)`,
		},
		{
			name: "RE2-syntax pattern with non-zero lastIndex",
			code: `const re = /(a+)+$/g; re.lastIndex = 1; re.test("a".repeat(30) + "!");`,
		},
		{
			name: "uncatchable by try/catch",
			code: `try { /(a+)+\1$/.test("a".repeat(30) + "!"); "swallowed"; } catch (e) { "caught:" + e; }`,
		},
	}

	for _, tc := range entryPoints {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 50,
				Code:      tc.code,
			})
			elapsed := time.Since(start)
			if !strings.Contains(res.Error, "execution timeout exceeded") {
				t.Fatalf("expected execution timeout error for %s, got: %+v", tc.name, res)
			}
			if elapsed > 250*time.Millisecond {
				t.Fatalf("expected %s to abort within 250ms, took %v", tc.name, elapsed)
			}
		})
	}
}

func TestGojaRegExpGuard_TamperingAndNullPrototype(t *testing.T) {
	tmp := t.TempDir()

	t.Run("shadowed source and flags cannot bypass deadline", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
const re = /(a+)+\1$/;
Object.defineProperty(re, "source", { value: "a" });
Object.defineProperty(re, "flags", { value: "" });
re.test("a".repeat(30) + "!");
`,
		})
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout error despite shadowed source/flags, got: %+v", res)
		}
		if time.Since(start) > 250*time.Millisecond {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
	})

	t.Run("null-prototype RegExp called via prototype methods enforces deadline", func(t *testing.T) {
		cases := []struct {
			name string
			code string
		}{
			{
				name: "test.call",
				code: `const re = Object.setPrototypeOf(/(a+)+\1$/, null); RegExp.prototype.test.call(re, "a".repeat(30) + "!");`,
			},
			{
				name: "exec.call",
				code: `const re = Object.setPrototypeOf(/(a+)+\1$/, null); RegExp.prototype.exec.call(re, "a".repeat(30) + "!");`,
			},
			{
				name: "Symbol.matchAll.call",
				code: `const re = Object.setPrototypeOf(/(a+)+\1$/g, null); [...RegExp.prototype[Symbol.matchAll].call(re, "a".repeat(30) + "!")];`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  true,
					TimeoutMs: 50,
					Code:      tc.code,
				})
				if !strings.Contains(res.Error, "execution timeout exceeded") {
					t.Fatalf("expected timeout error for %s, got: %+v", tc.name, res)
				}
				if time.Since(start) > 250*time.Millisecond {
					t.Fatalf("%s took too long: %v", tc.name, time.Since(start))
				}
			})
		}
	})

	t.Run("deleted or nulled RegExp.prototype.exec does not crash or bypass deadline", func(t *testing.T) {
		// test and matchAll fall back to guarded builtin exec and must still enforce timeout.
		for _, tc := range []struct {
			name string
			code string
		}{
			{
				name: "test with null exec",
				code: `RegExp.prototype.exec = null; /(a+)+\1$/.test("a".repeat(30) + "!");`,
			},
			{
				name: "matchAll with null exec",
				code: `RegExp.prototype.exec = null; [...("a".repeat(30) + "!").matchAll(/(a+)+\1$/g)];`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  true,
					TimeoutMs: 50,
					Code:      tc.code,
				})
				if !strings.Contains(res.Error, "execution timeout exceeded") {
					t.Fatalf("expected timeout error for %s, got: %+v", tc.name, res)
				}
				if time.Since(start) > 250*time.Millisecond {
					t.Fatalf("%s took too long: %v", tc.name, time.Since(start))
				}
			})
		}

		// match, search, replace, split must throw TypeError (not nil-deref panic) when exec is null.
		for _, tc := range []struct {
			name string
			code string
		}{
			{name: "match", code: `RegExp.prototype.exec = null; "abc".match(/a/);`},
			{name: "search", code: `RegExp.prototype.exec = null; "abc".search(/a/);`},
			{name: "replace", code: `RegExp.prototype.exec = null; "abc".replace(/a/, "b");`},
			{name: "split", code: `RegExp.prototype.exec = null; "abc".split(/b/);`},
		} {
			t.Run(tc.name+" with null exec throws TypeError", func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:      tmp,
					ReadOnly: true,
					Code:     tc.code,
				})
				if !strings.Contains(res.Error, "TypeError") {
					t.Fatalf("expected TypeError for %s with null exec, got: %+v", tc.name, res)
				}
				if strings.Contains(res.Error, "internal panic") {
					t.Fatalf("unexpected internal panic for %s: %+v", tc.name, res)
				}
			})
		}
	})

	t.Run("Symbol.match override cannot bypass deadline", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
const re = /(a+)+\1$/;
const origMatch = RegExp.prototype[Symbol.match];
re[Symbol.match] = function(s) { return origMatch.call(this, s); };
("a".repeat(30) + "!").match(re);
`,
		})
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout error with Symbol.match override, got: %+v", res)
		}
		if time.Since(start) > 250*time.Millisecond {
			t.Fatalf("Symbol.match override took too long: %v", time.Since(start))
		}
	})
}

func TestGojaRegExpGuard_NormalSemanticsAndSessionRecovery(t *testing.T) {
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "note.txt"), "hello world\n")

	t.Run("lookahead lookbehind backreference captures and lastIndex", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code: `
const out = {};

// Positive & negative lookahead
const la = /foo(?=bar)/;
const laMatch = la.exec("foobaz foobar");
out.la = { val: laMatch[0], index: laMatch.index, input: laMatch.input };

const nla = /foo(?!bar)/;
const nlaMatch = nla.exec("foobar foobaz");
out.nla = { val: nlaMatch[0], index: nlaMatch.index };

// Positive & negative lookbehind
const lb = /(?<=\$)\d+/g;
const lbHits = [];
let m;
while ((m = lb.exec("price $10 and €20 and $35")) !== null) {
	lbHits.push({ val: m[0], index: m.index, lastIndex: lb.lastIndex });
}
out.lb = lbHits;
out.lbReset = lb.lastIndex;

const nlb = /(?<!un)happy/;
out.nlb = nlb.exec("unhappy happy").index;

// Backreference with optional unmatched group
const br = /(\w+)(?:-(\d+))?=\1/g;
const br1 = br.exec("abc=abc def-42=def");
const br2 = br.exec("abc=abc def-42=def");
out.br1 = { full: br1[0], g1: br1[1], g2IsUndef: br1[2] === undefined, index: br1.index, lastIndex: br.lastIndex };
out.br2 = { full: br2[0], g1: br2[1], g2: br2[2], index: br2.index, lastIndex: br.lastIndex };

// Sticky flag with lookahead
const st = /a(?=b)/y;
st.lastIndex = 1;
const stMiss = st.exec("xab");
const stReset = st.lastIndex;
st.lastIndex = 1;
const stHit = st.exec("xab");
out.sticky = { hit0: stHit ? stHit[0] : null, hitIdx: stHit ? stHit.index : -1, afterHit: st.lastIndex, miss: stMiss === null, reset: stReset };

// Sticky miss resets lastIndex to 0
const st2 = /b(?=c)/y;
st2.lastIndex = 0;
const st2Res = st2.exec("abc");
out.stickyMiss = { isNull: st2Res === null, lastIndex: st2.lastIndex };

// Unicode flag with surrogate pair + lookbehind
const uni = /(?<=😀)\w+/u;
const uniMatch = uni.exec("😀hello");
out.uni = { val: uniMatch[0], index: uniMatch.index };

// Slash inside character class
out.slashClass = /[a/b]/.exec("x/y")[0];

// String methods with backreference
out.strReplace = "foo-foo bar-baz".replace(/(\w+)-\1/g, "[$1]");
out.strSplit = "a11b22c".split(/(\d)\1/);
out.strMatchAll = [...("x=x y=y".matchAll(/(\w)=\1/g))].map(x => x[0]);

out;
`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got := marshalCompactNoEscape(res.Result)
		for _, want := range []string{
			`"la":{"index":7,"input":"foobaz foobar","val":"foo"}`,
			`"nla":{"index":7,"val":"foo"}`,
			`"lb":[{"index":7,"lastIndex":9,"val":"10"},{"index":23,"lastIndex":25,"val":"35"}]`,
			`"lbReset":0`,
			`"nlb":8`,
			`"br1":{"full":"abc=abc","g1":"abc","g2IsUndef":true,"index":0`,
			`"br2":{"full":"def-42=def","g1":"def","g2":"42","index":8,"lastIndex":18}`,
			`"stickyMiss":{"isNull":true,"lastIndex":0}`,
			`"uni":{"index":2,"val":"hello"}`,
			`"slashClass":"/"`,
			`"strReplace":"[foo] bar-baz"`,
			`"strSplit":["a","1","b","2","c"]`,
			`"strMatchAll":["x=x","y=y"]`,
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing expected output %s in %s", want, got)
			}
		}
	})

	t.Run("persistent session releases lock and stays usable after regex timeout", func(t *testing.T) {
		sessID := "regexp-timeout-recovery-" + t.Name()

		res1 := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `var keepMe = "alive"; keepMe;`,
		})
		if res1.Error != "" || res1.Result != "alive" {
			t.Fatalf("turn 1 failed: %+v", res1)
		}

		res2 := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			SessionId: sessID,
			TimeoutMs: 50,
			Code:      `/(a+)+\1$/.test("a".repeat(30) + "!")`,
		})
		if !strings.Contains(res2.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout on turn 2, got: %+v", res2)
		}

		// Turn 3 must acquire sess.mu cleanly and execute without hanging or stale interrupt.
		res3 := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `({ keepMe, file: fs.read("note.txt").trim(), re: /(?<=hello )\w+/.exec("hello world")[0] });`,
		})
		if res3.Error != "" {
			t.Fatalf("turn 3 failed after regex timeout: %+v", res3)
		}
		got := marshalCompactNoEscape(res3.Result)
		if !strings.Contains(got, `"file":"hello world"`) || !strings.Contains(got, `"re":"world"`) {
			t.Fatalf("unexpected turn 3 result: %s", got)
		}
	})
}

func TestStdioWorkersStayResponsiveAfterEightConcurrentBacktrackingRegExps(t *testing.T) {
	t.Cleanup(func() {
	})
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "ok.txt"), "workers-healthy\n")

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
		err := serveStdioWithWorkers(inR, outW, defaultStdioWorkers)
		_ = outW.Close()
		srvDone <- err
	}()

	var lines []string
	// Saturate all defaultStdioWorkers (8) with concurrent catastrophic backtracking requests.
	for i := 1; i <= defaultStdioWorkers; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"timeoutMs":50,"code":"/(a+)+\\1$/.test('a'.repeat(30) + '!')"}}}`,
			i, mustJSON(tmp),
		))
	}
	// Follow up immediately with ping and normal code_read calls.
	lines = append(lines,
		`{"jsonrpc":"2.0","id":9,"method":"ping"}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('ok.txt').trim()"}}}`, mustJSON(tmp)),
	)

	start := time.Now()
	if _, err := inW.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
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
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("expected 8 concurrent backtracking requests + followups to complete quickly, took %v", elapsed)
	}
	if len(resps) != defaultStdioWorkers+2 {
		t.Fatalf("expected %d responses, got %d (%v)", defaultStdioWorkers+2, len(resps), rawByID)
	}
	for i := 1; i <= defaultStdioWorkers; i++ {
		id := fmt.Sprint(i)
		if !strings.Contains(rawByID[id], "execution timeout exceeded") {
			t.Fatalf("expected timeout error for backtracking request id=%s, got: %s", id, rawByID[id])
		}
	}
	if resps["9"].Error != nil {
		t.Fatalf("expected ping id=9 to succeed, got: %s", rawByID["9"])
	}
	if resps["10"].Error != nil || !strings.Contains(rawByID["10"], "workers-healthy") {
		t.Fatalf("expected follow-up code_read id=10 to succeed, got: %s", rawByID["10"])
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
				if elapsed > 500*time.Millisecond {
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


func TestRegExpGuardGlobalCachingAndStickyAnchoring(t *testing.T) {
	dir := t.TempDir()

	t.Run("global_match_reuses_target_runes_without_quadratic_allocs", func(t *testing.T) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		res := runCodeExec(ExecRequest{
			Cwd:       dir,
			ReadOnly:  true,
			TimeoutMs: 5000,
			Code: `const s = ("hello foo world ".repeat(6000)); const m = s.match(/foo/g); m.length`,
		})
		runtime.ReadMemStats(&after)
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if got, ok := res.Result.(int64); !ok || got != 6000 {
			t.Fatalf("got %#v, want 6000", res.Result)
		}
		// Without target caching, 6000 matches on ~96 KB would allocate >2 GiB of []rune slices.
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 64<<20 {
			t.Fatalf("excessive allocation on global regex match: %d bytes (want < 64 MiB)", allocDelta)
		}
	})

	t.Run("sticky_regex_anchors_at_lastIndex_without_scanning_ahead", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       dir,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `const rx = /(a+)+\1$/y; rx.lastIndex = 0; rx.exec("x" + "a".repeat(30) + "!")`,
		})
		elapsed := time.Since(start)
		if res.Error != "" {
			t.Fatalf("sticky non-matching regex should return null immediately, got err: %s", res.Error)
		}
		if res.Result != nil {
			t.Fatalf("expected nil/null result, got %#v", res.Result)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("sticky regex scanned ahead instead of anchoring at lastIndex: took %v", elapsed)
		}
	})
}

func TestBuiltinAllocLimitsJoinCycleSparseAndTypedArrayFrom(t *testing.T) {
	dir := t.TempDir()

	t.Run("cyclic_array_join_returns_empty_string", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code:     `const a = ["x"]; a.push(a); a.push("y"); a.join("-")`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error on cyclic join: %s", res.Error)
		}
		if got, ok := res.Result.(string); !ok || got != "x--y" {
			t.Fatalf("got %#v, want %q", res.Result, "x--y")
		}
	})

	t.Run("sparse_large_empty_sep_join_does_not_oom_and_respects_timeout", func(t *testing.T) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       dir,
			ReadOnly:  true,
			TimeoutMs: 150,
			Code:      `new Array(16 * 1024 * 1024).join("")`,
		})
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if res.Error == "" || !strings.Contains(res.Error, "timeout") {
			t.Fatalf("expected timeout on 16M sparse join, got err=%q res=%#v", res.Error, res.Result)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("sparse join ignored timeoutMs: took %v", elapsed)
		}
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 64<<20 {
			t.Fatalf("sparse join allocated too much memory: %d bytes", allocDelta)
		}
	})

	t.Run("typedarray_from_oversized_array_like_throws_range_error", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code:     `Uint8Array.from({ length: 1e9 })`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "RangeError") {
			t.Fatalf("expected RangeError for Uint8Array.from oversized array-like, got err=%q res=%#v", res.Error, res.Result)
		}
	})
}

func TestTypedArrayBoundedMaterializationReadAndExec(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}

		t.Run(mode+"/ctor_length_getter_toctou", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  readOnly,
				TimeoutMs: 2000,
				Code: `
					let f64Reads = 0;
					const f64Obj = { 0: 42.5, get length() { return ++f64Reads === 1 ? 1 : 3 * 1024 * 1024; } };
					const f64Arr = new Float64Array(f64Obj);

					let u8Reads = 0;
					const u8Obj = { 0: 7, get length() { return ++u8Reads === 1 ? 1 : 17 * 1024 * 1024; } };
					const u8Arr = new Uint8Array(u8Obj);

					let bigReads = 0;
					let bigErr = null;
					try {
						new Float64Array({ get length() { bigReads++; return 3 * 1024 * 1024; } });
					} catch (e) {
						bigErr = { isRange: e instanceof RangeError, msg: String(e) };
					}

					({
						f64Reads,
						f64Len: f64Arr.length,
						f64Bytes: f64Arr.byteLength,
						f64Val0: f64Arr[0],
						u8Reads,
						u8Len: u8Arr.length,
						u8Bytes: u8Arr.byteLength,
						u8Val0: u8Arr[0],
						bigReads,
						bigErr,
					});
				`,
			})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			m := res.Result.(map[string]any)
			if m["f64Reads"] != int64(1) || m["f64Len"] != int64(1) || m["f64Bytes"] != int64(8) || m["f64Val0"] != float64(42.5) {
				t.Fatalf("Float64Array TOCTOU check failed: %+v", m)
			}
			if m["u8Reads"] != int64(1) || m["u8Len"] != int64(1) || m["u8Bytes"] != int64(1) || m["u8Val0"] != int64(7) {
				t.Fatalf("Uint8Array TOCTOU check failed: %+v", m)
			}
			bigErr, ok := m["bigErr"].(map[string]any)
			if !ok || m["bigReads"] != int64(1) || bigErr["isRange"] != true || !strings.Contains(fmt.Sprint(bigErr["msg"]), "Float64Array") {
				t.Fatalf("expected RangeError on oversized getter first read, got: %+v", m)
			}
		})

		t.Run(mode+"/ctor_and_from_oversized_iterable_stop_immediately", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  readOnly,
				TimeoutMs: 60000,
				Code: fmt.Sprintf(`
					function makeIterable(total) {
						const state = { yielded: 0, closed: false };
						const step = { value: 1, done: false };
						const doneStep = { value: undefined, done: true };
						const it = {
							[Symbol.iterator]() {
								let i = 0;
								return {
									next() {
										if (i < total) {
											i++;
											state.yielded++;
											return step;
										}
										return doneStep;
									},
									return() {
										state.closed = true;
										return doneStep;
									}
								};
							}
						};
						return { it, state };
					}

					const ctorCase = makeIterable(2200000);
					let ctorErr = null;
					try {
						new Float64Array(ctorCase.it);
					} catch (e) {
						ctorErr = { isRange: e instanceof RangeError, msg: String(e) };
					}

					const fromCase = makeIterable(2200000);
					let fromErr = null;
					try {
						Float64Array.from(fromCase.it);
					} catch (e) {
						fromErr = { isRange: e instanceof RangeError, msg: String(e) };
					}

					({
						wantStop: %d,
						ctorYielded: ctorCase.state.yielded,
						ctorClosed: ctorCase.state.closed,
						ctorErr,
						fromYielded: fromCase.state.yielded,
						fromClosed: fromCase.state.closed,
						fromErr,
					});
				`, defaultMaxJSAllocBytes/16+1),
			})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			m := res.Result.(map[string]any)
			wantStop := int64(defaultMaxJSAllocBytes/16 + 1)
			if m["ctorYielded"] != wantStop || m["ctorClosed"] != true {
				t.Fatalf("expected ctor iterable to stop at %d and close iterator, got: %+v", wantStop, m)
			}
			ctorErr, _ := m["ctorErr"].(map[string]any)
			if ctorErr["isRange"] != true || !strings.Contains(fmt.Sprint(ctorErr["msg"]), "Float64Array") {
				t.Fatalf("expected RangeError for ctor iterable, got: %+v", ctorErr)
			}
			if m["fromYielded"] != wantStop || m["fromClosed"] != true {
				t.Fatalf("expected Float64Array.from iterable to stop at %d and close iterator, got: %+v", wantStop, m)
			}
			fromErr, _ := m["fromErr"].(map[string]any)
			if fromErr["isRange"] != true || !strings.Contains(fmt.Sprint(fromErr["msg"]), "Float64Array.from") {
				t.Fatalf("expected RangeError for Float64Array.from iterable, got: %+v", fromErr)
			}
		})

		t.Run(mode+"/bytes_per_element_spoofing_blocked", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  readOnly,
				TimeoutMs: 30000,
				Code: `
					class SpoofedFloat64 extends Float64Array {}
					Object.defineProperty(SpoofedFloat64, "BYTES_PER_ELEMENT", { value: 1 });

					let subArrayLikeErr = null;
					try {
						SpoofedFloat64.from({ length: 2 * 1024 * 1024 + 1 });
					} catch (e) {
						subArrayLikeErr = { isRange: e instanceof RangeError, msg: String(e) };
					}

					let subYielded = 0;
					let subClosed = false;
					let subIterErr = null;
					const step = { value: 1, done: false };
					const doneStep = { value: undefined, done: true };
					try {
						SpoofedFloat64.from({
							[Symbol.iterator]() {
								let i = 0;
								return {
									next() {
										if (i < 2200000) {
											i++;
											subYielded++;
											return step;
										}
										return doneStep;
									},
									return() {
										subClosed = true;
										return doneStep;
									}
								};
							}
						});
					} catch (e) {
						subIterErr = { isRange: e instanceof RangeError, msg: String(e) };
					}

					function CustomCtor(n) { return new Float64Array(n); }
					CustomCtor.BYTES_PER_ELEMENT = 1;
					let customErr = null;
					try {
						Uint8Array.from.call(CustomCtor, { length: 2 * 1024 * 1024 + 1 });
					} catch (e) {
						customErr = { isRange: e instanceof RangeError, msg: String(e) };
					}

					({ subArrayLikeErr, subYielded, subClosed, subIterErr, customErr });
				`,
			})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			m := res.Result.(map[string]any)
			if errMap, _ := m["subArrayLikeErr"].(map[string]any); errMap["isRange"] != true {
				t.Fatalf("expected RangeError for spoofed subclass array-like, got: %+v", m)
			}
			wantIterStop := int64(defaultMaxJSAllocBytes/16 + 1)
			if m["subYielded"] != wantIterStop || m["subClosed"] != true {
				t.Fatalf("expected spoofed subclass iterable to stop at %d and close, got: %+v", wantIterStop, m)
			}
			if errMap, _ := m["subIterErr"].(map[string]any); errMap["isRange"] != true {
				t.Fatalf("expected RangeError for spoofed subclass iterable, got: %+v", m)
			}
			if errMap, _ := m["customErr"].(map[string]any); errMap["isRange"] != true {
				t.Fatalf("expected RangeError for unknown ctor with spoofed BYTES_PER_ELEMENT, got: %+v", m)
			}
		})

		t.Run(mode+"/legitimate_typedarray_iterable_arraylike_subclass_and_bigint", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  readOnly,
				TimeoutMs: 2000,
				Code: `
					function assert(cond, msg) {
						if (!cond) throw new Error("assertion failed: " + msg);
					}
					function assertThrows(fn, errType, msg) {
						let threw = false;
						try { fn(); } catch (e) {
							threw = true;
							if (errType && !(e instanceof errType)) {
								throw new Error("wrong error type for " + msg + ": " + e);
							}
						}
						if (!threw) throw new Error("expected throw: " + msg);
					}

					// Constructor from array, array-like, iterable, ArrayBuffer view, and TypedArray
					const a1 = new Float64Array([1.5, 2.5, 3.5]);
					assert(a1.length === 3 && a1[0] === 1.5 && a1[2] === 3.5, "ctor from array");

					const a2 = new Float64Array({ length: 3, 0: 10, 1: 20, 2: 30 });
					assert(a2.length === 3 && a2[0] === 10 && a2[2] === 30, "ctor from array-like");

					const iter3 = {
						[Symbol.iterator]() {
							const vals = [7, 8, 9];
							let i = 0;
							return {
								next() {
									return i < vals.length ? { value: vals[i++], done: false } : { value: undefined, done: true };
								}
							};
						}
					};
					const a3 = new Uint8Array(iter3);
					assert(a3.length === 3 && a3[0] === 7 && a3[2] === 9, "ctor from iterable");

					const ab = new ArrayBuffer(24);
					const view = new Float64Array(ab, 8, 2);
					view[0] = 3.25;
					assert(view.buffer === ab && view.byteOffset === 8 && view.length === 2 && view[0] === 3.25, "ArrayBuffer view");

					const fromTA = new Float64Array(new Uint8Array([4, 5, 6]));
					assert(fromTA.length === 3 && fromTA[0] === 4 && fromTA[2] === 6, "ctor from TypedArray");

					// TypedArray.from with iterable, array-like, string, mapFn, and thisArg
					const f1 = Float64Array.from(iter3, function(v, idx) { return v * this.mult + idx; }, { mult: 10 });
					assert(f1.length === 3 && f1[0] === 70 && f1[1] === 81 && f1[2] === 92, "from iterable + mapFn + thisArg");

					const f2 = Uint8Array.from({ length: 3, 0: 2, 1: 4, 2: 6 }, function(v, idx) { return v + idx; });
					assert(f2.length === 3 && f2[0] === 2 && f2[1] === 5 && f2[2] === 8, "from array-like + mapFn");

					const f3 = Uint8Array.from("123");
					assert(f3.length === 3 && f3[0] === 1 && f3[1] === 2 && f3[2] === 3, "from string");

					// Subclass preservation
					class SubF64 extends Float64Array {}
					const s1 = new SubF64([11, 22]);
					assert(s1 instanceof SubF64 && s1 instanceof Float64Array && s1.length === 2 && s1[1] === 22, "subclass ctor");
					const s2 = SubF64.from(iter3, x => x * 2);
					assert(s2 instanceof SubF64 && s2 instanceof Float64Array && s2.length === 3 && s2[2] === 18, "subclass from");

					// BigInt64Array / BigUint64Array element coercion & mixing TypeError
					const bi1 = new BigInt64Array([1n, -2n, 3n]);
					assert(bi1.length === 3 && bi1[0] === 1n && bi1[1] === -2n && bi1[2] === 3n, "BigInt64Array from array");

					const bu1 = BigUint64Array.from([1, 2, 3], x => BigInt(x) * 10n);
					assert(bu1.length === 3 && bu1[0] === 10n && bu1[2] === 30n, "BigUint64Array.from with mapFn");

					assertThrows(function() { new BigInt64Array([1]); }, TypeError, "BigInt64Array rejects number");
					assertThrows(function() { new Float64Array([1n]); }, TypeError, "Float64Array rejects BigInt");
					assertThrows(function() { new Float64Array(new BigInt64Array(2)); }, TypeError, "Float64Array rejects BigInt64Array");

					true;
				`,
			})
			if res.Error != "" || res.Result != true {
				t.Fatalf("legitimate TypedArray checks failed (mode=%s): err=%q res=%#v", mode, res.Error, res.Result)
			}
		})
	}
}

func TestTypedArrayBoundedMaterializationUint8IterableAndDeadline(t *testing.T) {
	// Deterministic small-cap test for Uint8Array exact boundary and maxElems+1 cutoff.
	vm := goja.New()
	installBuiltinAllocLimits(vm, 64, nil)

	val, err := vm.RunString(`
		function makeIter(total) {
			const state = { yielded: 0, closed: false };
			const it = {
				[Symbol.iterator]() {
					let i = 0;
					return {
						next() {
							if (i < total) {
								i++;
								state.yielded++;
								return { value: i & 0xff, done: false };
							}
							return { value: undefined, done: true };
						},
						return() {
							state.closed = true;
							return { value: undefined, done: true };
						}
					};
				}
			};
			return { it, state };
		}

		const exactCtor = new Uint8Array(makeIter(64).it);
		const exactFrom = Uint8Array.from(makeIter(64).it);

		const overCtor = makeIter(1000);
		let overCtorErr = null;
		try {
			new Uint8Array(overCtor.it);
		} catch (e) {
			overCtorErr = e instanceof RangeError;
		}

		const overFrom = makeIter(1000);
		let overFromErr = null;
		try {
			Uint8Array.from(overFrom.it);
		} catch (e) {
			overFromErr = e instanceof RangeError;
		}

		({
			exactCtorLen: exactCtor.length,
			exactFromLen: exactFrom.length,
			overCtorYielded: overCtor.state.yielded,
			overCtorClosed: overCtor.state.closed,
			overCtorErr,
			overFromYielded: overFrom.state.yielded,
			overFromClosed: overFrom.state.closed,
			overFromErr,
		});
	`)
	if err != nil {
		t.Fatalf("small-cap Uint8Array iterable test failed: %v", err)
	}
	m := val.Export().(map[string]any)
	if m["exactCtorLen"] != int64(64) || m["exactFromLen"] != int64(64) {
		t.Fatalf("expected exact 64-element Uint8Array to succeed, got: %+v", m)
	}
	if m["overCtorYielded"] != int64(65) || m["overCtorClosed"] != true || m["overCtorErr"] != true {
		t.Fatalf("expected Uint8Array ctor to stop at 65 and close iterator, got: %+v", m)
	}
	if m["overFromYielded"] != int64(65) || m["overFromClosed"] != true || m["overFromErr"] != true {
		t.Fatalf("expected Uint8Array.from to stop at 65 and close iterator, got: %+v", m)
	}

	// Verify infinite iterable respects timeoutMs via checkActiveVMDeadline.
	dir := t.TempDir()
	start := time.Now()
	res := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		TimeoutMs: 100,
		Code: `
			const inf = {
				[Symbol.iterator]() {
					return { next() { return { value: 1, done: false }; } };
				}
			};
			new Uint8Array(inf);
		`,
	})
	elapsed := time.Since(start)
	if res.Error == "" || !strings.Contains(res.Error, "timeout") {
		t.Fatalf("expected timeout on infinite Uint8Array iterable, got err=%q res=%#v", res.Error, res.Result)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("infinite iterable ignored timeoutMs: took %v", elapsed)
	}
}

func TestTypedArrayFromNonCtorAndNullProtoErrors(t *testing.T) {
	dir := t.TempDir()
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
			let consumed = 0;
			const bigIter = { [Symbol.iterator]() { return { next() { consumed++; return { value: 1, done: false }; } }; } };
			let nonCtorErr = "";
			try { Uint8Array.from.call({}, bigIter); } catch (e) { nonCtorErr = e.name + ": " + e.message; }
			let nullProtoErr = "";
			try { Uint8Array.from.call(Object.create(null), [1]); } catch (e) { nullProtoErr = e.name + ": " + e.message; }
			let nullProtoMapErr = "";
			try { Uint8Array.from([1], Object.create(null)); } catch (e) { nullProtoMapErr = e.name + ": " + e.message; }
			({ consumed, nonCtorErr, nullProtoErr, nullProtoMapErr });
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["consumed"] != int64(0) {
		t.Fatalf("non-constructor this consumed %v items before TypeError", m["consumed"])
	}
	for _, key := range []string{"nonCtorErr", "nullProtoErr", "nullProtoMapErr"} {
		if s := fmt.Sprint(m[key]); !strings.HasPrefix(s, "TypeError:") || strings.Contains(s, "Cannot convert object to primitive") {
			t.Fatalf("%s = %q, want clean TypeError", key, s)
		}
	}
}

func TestBuiltinAllocLimitsRemainingNineBuiltins(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	cases := []struct {
		name        string
		code        string
		wantBuiltin string
	}{
		{name: "Bypass1_String.replaceAll", code: `const s = "a".repeat(8192); s.replaceAll("a", "b".repeat(4096))`, wantBuiltin: "String.prototype.replaceAll"},
		{name: "Bypass2_String.replace_regexp", code: `const s = "a".repeat(8192); s.replace(/a/g, "b".repeat(4096))`, wantBuiltin: "RegExp.prototype[Symbol.replace]"},
		{name: "Bypass2b_String.replace_dollar", code: `const s = "a".repeat(4 * 1024 * 1024); s.replace("a", "$'".repeat(5))`, wantBuiltin: "String.prototype.replace"},
		{name: "Bypass3_TypedArray.join", code: `new Uint8Array(1024 * 1024).join("x".repeat(32))`, wantBuiltin: "TypedArray.prototype.join"},
		{name: "Bypass4_JSON.stringify_dag", code: `let o = {a: "x".repeat(1024)}; for (let i = 0; i < 15; i++) o = {x: o, y: o}; JSON.stringify(o)`, wantBuiltin: "JSON.stringify"},
		{name: "Bypass5_String.concat", code: `const s = "a".repeat(8 * 1024 * 1024); s.concat(s, s)`, wantBuiltin: "String.prototype.concat"},
		{name: "Bypass6_Array.fill", code: `new Array(2 * 1024 * 1024).fill(1)`, wantBuiltin: "Array.prototype.fill"},
		{name: "Bypass7_String.split", code: `"a".repeat(2 * 1024 * 1024).split("")`, wantBuiltin: "String.prototype.split"},
		{name: "Bypass7b_RegExp.split", code: `("a".repeat(4096) + ",").repeat(1500).split(/(?=(a{4096}))(?=(a{4096}))(?=(a{4096}))a{4096},/)`, wantBuiltin: "RegExp.prototype[Symbol.split]"},
		{name: "Bypass8_Array.concat", code: `const b = new Array(512 * 1024).fill(1); b.concat(b, b, b)`, wantBuiltin: "Array.prototype.concat"},
		{name: "Bypass9_Array.flat", code: `const r = new Array(1024).fill(1); new Array(2048).fill(r).flat()`, wantBuiltin: "Array.prototype.flat"},
		{name: "Bypass9b_Array.flat_cyclic", code: `const a = []; a.push(a); a.flat(Infinity)`, wantBuiltin: "Array.prototype.flat"},
	}

	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 5000,
					Code:      tc.code,
				})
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
			})
		}
	}
}

func TestBuiltinAllocLimitsTimeoutAndSessionRecovery(t *testing.T) {
	tmp := t.TempDir()

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		t.Run(mode, func(t *testing.T) {
			sessID := fmt.Sprintf("builtin-timeout-recover-%s", mode)

			r1 := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				Code:      `var tag = "alive"; tag;`,
			})
			if r1.Error != "" || r1.Result != "alive" {
				t.Fatalf("setup turn failed: %+v", r1)
			}

			// Long-running sparse Array.prototype.flat must honor timeoutMs promptly.
			start := time.Now()
			rTimeout := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				TimeoutMs: 100,
				Code:      `new Array(1e9).flat()`,
			})
			elapsed := time.Since(start)
			if rTimeout.Error == "" || !strings.Contains(rTimeout.Error, "timeout") {
				t.Fatalf("expected timeout on sparse Array.flat, got: %+v", rTimeout)
			}
			if elapsed > 1500*time.Millisecond {
				t.Fatalf("sparse Array.flat ignored timeoutMs: took %v", elapsed)
			}

			// Persistent session must remain healthy and retain state after timeout.
			r2 := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				Code:      `({ tag: tag, joined: new Uint8Array([7, 8]).join(":"), flat: [[1], [2]].flat() })`,
			})
			if r2.Error != "" {
				t.Fatalf("session failed to recover after timeout: %+v", r2)
			}
			m := r2.Result.(map[string]any)
			if m["tag"] != "alive" || m["joined"] != "7:8" {
				t.Fatalf("unexpected recovery state: %+v", m)
			}
		})
	}
}

func TestBuiltinAllocLimitsHardeningRegressions(t *testing.T) {
	dir := t.TempDir()
	// 1. Infinite replacer recursion in JSON.stringify must throw RangeError, never stack-overflow Go.
	resDepth := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		TimeoutMs: 5000,
		Code:      `JSON.stringify({}, () => ({ a: 1 }))`,
	})
	if !strings.Contains(resDepth.Error, "RangeError") {
		t.Fatalf("expected RangeError for recursive JSON.stringify replacer, got: %+v", resDepth)
	}

	// 2. Proxy([1,2]), emoji surrogate preservation, Array.fill single length read, and concat/flat HasProperty-before-Get.
	resES := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
			const proxyJson = JSON.stringify(new Proxy([1, 2], {}));
			const emojiRoundTrip = "😀".split("").join("") === "😀";
			const emojiRep = "😀".replaceAll("", "-").length === 5 && !"😀".replaceAll("", "-").includes("\uFFFD");
			let fillLenReads = 0;
			const fillTarget = { get length() { fillLenReads++; return fillLenReads === 1 ? 3 : 0; } };
			Array.prototype.fill.call(fillTarget, 7);
			let holeGets = 0;
			const sparseProxy = new Proxy({ length: 2, 0: 1 }, {
				has(t, k) { return k in t; },
				get(t, k) { if (k === "1") holeGets++; return t[k]; }
			});
			Array.prototype.flat.call(sparseProxy);
			({ proxyJson, emojiRoundTrip, emojiRep, fillLenReads, fill0: fillTarget[0], fill2: fillTarget[2], holeGets });
		`,
	})
	if resES.Error != "" {
		t.Fatalf("unexpected ES regression error: %s", resES.Error)
	}
	m := resES.Result.(map[string]any)
	if m["proxyJson"] != "[1,2]" || m["emojiRoundTrip"] != true || m["emojiRep"] != true || m["fillLenReads"] != int64(1) || m["fill0"] != int64(7) || m["fill2"] != int64(7) || m["holeGets"] != int64(0) {
		t.Fatalf("unexpected ES regression result: %+v", m)
	}
}

func TestBuiltinAllocLimitsURIEncodeAndEscape(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	oversizedCases := []struct {
		name        string
		code        string
		wantBuiltin string
	}{
		{
			name:        "encodeURIComponent_euro_expansion",
			code:        `encodeURIComponent('€'.repeat(2 * 1024 * 1024))`,
			wantBuiltin: "encodeURIComponent",
		},
		{
			name:        "encodeURI_euro_expansion",
			code:        `encodeURI('€'.repeat(2 * 1024 * 1024))`,
			wantBuiltin: "encodeURI",
		},
		{
			name:        "escape_euro_expansion",
			code:        `escape('€'.repeat(3 * 1024 * 1024))`,
			wantBuiltin: "escape",
		},
		{
			name:        "escape_astral_emoji_expansion",
			code:        `escape('😀'.repeat(1500000))`,
			wantBuiltin: "escape",
		},
		{
			name:        "encodeURIComponent_chained_loop",
			code:        `let s = '%'.repeat(4 * 1024 * 1024); for (let i = 0; i < 4; i++) s = encodeURIComponent(s); s.length`,
			wantBuiltin: "encodeURIComponent",
		},
	}

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		for _, tc := range oversizedCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 5000,
					Code:      tc.code,
				})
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
			})
		}
	}

	// Verify bypass resistance (hardened global properties cannot be deleted or overwritten)
	// and genuine instanceof RangeError even if global RangeError is shadowed.
	bypassCases := []struct {
		name string
		code string
	}{
		{name: "delete_encodeURIComponent", code: `delete globalThis.encodeURIComponent; encodeURIComponent('€'.repeat(2 * 1024 * 1024))`},
		{name: "overwrite_encodeURIComponent", code: `globalThis.encodeURIComponent = function() { return "bypassed"; }; encodeURIComponent('€'.repeat(2 * 1024 * 1024))`},
		{name: "delete_encodeURI", code: `delete globalThis.encodeURI; encodeURI('€'.repeat(2 * 1024 * 1024))`},
		{name: "overwrite_encodeURI", code: `globalThis.encodeURI = function() { return "bypassed"; }; encodeURI('€'.repeat(2 * 1024 * 1024))`},
		{name: "delete_escape", code: `delete globalThis.escape; escape('€'.repeat(3 * 1024 * 1024))`},
		{name: "overwrite_escape", code: `globalThis.escape = function() { return "bypassed"; }; escape('€'.repeat(3 * 1024 * 1024))`},
		{name: "shadowed_RangeError", code: `RangeError = null; encodeURIComponent('€'.repeat(2 * 1024 * 1024))`},
	}
	for _, tc := range bypassCases {
		t.Run("bypass/"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 5000,
				Code:      tc.code,
			})
			if !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, limitStr) {
				t.Fatalf("expected RangeError with limit %s for %s, got err=%q res=%#v", limitStr, tc.name, res.Error, res.Result)
			}
		})
	}

	// Verify ECMAScript semantics: valid encodings, lone-surrogate URIError / %uXXXX,
	// Symbol TypeError, single ToString evaluation, and catchable instanceof RangeError.
	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		t.Run(mode+"/valid_and_edge_cases", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				TimeoutMs: 5000,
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

					// Valid encodings
					assert(encodeURIComponent() === "undefined", "encodeURIComponent()");
					assert(encodeURI() === "undefined", "encodeURI()");
					assert(escape() === "undefined", "escape()");
					assert(encodeURIComponent("hello world?a=1&b=€#x") === "hello%20world%3Fa%3D1%26b%3D%E2%82%AC%23x", "encodeURIComponent basic");
					assert(encodeURI("https://example.com/a b?q=€#frag") === "https://example.com/a%20b?q=%E2%82%AC#frag", "encodeURI basic");
					assert(encodeURIComponent("😀") === "%F0%9F%98%80", "encodeURIComponent astral");
					assert(encodeURI("😀") === "%F0%9F%98%80", "encodeURI astral");
					assert(escape("abc@*_+-./ !é€😀") === "abc@*_+-./%20%21%E9%u20AC%uD83D%uDE00", "escape mixed");

					// Lone surrogates: URIError for encodeURI/encodeURIComponent, %uXXXX for escape
					assertThrows(function() { encodeURIComponent("\uD800"); }, URIError, "encodeURIComponent lone high surrogate");
					assertThrows(function() { encodeURIComponent("\uDC00"); }, URIError, "encodeURIComponent lone low surrogate");
					assertThrows(function() { encodeURI("\uD800"); }, URIError, "encodeURI lone high surrogate");
					assertThrows(function() { encodeURI("\uDC00"); }, URIError, "encodeURI lone low surrogate");
					assert(escape("\uD800") === "%uD800", "escape lone high surrogate");
					assert(escape("\uDC00") === "%uDC00", "escape lone low surrogate");

					// Symbol TypeError (direct and via toPrimitive)
					assertThrows(function() { encodeURIComponent(Symbol("x")); }, TypeError, "encodeURIComponent Symbol");
					assertThrows(function() { encodeURI(Symbol("x")); }, TypeError, "encodeURI Symbol");
					assertThrows(function() { escape(Symbol("x")); }, TypeError, "escape Symbol");
					var symObj = { [Symbol.toPrimitive]() { return Symbol("y"); } };
					assertThrows(function() { encodeURIComponent(symObj); }, TypeError, "encodeURIComponent toPrimitive Symbol");
					assertThrows(function() { encodeURI(symObj); }, TypeError, "encodeURI toPrimitive Symbol");
					assertThrows(function() { escape(symObj); }, TypeError, "escape toPrimitive Symbol");

					// Single ToString evaluation (mutating getter cannot change value between check and encode)
					var calls1 = 0;
					var o1 = { toString() { calls1++; return calls1 === 1 ? "a€" : "€".repeat(2 * 1024 * 1024); } };
					assert(encodeURIComponent(o1) === "a%E2%82%AC" && calls1 === 1, "encodeURIComponent single ToString");

					var calls2 = 0;
					var o2 = { toString() { calls2++; return calls2 === 1 ? "a/€" : "€".repeat(2 * 1024 * 1024); } };
					assert(encodeURI(o2) === "a/%E2%82%AC" && calls2 === 1, "encodeURI single ToString");

					var calls3 = 0;
					var o3 = { toString() { calls3++; return calls3 === 1 ? "a€" : "€".repeat(3 * 1024 * 1024); } };
					assert(escape(o3) === "a%u20AC" && calls3 === 1, "escape single ToString");

					// Catchable instanceof RangeError
					assertThrows(function() { encodeURIComponent("€".repeat(2 * 1024 * 1024)); }, RangeError, "catch encodeURIComponent RangeError");
					assertThrows(function() { encodeURI("€".repeat(2 * 1024 * 1024)); }, RangeError, "catch encodeURI RangeError");
					assertThrows(function() { escape("€".repeat(3 * 1024 * 1024)); }, RangeError, "catch escape RangeError");

					true;
				`,
			})
			if res.Error != "" || res.Result != true {
				t.Fatalf("valid/edge cases failed (%s): err=%q res=%#v", mode, res.Error, res.Result)
			}
		})
	}
}

func TestArrayFromAndProtoAllocLimitsExploitsAndTimeout(t *testing.T) {
	tmp := t.TempDir()
	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	cases := []struct {
		name        string
		code        string
		wantBuiltin string
	}{
		{name: "Array.from_arraylike", code: `Array.from({length: 2500000}).length`, wantBuiltin: "Array.from"},
		{name: "Array.from_sparse_array", code: `const a = []; a[2500000] = 1; Array.from(a).length`, wantBuiltin: "Array.from"},
		{name: "Array.prototype.slice", code: `Array.prototype.slice.call({length: 2500000}).length`, wantBuiltin: "Array.prototype.slice"},
		{name: "Array.prototype.splice_delete", code: `const a = []; a[2500000] = 1; a.splice(0, 2500000).length`, wantBuiltin: "Array.prototype.splice"},
		{name: "Array.prototype.splice_shift", code: `const a = []; a[2500000] = 1; a.splice(0, 1).length`, wantBuiltin: "Array.prototype.splice"},
		{name: "Array.prototype.map", code: `const a = []; a[2500000] = 1; a.map(x => x).length`, wantBuiltin: "Array.prototype.map"},
		{name: "Array.prototype.flatMap_sparse", code: `const a = []; a[2500000] = 1; a.flatMap(x => [x]).length`, wantBuiltin: "Array.prototype.flatMap"},
		{name: "Array.prototype.flatMap_expand", code: `const chunk = new Array(1025).fill(1); new Array(1024).fill(0).flatMap(() => chunk).length`, wantBuiltin: "Array.prototype.flatMap"},
		{name: "Array.prototype.filter", code: `const a = []; a[2500000] = 1; a.filter(() => true).length`, wantBuiltin: "Array.prototype.filter"},
		{name: "Array.prototype.copyWithin", code: `const a = []; a[2500000] = 1; a.copyWithin(0, 1, 2500000); a.length`, wantBuiltin: "Array.prototype.copyWithin"},
		{name: "Array.prototype.reverse", code: `const a = []; a[2500000] = 1; a.reverse(); a.length`, wantBuiltin: "Array.prototype.reverse"},
		{name: "Array.prototype.sort", code: `const a = []; a[2500000] = 1; a.sort(); a.length`, wantBuiltin: "Array.prototype.sort"},
	}

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 5000,
					Code:      tc.code,
				})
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
			})
		}

		t.Run(mode+"/Array.from_5M_timeout500_fails_fast", func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				TimeoutMs: 500,
				Code:      `Array.from({length: 5000000}).length`,
			})
			elapsed := time.Since(start)
			if !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, "Array.from") {
				t.Fatalf("expected RangeError for Array.from(5M), got err=%q res=%#v", res.Error, res.Result)
			}
			if elapsed > 1000*time.Millisecond {
				t.Fatalf("Array.from(5M) did not fail fast: took %v", elapsed)
			}
		})

		t.Run(mode+"/Array.from_infinite_iterable_timeout", func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				TimeoutMs: 100,
				Code: `
					const inf = {
						[Symbol.iterator]() {
							return { next() { return { value: 1, done: false }; } };
						}
					};
					Array.from(inf);
				`,
			})
			elapsed := time.Since(start)
			if res.Error == "" || (!strings.Contains(res.Error, "timeout") && !strings.Contains(res.Error, "RangeError")) {
				t.Fatalf("expected timeout or RangeError on infinite Array.from iterable, got err=%q res=%#v", res.Error, res.Result)
			}
			if elapsed > 1500*time.Millisecond {
				t.Fatalf("infinite Array.from iterable ignored timeoutMs: took %v", elapsed)
			}
		})

		t.Run(mode+"/hardening_non_configurable_non_writable", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				TimeoutMs: 5000,
				Code: `
					delete Array.from;
					Array.from = function() { return []; };
					delete Array.prototype.slice;
					Array.prototype.slice = function() { return []; };
					delete Array.prototype.sort;
					Array.prototype.sort = function() { return this; };
					const results = [];
					for (const fn of [
						() => Array.from({length: 2500000}),
						() => Array.prototype.slice.call({length: 2500000}),
						() => { const a = []; a[2500000] = 1; a.sort(); },
					]) {
						try { fn(); results.push(false); } catch (e) { results.push(e instanceof RangeError); }
					}
					results.every(Boolean);
				`,
			})
			if res.Error != "" || res.Result != true {
				t.Fatalf("hardening check failed (mode=%s): err=%q res=%#v", mode, res.Error, res.Result)
			}
		})
	}
}

func TestArrayFromAndProtoSmallCapUnitBoundaries(t *testing.T) {
	// Deterministic small-cap unit test: 256 bytes => maxJSElems = 16.
	vm := goja.New()
	installBuiltinAllocLimits(vm, 256, nil)

	val, err := vm.RunString(`
		function makeIter(total) {
			const state = { yielded: 0, closed: false };
			const it = {
				[Symbol.iterator]() {
					let i = 0;
					return {
						next() {
							if (i < total) {
								i++;
								state.yielded++;
								return { value: i, done: false };
							}
							return { value: undefined, done: true };
						},
						return() {
							state.closed = true;
							return { value: undefined, done: true };
						}
					};
				}
			};
			return { it, state };
		}

		const exactIter = Array.from(makeIter(16).it);
		const overIter = makeIter(100);
		let overIterErr = false;
		try { Array.from(overIter.it); } catch (e) { overIterErr = e instanceof RangeError; }

		const mapThrowIter = makeIter(10);
		let mapThrowErr = false;
		try {
			Array.from(mapThrowIter.it, (v, i) => { if (i === 2) throw new Error("boom"); return v; });
		} catch (e) {
			mapThrowErr = e.message === "boom";
		}

		const exactArrLike = Array.from({ length: 16 });
		let overArrLikeErr = false;
		try { Array.from({ length: 17 }); } catch (e) { overArrLikeErr = e instanceof RangeError; }

		const exactFlatMap = [1, 2, 3, 4].flatMap(() => [1, 2, 3, 4]);
		let overFlatMapErr = false;
		try { [1, 2, 3, 4, 5].flatMap(() => [1, 2, 3, 4]); } catch (e) { overFlatMapErr = e instanceof RangeError; }

		let overSliceErr = false;
		try { Array.prototype.slice.call({ length: 17 }); } catch (e) { overSliceErr = e instanceof RangeError; }
		const okSliceSubrange = Array.prototype.slice.call({ length: 100, 90: "x" }, 90, 95);

		({
			exactIterLen: exactIter.length,
			overIterYielded: overIter.state.yielded,
			overIterClosed: overIter.state.closed,
			overIterErr,
			mapThrowClosed: mapThrowIter.state.closed,
			mapThrowErr,
			exactArrLikeLen: exactArrLike.length,
			overArrLikeErr,
			exactFlatMapLen: exactFlatMap.length,
			overFlatMapErr,
			overSliceErr,
			okSliceSubrangeLen: okSliceSubrange.length,
			okSliceSubrange0: okSliceSubrange[0],
		});
	`)
	if err != nil {
		t.Fatalf("small-cap unit test failed: %v", err)
	}
	m := val.Export().(map[string]any)
	if m["exactIterLen"] != int64(16) || m["overIterYielded"] != int64(17) || m["overIterClosed"] != true || m["overIterErr"] != true {
		t.Fatalf("unexpected iterable boundary behavior: %+v", m)
	}
	if m["mapThrowClosed"] != true || m["mapThrowErr"] != true {
		t.Fatalf("expected Array.from to close iterator when mapFn throws: %+v", m)
	}
	if m["exactArrLikeLen"] != int64(16) || m["overArrLikeErr"] != true {
		t.Fatalf("unexpected array-like boundary behavior: %+v", m)
	}
	if m["exactFlatMapLen"] != int64(16) || m["overFlatMapErr"] != true {
		t.Fatalf("unexpected flatMap boundary behavior: %+v", m)
	}
	if m["overSliceErr"] != true || m["okSliceSubrangeLen"] != int64(5) || m["okSliceSubrange0"] != "x" {
		t.Fatalf("unexpected slice boundary behavior: %+v", m)
	}
}

func TestArrayFromAndProtoLegitimateSemanticsAndRecovery(t *testing.T) {
	tmp := t.TempDir()

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		t.Run(mode, func(t *testing.T) {
			sessID := fmt.Sprintf("array-proto-semantics-%s", mode)
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				TimeoutMs: 5000,
				Code: `
					function assert(cond, msg) {
						if (!cond) throw new Error("assertion failed: " + msg);
					}
					function assertThrows(fn, errType, msg) {
						let threw = false;
						try { fn(); } catch (e) {
							threw = true;
							if (errType && !(e instanceof errType)) {
								throw new Error("wrong error type for " + msg + ": " + e);
							}
						}
						if (!threw) throw new Error("expected throw: " + msg);
					}

					// 1. Array.from: iterables, Set, Map, string/emoji, array-like, mapFn, thisArg, custom ctor, detached
					assert(JSON.stringify(Array.from([1, 2, 3])) === "[1,2,3]", "from array");
					assert(JSON.stringify(Array.from(new Set([10, 20, 10]))) === "[10,20]", "from Set");
					assert(JSON.stringify(Array.from(new Map([["a", 1], ["b", 2]]))) === '[["a",1],["b",2]]', "from Map");
					const emojiArr = Array.from("😀a");
					assert(emojiArr.length === 2 && emojiArr[0] === "😀" && emojiArr[1] === "a", "from emoji string");
					const mapped = Array.from({ length: 3, 0: 2, 1: 4, 2: 6 }, function(v, i) { return v * this.m + i; }, { m: 10 });
					assert(JSON.stringify(mapped) === "[20,41,62]", "from array-like + mapFn + thisArg");
					const denseHoles = Array.from({ length: 2 });
					assert(denseHoles.length === 2 && (0 in denseHoles) && denseHoles[0] === undefined, "from array-like defines undefined");
					const detachedFrom = Array.from;
					assert(JSON.stringify(detachedFrom([4, 5])) === "[4,5]", "detached Array.from");

					function CustomCtor(len) { this.lenArg = len; }
					const cIter = Array.from.call(CustomCtor, new Set([7, 8]));
					assert(cIter instanceof CustomCtor && cIter.lenArg === undefined && cIter.length === 2 && cIter[1] === 8, "from custom ctor iterable");
					const cLike = Array.from.call(CustomCtor, { length: 2, 0: "a", 1: "b" });
					assert(cLike instanceof CustomCtor && cLike.lenArg === 2 && cLike.length === 2 && cLike[1] === "b", "from custom ctor array-like");

					assertThrows(() => Array.from(), TypeError, "from no args");
					assertThrows(() => Array.from(null), TypeError, "from null");
					assertThrows(() => Array.from([1], 123), TypeError, "from non-fn mapFn");

					// 2. Symbol.species subclass
					class SubArr extends Array {}
					const sub = new SubArr(1, 2, 3, 4);
					const subSliced = sub.slice(-3, -1);
					assert(subSliced instanceof SubArr && JSON.stringify(subSliced) === "[2,3]", "slice species + negative");
					const subMapped = sub.map(x => x * 2);
					assert(subMapped instanceof SubArr && JSON.stringify(subMapped) === "[2,4,6,8]", "map species");
					const subFiltered = sub.filter(x => x % 2 === 0);
					assert(subFiltered instanceof SubArr && JSON.stringify(subFiltered) === "[2,4]", "filter species");
					const subFlatMapped = sub.flatMap(x => x % 2 === 0 ? [x, x * 10] : []);
					assert(subFlatMapped instanceof SubArr && JSON.stringify(subFlatMapped) === "[2,20,4,40]", "flatMap species");

					// 3. slice sparse preservation
					const sp = [1, , 3];
					const spSlice = sp.slice();
					assert(spSlice.length === 3 && spSlice[0] === 1 && !(1 in spSlice) && spSlice[2] === 3, "slice preserves holes");

					// 4. splice: negative start, delete, insert, species, sparse
					const sp2 = new SubArr(1, 2, 3, 4);
					const removed = sp2.splice(-2, 1, 99, 100);
					assert(removed instanceof SubArr && JSON.stringify(removed) === "[3]", "splice removed species");
					assert(JSON.stringify(sp2) === "[1,2,99,100,4]", "splice mutated");
					const sp3 = [1, 2, 3];
					assert(JSON.stringify(sp3.splice(1)) === "[2,3]" && JSON.stringify(sp3) === "[1]", "splice 1 arg");
					const sp4 = [1, 2, 3];
					assert(JSON.stringify(sp4.splice()) === "[]" && JSON.stringify(sp4) === "[1,2,3]", "splice 0 args");

					// 5. map / filter / flatMap sparse holes & thisArg
					const holey = [1, , 3];
					const holeyMap = holey.map(function(x) { return x + this.d; }, { d: 10 });
					assert(holeyMap.length === 3 && holeyMap[0] === 11 && !(1 in holeyMap) && holeyMap[2] === 13, "map holes + thisArg");
					const holeyFilter = holey.filter(() => true);
					assert(JSON.stringify(holeyFilter) === "[1,3]", "filter skips holes");
					const holeyFM = holey.flatMap(x => [x, x + 1]);
					assert(JSON.stringify(holeyFM) === "[1,2,3,4]", "flatMap skips holes");

					// 6. copyWithin: negative indices, overlapping forward/backward, sparse
					assert(JSON.stringify([1, 2, 3, 4, 5].copyWithin(-2, -3, -1)) === "[1,2,3,3,4]", "copyWithin negative");
					assert(JSON.stringify([1, 2, 3, 4, 5].copyWithin(1, 0, 3)) === "[1,1,2,3,5]", "copyWithin overlap backward");
					const cwSparse = [1, , 3, 4];
					cwSparse.copyWithin(0, 1, 3);
					assert(!(0 in cwSparse) && cwSparse[1] === 3 && cwSparse[2] === 3 && cwSparse[3] === 4, "copyWithin preserves holes");

					// 7. reverse: dense, sparse, array-like
					assert(JSON.stringify([1, 2, 3, 4].reverse()) === "[4,3,2,1]", "reverse dense");
					const revSparse = [1, , 3];
					revSparse.reverse();
					assert(revSparse[0] === 3 && !(1 in revSparse) && revSparse[2] === 1, "reverse sparse");
					const revLike = { length: 3, 0: "a", 2: "c" };
					Array.prototype.reverse.call(revLike);
					assert(revLike[0] === "c" && !(1 in revLike) && revLike[2] === "a", "reverse array-like");

					// 8. sort: default lexicographic, custom comparator, stability, undefined vs holes
					assert(JSON.stringify([10, 2, 1, 20].sort()) === "[1,10,2,20]", "sort default lex");
					assert(JSON.stringify([10, 2, 1, 20].sort((a, b) => a - b)) === "[1,2,10,20]", "sort numeric");
					const stab = [{ k: 1, v: "a" }, { k: 2, v: "b" }, { k: 1, v: "c" }, { k: 2, v: "d" }];
					stab.sort((a, b) => a.k - b.k);
					assert(stab.map(x => x.v).join("") === "acbd", "sort stability");
					const sortSparse = [3, undefined, 1, , 2];
					sortSparse.sort();
					assert(sortSparse[0] === 1 && sortSparse[1] === 2 && sortSparse[2] === 3 && (3 in sortSparse) && sortSparse[3] === undefined && !(4 in sortSparse), "sort undefined before holes");
					assertThrows(() => [1, 2].sort(123), TypeError, "sort invalid comparefn");

					// 9. null / undefined receivers throw TypeError
					for (const name of ["slice", "splice", "map", "flatMap", "filter", "copyWithin", "reverse", "sort"]) {
						assertThrows(() => Array.prototype[name].call(null, () => true), TypeError, name + " null");
						assertThrows(() => Array.prototype[name].call(undefined, () => true), TypeError, name + " undefined");
					}

					var sessionOk = "alive";
					sessionOk;
				`,
			})
			if res.Error != "" || res.Result != "alive" {
				t.Fatalf("legitimate semantics check failed (mode=%s): err=%q res=%#v", mode, res.Error, res.Result)
			}

			// Trigger RangeError and verify persistent session recovers cleanly.
			rBad := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				TimeoutMs: 500,
				Code:      `Array.from({length: 5000000})`,
			})
			if !strings.Contains(rBad.Error, "RangeError") {
				t.Fatalf("expected RangeError, got: %+v", rBad)
			}

			rRecover := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				TimeoutMs: 5000,
				Code:      `({ sessionOk, arr: Array.from([1, 2, 3]).map(x => x * 10) })`,
			})
			if rRecover.Error != "" {
				t.Fatalf("session recovery failed (mode=%s): %+v", mode, rRecover)
			}
			m := rRecover.Result.(map[string]any)
			if m["sessionOk"] != "alive" {
				t.Fatalf("unexpected recovered state: %+v", m)
			}
		})
	}
}


func TestBuiltinAllocLimitsApplyReflectAndStringConstructors(t *testing.T) {
	dir := t.TempDir()
	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	oversizedCases := []struct {
		name        string
		code        string
		timeoutMs   int
		wantBuiltin string
	}{
		{
			name:        "Function.prototype.apply_array_like",
			code:        `(function(){ return arguments.length; }).apply(null, {length: 3000000})`,
			timeoutMs:   500,
			wantBuiltin: "Function.prototype.apply",
		},
		{
			name:        "Reflect.apply_array_like",
			code:        `Reflect.apply(function(){ return arguments.length; }, null, {length: 2500000})`,
			timeoutMs:   500,
			wantBuiltin: "Reflect.apply",
		},
		{
			name:        "Reflect.construct_array_like",
			code:        `Reflect.construct(function(){ this.n = arguments.length; }, {length: 2500000}).n`,
			timeoutMs:   500,
			wantBuiltin: "Reflect.construct",
		},
		{
			name:        "String.fromCharCode.apply_typed_array",
			code:        `String.fromCharCode.apply(null, new Uint8Array(5000000)).length`,
			timeoutMs:   500,
			wantBuiltin: "Function.prototype.apply",
		},
		{
			name:        "String.fromCodePoint.apply_typed_array",
			code:        `String.fromCodePoint.apply(null, new Uint16Array(2500000).fill(0x20AC)).length`,
			timeoutMs:   500,
			wantBuiltin: "Function.prototype.apply",
		},
		{
			name:        "Array.of.apply_array_like",
			code:        `Array.of.apply(Array, {length: 2500000}).length`,
			timeoutMs:   500,
			wantBuiltin: "Function.prototype.apply",
		},
		{
			name:        "Reflect.apply_typed_array",
			code:        `Reflect.apply(function(){ return arguments.length; }, null, new Uint8Array(200000))`,
			timeoutMs:   500,
			wantBuiltin: "Reflect.apply",
		},
		{
			name:        "Reflect.construct_typed_array",
			code:        `Reflect.construct(function(){ this.n = arguments.length; }, new Uint8Array(200000)).n`,
			timeoutMs:   500,
			wantBuiltin: "Reflect.construct",
		},
		{
			name:        "apply_shadowed_length_on_typed_array",
			code:        `const ta = new Uint8Array(1); Object.defineProperty(ta, "length", { value: 3000000 }); (function(){ return arguments.length; }).apply(null, ta)`,
			timeoutMs:   500,
			wantBuiltin: "Function.prototype.apply",
		},
		{
			name:        "apply_infinity_length",
			code:        `(function(){ return arguments.length; }).apply(null, {length: Infinity})`,
			timeoutMs:   500,
			wantBuiltin: "Function.prototype.apply",
		},
	}

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		for _, tc := range oversizedCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       dir,
					ReadOnly:  readOnly,
					TimeoutMs: tc.timeoutMs,
					Code:      tc.code,
				})
				elapsed := time.Since(start)
				if res.Error == "" {
					t.Fatalf("expected RangeError for %s, got result: %#v", tc.name, res.Result)
				}
				if !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("expected RangeError for %s, got: %s", tc.name, res.Error)
				}
				if !strings.Contains(res.Error, tc.wantBuiltin) {
					t.Fatalf("expected builtin %q in error for %s, got: %s", tc.wantBuiltin, tc.name, res.Error)
				}
				if !strings.Contains(res.Error, limitStr) {
					t.Fatalf("expected limit %q in error for %s, got: %s", limitStr, tc.name, res.Error)
				}
				if elapsed > time.Duration(tc.timeoutMs)*time.Millisecond {
					t.Fatalf("%s overran timeoutMs (%dms): took %v", tc.name, tc.timeoutMs, elapsed)
				}
			})
		}

		t.Run(mode+"/legitimate_semantics_and_edge_cases", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  readOnly,
				TimeoutMs: 2000,
				Code: `
					function assert(cond, msg) {
						if (!cond) throw new Error("assertion failed: " + msg);
					}
					function assertThrows(fn, errType, msg) {
						let threw = false;
						try { fn(); } catch (e) {
							threw = true;
							if (errType && !(e instanceof errType)) {
								throw new Error("wrong error type for " + msg + ": " + e);
							}
						}
						if (!threw) throw new Error("expected throw: " + msg);
					}

					// Function.prototype.apply: omitted, null, undefined, array, array-like, TypedArray
					function sum(a, b) { return (this ? this.base : 0) + (a || 0) + (b || 0); }
					assert(sum.apply({ base: 10 }) === 10, "apply omitted argArray");
					assert(sum.apply({ base: 10 }, null) === 10, "apply null argArray");
					assert(sum.apply({ base: 10 }, undefined) === 10, "apply undefined argArray");
					assert(sum.apply({ base: 10 }, [3, 4]) === 17, "apply array");
					assert(sum.apply({ base: 10 }, { length: 2, 0: 5, 1: 6 }) === 21, "apply array-like");
					assert(sum.apply({ base: 10 }, new Uint8Array([7, 8])) === 25, "apply TypedArray");
					assert(sum.apply({ base: 10 }, { length: NaN }) === 10, "apply NaN length");
					assert(sum.apply({ base: 10 }, { length: -5 }) === 10, "apply negative length");

					// Primitives and non-callable this must throw TypeError
					assertThrows(() => sum.apply(null, 123), TypeError, "apply number argArray");
					assertThrows(() => sum.apply(null, "abc"), TypeError, "apply string argArray");
					assertThrows(() => Function.prototype.apply.call({}, null, { length: 3000000 }), TypeError, "apply non-callable this");
assertThrows(() => Function.prototype.apply.call({}, null, { length: 200000000 }), TypeError, "apply non-callable this huge length");
assertThrows(() => Function.prototype.apply.call({}, null, new Uint8Array(2000000)), TypeError, "apply non-callable this typed array");

					// Malicious TOCTOU length getter must be read only once
					let applyReads = 0;
					const applyArg = { 0: 9, get length() { return ++applyReads === 1 ? 1 : 3000000; } };
					assert(sum.apply({ base: 1 }, applyArg) === 10 && applyReads === 1, "apply TOCTOU single length read");

					// Reflect.apply
					assert(Reflect.apply(sum, { base: 20 }, [1, 2]) === 23, "Reflect.apply normal");
					let raReads = 0;
					const raArg = { 0: 4, get length() { return ++raReads === 1 ? 1 : 3000000; } };
					assert(Reflect.apply(sum, { base: 20 }, raArg) === 24 && raReads === 1, "Reflect.apply TOCTOU single length read");
					assertThrows(() => Reflect.apply({}, null, []), TypeError, "Reflect.apply non-callable target");
					assertThrows(() => Reflect.apply(sum, null, null), TypeError, "Reflect.apply null argList");
					assertThrows(() => Reflect.apply(sum, null, undefined), TypeError, "Reflect.apply undefined argList");
					assertThrows(() => Reflect.apply(sum, null, 42), TypeError, "Reflect.apply primitive argList");

					// Reflect.construct with and without newTarget
					function Base(x, y) {
						this.total = x + y;
						this.nt = new.target;
					}
					function Sub() {}
					const c1 = Reflect.construct(Base, [3, 5]);
					assert(c1 instanceof Base && c1.total === 8 && c1.nt === Base, "Reflect.construct 2 args");
					const c2 = Reflect.construct(Base, [4, 6], Sub);
					assert(c2 instanceof Sub && !(c2 instanceof Base) && c2.total === 10 && c2.nt === Sub, "Reflect.construct newTarget");

					let rcReads = 0;
					const rcArg = { 0: 7, 1: 8, get length() { return ++rcReads === 1 ? 2 : 3000000; } };
					const c3 = Reflect.construct(Base, rcArg, Sub);
					assert(c3 instanceof Sub && c3.total === 15 && rcReads === 1, "Reflect.construct TOCTOU single length read");

					assertThrows(() => Reflect.construct({}, []), TypeError, "Reflect.construct non-ctor target");
					assertThrows(() => Reflect.construct(Base, [], undefined), TypeError, "Reflect.construct undefined newTarget");
					assertThrows(() => Reflect.construct(Base, [], {}), TypeError, "Reflect.construct non-ctor newTarget");
					assertThrows(() => Reflect.construct(Base, null), TypeError, "Reflect.construct null argList");

					// Internal constructWithTarget for ArrayBuffer / TypedArray subclasses still works
					class SubBuf extends ArrayBuffer {}
					const sb = new SubBuf(16);
					assert(sb instanceof SubBuf && sb instanceof ArrayBuffer && sb.byteLength === 16, "SubBuf subclass");
					class SubU8 extends Uint8Array {}
					const su = new SubU8([1, 2, 3]);
					assert(su instanceof SubU8 && su instanceof Uint8Array && su.length === 3 && su[2] === 3, "SubU8 subclass");

					// String.fromCharCode and String.fromCodePoint valid usage
					assert(String.fromCharCode() === "", "fromCharCode empty");
					assert(String.fromCharCode(65, 66, 0x20AC) === "AB€", "fromCharCode BMP");
					assert(String.fromCodePoint() === "", "fromCodePoint empty");
					assert(String.fromCodePoint(65, 0x20AC, 0x1F600) === "A€😀", "fromCodePoint emoji");
					assertThrows(() => String.fromCodePoint(-1), RangeError, "fromCodePoint negative");
					assertThrows(() => String.fromCodePoint(0x110000), RangeError, "fromCodePoint out of range");

					true;
				`,
			})
			if res.Error != "" || res.Result != true {
				t.Fatalf("legitimate apply/Reflect/String checks failed (mode=%s): err=%q res=%#v", mode, res.Error, res.Result)
			}
		})
	}
}

func TestStringStaticConstructorsExactByteCap(t *testing.T) {
	vm := goja.New()
	installBuiltinAllocLimits(vm, 64, nil)

	val, err := vm.RunString(`
		function assert(cond, msg) {
			if (!cond) throw new Error("assertion failed: " + msg);
		}
		function assertRangeErr(fn, wantSubstr, msg) {
			let err = null;
			try { fn(); } catch (e) { err = e; }
			if (!(err instanceof RangeError)) {
				throw new Error("expected RangeError for " + msg + ", got: " + err);
			}
			if (wantSubstr && !String(err).includes(wantSubstr)) {
				throw new Error("expected " + wantSubstr + " in error for " + msg + ", got: " + err);
			}
		}

		// Build direct call arguments (not via .apply, which has maxApplyArgs(64) = 4).
		function callDirect(fnName, count, codeVal) {
			let args = "";
			for (let i = 0; i < count; i++) {
				if (i > 0) args += ",";
				args += String(codeVal);
			}
			return eval(fnName + "(" + args + ")");
		}

		// String.fromCharCode: 64 ASCII bytes fits, 65 exceeds
		assert(callDirect("String.fromCharCode", 64, 65).length === 64, "fromCharCode 64 ASCII");
		assertRangeErr(() => callDirect("String.fromCharCode", 65, 65), "String.fromCharCode", "fromCharCode 65 ASCII");

		// String.fromCharCode: 32 Latin-1 chars (64 bytes UTF-8 & UTF-16) fits, 33 exceeds
		assert(callDirect("String.fromCharCode", 32, 0xE9).length === 32, "fromCharCode 32 Latin-1");
		assertRangeErr(() => callDirect("String.fromCharCode", 33, 0xE9), "String.fromCharCode", "fromCharCode 33 Latin-1");

		// String.fromCharCode: 21 Euro signs (63 bytes UTF-8) fits, 22 (66 bytes UTF-8) exceeds
		assert(callDirect("String.fromCharCode", 21, 0x20AC).length === 21, "fromCharCode 21 Euro");
		assertRangeErr(() => callDirect("String.fromCharCode", 22, 0x20AC), "String.fromCharCode", "fromCharCode 22 Euro");

		// Side-effecting valueOf near threshold must be invoked only once per arg
		let calls = 0;
		const mk = () => ({ valueOf() { calls++; return 65; } });
		const objs = [];
		for (let i = 0; i < 30; i++) objs.push(mk());
		const s = String.fromCharCode(
			objs[0], objs[1], objs[2], objs[3], objs[4], objs[5], objs[6], objs[7], objs[8], objs[9],
			objs[10], objs[11], objs[12], objs[13], objs[14], objs[15], objs[16], objs[17], objs[18], objs[19],
			objs[20], objs[21], objs[22], objs[23], objs[24], objs[25], objs[26], objs[27], objs[28], objs[29]
		);
		assert(s.length === 30 && calls === 30, "fromCharCode valueOf called once per arg");

		// String.fromCodePoint: 64 ASCII fits, 65 exceeds
		assert(callDirect("String.fromCodePoint", 64, 65).length === 64, "fromCodePoint 64 ASCII");
		assertRangeErr(() => callDirect("String.fromCodePoint", 65, 65), "String.fromCodePoint", "fromCodePoint 65 ASCII");

		// String.fromCodePoint: 16 emoji (64 bytes UTF-8 & UTF-16) fits, 17 exceeds
		assert(callDirect("String.fromCodePoint", 16, 0x1F600).length === 32, "fromCodePoint 16 emoji");
		assertRangeErr(() => callDirect("String.fromCodePoint", 17, 0x1F600), "String.fromCodePoint", "fromCodePoint 17 emoji");

		// Invalid code point near threshold still throws RangeError
		assertRangeErr(() => callDirect("String.fromCodePoint", 20, -1), "Invalid code point", "fromCodePoint invalid");

		true;
	`)
	if err != nil || val.Export() != true {
		t.Fatalf("String static constructor boundary test failed: err=%v val=%v", err, val)
	}
}

func TestBoundedObjectAndReflectIntrospectionBuiltins(t *testing.T) {
	tmp := t.TempDir()

	oversizedCases := []struct {
		name        string
		code        string
		wantBuiltin string
	}{
		{"Object.keys_string", `Object.keys("a".repeat(1200000)).length`, "Object.keys"},
		{"Object.values_string", `Object.values("a".repeat(1200000)).length`, "Object.values"},
		{"Object.entries_string", `Object.entries("a".repeat(1200000)).length`, "Object.entries"},
		{"Object.getOwnPropertyNames_string", `Object.getOwnPropertyNames("a".repeat(1200000)).length`, "Object.getOwnPropertyNames"},
		{"Object.getOwnPropertyDescriptors_string", `Object.getOwnPropertyDescriptors("a".repeat(300000))`, "Object.getOwnPropertyDescriptors"},
		{"Object.assign_string", `Object.assign({}, "a".repeat(400000))`, "Object.assign"},
		{"Object.assign_multi_source_strings", `Object.assign({}, "a".repeat(150000), "b".repeat(150000))`, "Object.assign"},
		{"Reflect.ownKeys_boxed_string", `Reflect.ownKeys(Object("a".repeat(1200000))).length`, "Reflect.ownKeys"},
		{"Object.keys_uint8array", `Object.keys(new Uint8Array(1200000)).length`, "Object.keys"},
		{"Object.values_uint8array", `Object.values(new Uint8Array(1200000)).length`, "Object.values"},
		{"Object.entries_uint8array", `Object.entries(new Uint8Array(400000)).length`, "Object.entries"},
		{"Object.getOwnPropertyNames_uint8array", `Object.getOwnPropertyNames(new Uint8Array(1200000)).length`, "Object.getOwnPropertyNames"},
		{"Object.getOwnPropertyDescriptors_uint8array", `Object.getOwnPropertyDescriptors(new Uint8Array(200000))`, "Object.getOwnPropertyDescriptors"},
		{"Object.assign_uint8array", `Object.assign({}, new Uint8Array(300000))`, "Object.assign"},
		{"Reflect.ownKeys_uint8array", `Reflect.ownKeys(new Uint8Array(1200000)).length`, "Reflect.ownKeys"},
	}

	for _, tc := range oversizedCases {
		t.Run("oversized/"+tc.name, func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 500,
				Code:      tc.code,
			})
			elapsed := time.Since(start)
			if !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, tc.wantBuiltin) {
				t.Fatalf("expected RangeError mentioning %s, got res=%#v err=%q (elapsed=%v)", tc.wantBuiltin, res.Result, res.Error, elapsed)
			}
		})
	}

	t.Run("es6_semantics_and_small_objects", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				function assert(cond, msg) {
					if (!cond) throw new Error("assert failed: " + msg);
				}
				function assertTypeError(fn, msg) {
					let err = null;
					try { fn(); } catch (e) { err = e; }
					assert(err instanceof TypeError, "expected TypeError for " + msg + ", got: " + err);
				}

				const sym = Symbol("s");
				const obj = { a: 1, b: 2 };
				Object.defineProperty(obj, "hidden", { value: 3, enumerable: false, configurable: true });
				obj[sym] = 4;

				assert(JSON.stringify(Object.keys(obj)) === '["a","b"]', "Object.keys normal");
				assert(JSON.stringify(Object.values(obj)) === '[1,2]', "Object.values normal");
				assert(JSON.stringify(Object.entries(obj)) === '[["a",1],["b",2]]', "Object.entries normal");
				assert(JSON.stringify(Object.getOwnPropertyNames(obj)) === '["a","b","hidden"]', "Object.getOwnPropertyNames normal");

				const descs = Object.getOwnPropertyDescriptors(obj);
				assert(descs.a.value === 1 && descs.a.enumerable === true, "descs.a");
				assert(descs.hidden.value === 3 && descs.hidden.enumerable === false, "descs.hidden");
				assert(descs[sym].value === 4 && descs[sym].enumerable === true, "descs[sym]");

				const own = Reflect.ownKeys(obj);
				assert(own.length === 4 && own[0] === "a" && own[1] === "b" && own[2] === "hidden" && own[3] === sym, "Reflect.ownKeys normal");

				// Object.assign skips null/undefined and copies symbols + strings
				const assigned = Object.assign({ x: 0 }, null, undefined, obj, 42, true, "hi");
				assert(assigned.x === 0 && assigned.a === 1 && assigned.b === 2 && assigned[sym] === 4, "Object.assign fields");
				assert(assigned.hidden === undefined, "Object.assign skips non-enumerable");
				assert(assigned["0"] === "h" && assigned["1"] === "i", "Object.assign string source");

				// Sparse array must not false-positive
				const sparse = new Array(2000000);
				assert(Object.keys(sparse).length === 0, "sparse array keys");
				assert(Object.values(sparse).length === 0, "sparse array values");
				assert(Object.entries(sparse).length === 0, "sparse array entries");

				// ES6 TypeError edge cases
				assertTypeError(() => Object.keys(null), "Object.keys(null)");
				assertTypeError(() => Object.keys(undefined), "Object.keys(undefined)");
				assertTypeError(() => Object.values(null), "Object.values(null)");
				assertTypeError(() => Object.entries(undefined), "Object.entries(undefined)");
				assertTypeError(() => Object.getOwnPropertyNames(null), "Object.getOwnPropertyNames(null)");
				assertTypeError(() => Object.getOwnPropertyDescriptors(undefined), "Object.getOwnPropertyDescriptors(undefined)");
				assertTypeError(() => Object.assign(null, { a: 1 }), "Object.assign(null)");
				assertTypeError(() => Reflect.ownKeys("abc"), "Reflect.ownKeys(string primitive)");
				assertTypeError(() => Reflect.ownKeys(123), "Reflect.ownKeys(number)");
				assertTypeError(() => Reflect.ownKeys(null), "Reflect.ownKeys(null)");
				assertTypeError(() => Reflect.ownKeys(undefined), "Reflect.ownKeys(undefined)");

				// Non-string primitives return [] for Object.keys/values/entries/names
				assert(Object.keys(123).length === 0, "Object.keys(123)");
				assert(Object.values(true).length === 0, "Object.values(true)");
				assert(Object.entries(Symbol("x")).length === 0, "Object.entries(sym)");
				assert(Object.getOwnPropertyNames(42).length === 0, "Object.getOwnPropertyNames(42)");

				// Object.assign throws TypeError on read-only target property
				const frozen = Object.freeze({ a: 1 });
				assertTypeError(() => Object.assign(frozen, { a: 2 }), "Object.assign frozen target");

				true;
			`,
		})
		if res.Error != "" || res.Result != true {
			t.Fatalf("ES6 semantics check failed: err=%q res=%#v", res.Error, res.Result)
		}
	})

	t.Run("small_budget_general_objects_arrays_and_proxies", func(t *testing.T) {
		vm := goja.New()
		// 1024 bytes -> keys/values/names/ownKeys max=64, entries max=21, assign max=16, descs max=8
		installBuiltinAllocLimits(vm, 1024, nil)

		val, err := vm.RunString(`
			function assert(cond, msg) {
				if (!cond) throw new Error("assert failed: " + msg);
			}
			function assertRangeErr(fn, wantBuiltin, msg) {
				let err = null;
				try { fn(); } catch (e) { err = e; }
				assert(err instanceof RangeError, "expected RangeError for " + msg + ", got: " + err);
				assert(String(err).includes(wantBuiltin), "expected " + wantBuiltin + " in " + err);
			}

			// Plain object with 70 keys exceeds keysMax (64)
			const bigObj = {};
			for (let i = 0; i < 70; i++) bigObj["k" + i] = i;
			assertRangeErr(() => Object.keys(bigObj), "Object.keys", "bigObj keys");
			assertRangeErr(() => Object.values(bigObj), "Object.values", "bigObj values");
			assertRangeErr(() => Object.entries(bigObj), "Object.entries", "bigObj entries");
			assertRangeErr(() => Object.getOwnPropertyNames(bigObj), "Object.getOwnPropertyNames", "bigObj names");
			assertRangeErr(() => Object.getOwnPropertyDescriptors(bigObj), "Object.getOwnPropertyDescriptors", "bigObj descs");
			assertRangeErr(() => Object.assign({}, bigObj), "Object.assign", "bigObj assign");
			assertRangeErr(() => Reflect.ownKeys(bigObj), "Reflect.ownKeys", "bigObj ownKeys");

			// Multi-source Object.assign cumulative limit (10 + 10 = 20 > 16)
			const s1 = {}, s2 = {};
			for (let i = 0; i < 10; i++) { s1["a" + i] = i; s2["b" + i] = i; }
			assert(Object.keys(Object.assign({}, s1)).length === 10, "single source within cap");
			assertRangeErr(() => Object.assign({}, s1, s2), "Object.assign", "multi-source cumulative cap");

			// Dense array exceeding entriesMax (21) and descsMax (8)
			const denseArr = [];
			for (let i = 0; i < 30; i++) denseArr.push(i);
			assert(Object.keys(denseArr).length === 30, "denseArr within keysMax");
			assertRangeErr(() => Object.entries(denseArr), "Object.entries", "denseArr entries");
			assertRangeErr(() => Object.getOwnPropertyDescriptors(denseArr), "Object.getOwnPropertyDescriptors", "denseArr descs");
			assertRangeErr(() => Object.assign({}, denseArr), "Object.assign", "denseArr assign");

			// Proxy around bigObj still bounded
			const proxyBig = new Proxy(bigObj, {});
			assertRangeErr(() => Object.keys(proxyBig), "Object.keys", "proxy keys");
			assertRangeErr(() => Object.getOwnPropertyDescriptors(proxyBig), "Object.getOwnPropertyDescriptors", "proxy descs");
			assertRangeErr(() => Reflect.ownKeys(proxyBig), "Reflect.ownKeys", "proxy ownKeys");

			// Proxy with small target works normally
			const proxySmall = new Proxy({ a: 1, b: 2 }, {});
			assert(Object.keys(proxySmall).length === 2, "proxySmall keys");
			assert(Object.entries(proxySmall).length === 2, "proxySmall entries");
			assert(Object.assign({}, proxySmall).b === 2, "proxySmall assign");

			true;
		`)
		if err != nil || val.Export() != true {
			t.Fatalf("small budget object/reflect test failed: err=%v val=%v", err, val)
		}
	})
}
