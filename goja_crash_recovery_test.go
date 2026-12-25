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
		setServerDefaultCwd("")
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
		TimeoutMs: 10000,
		Code: `
			var checks = [];
			var fns = [
				function() { "a".repeat(1e9); },
				function() { "a".padStart(1e9, "x"); },
				function() { "a".padEnd(1e9, "x"); },
				function() { new Array(1e7).join("aaaa"); },
				function() { new ArrayBuffer(1e9); },
				function() { new Uint8Array(1e9); },
				function() { const s = "a".repeat(8192); s.replaceAll("a", "b".repeat(4096)); },
				function() { const s = "a".repeat(8192); s.replace(/a/g, "b".repeat(4096)); },
				function() { new Uint8Array(1024 * 1024).join("x".repeat(32)); },
				function() { let o = {a: "x".repeat(1024)}; for (let i = 0; i < 15; i++) o = {x: o, y: o}; JSON.stringify(o); },
				function() { const s = "a".repeat(8 * 1024 * 1024); s.concat(s, s); },
				function() { new Array(2 * 1024 * 1024).fill(1); },
				function() { "a".repeat(2 * 1024 * 1024).split(""); },
				function() { const b = new Array(512 * 1024).fill(1); b.concat(b, b, b); },
				function() { const r = new Array(1024).fill(1); new Array(2048).fill(r).flat(); }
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
		{name: "delete_replaceAll", code: `delete String.prototype.replaceAll; const s = "a".repeat(8192); s.replaceAll("a", "b".repeat(4096))`},
		{name: "overwrite_replace", code: `String.prototype.replace = function() { return "bypassed"; }; const s = "a".repeat(8192); s.replace(/a/g, "b".repeat(4096))`},
		{name: "overwrite_RegExp_Symbol_replace", code: `RegExp.prototype[Symbol.replace] = function() { return "bypassed"; }; const s = "a".repeat(8192); s.replace(/a/g, "b".repeat(4096))`},
		{name: "delete_TypedArray_join", code: `delete Object.getPrototypeOf(Uint8Array.prototype).join; new Uint8Array(1024 * 1024).join("x".repeat(32))`},
		{name: "overwrite_JSON_stringify", code: `JSON.stringify = function() { return "bypassed"; }; let o = {a: "x".repeat(1024)}; for (let i = 0; i < 15; i++) o = {x: o, y: o}; JSON.stringify(o)`},
		{name: "delete_String_concat", code: `delete String.prototype.concat; const s = "a".repeat(8 * 1024 * 1024); s.concat(s, s)`},
		{name: "overwrite_Array_fill", code: `Array.prototype.fill = function() { return []; }; new Array(2 * 1024 * 1024).fill(1)`},
		{name: "delete_String_split", code: `delete String.prototype.split; "a".repeat(2 * 1024 * 1024).split("")`},
		{name: "overwrite_Array_concat", code: `Array.prototype.concat = function() { return []; }; const b = new Array(512 * 1024).fill(1); b.concat(b, b, b)`},
		{name: "overwrite_Array_flat", code: `Array.prototype.flat = function() { return []; }; const r = new Array(1024).fill(1); new Array(2048).fill(r).flat()`},
	}

	for _, tc := range bypassCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 2000,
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

				// %TypedArray%.prototype.join
				assert(new Uint8Array([1, 2, 3]).join("-") === "1-2-3", "Uint8Array.join");
				assert(new Int32Array([10, -20]).join() === "10,-20", "Int32Array.join default");
				assert(new Uint8Array(0).join(",") === "", "Uint8Array.join empty");
				assertThrows(function() { Object.getPrototypeOf(Uint8Array.prototype).join.call({}); }, TypeError, "TypedArray.join non-typedarray");

				// String.prototype.concat
				assert("hello".concat(" ", "world", "!") === "hello world!", "String.concat");
				assert("abc".concat() === "abc", "String.concat no args");
				assert("a".concat(1, null, undefined) === "a1nullundefined", "String.concat coerce");

				// String.prototype.replace & replaceAll & RegExp[Symbol.replace]
				assert("foo bar foo".replace("foo", "baz") === "baz bar foo", "String.replace literal");
				assert("foo bar foo".replaceAll("foo", "baz") === "baz bar baz", "String.replaceAll literal");
				assert("abc".replaceAll("", "-") === "-a-b-c-", "String.replaceAll empty search");
				assert("foo bar".replace("bar", "[$&|$\x60|$'|$$]") === "foo [bar|foo ||$]", "String.replace $ patterns");
				assert("a1 b2".replace(/([a-z])(\d)/g, "$2$1") === "1a 2b", "RegExp.replace capture groups");
				assert("a1 b2".replace(/([a-z])(\d)/g, function(m, c, d, idx) { return c.toUpperCase() + d + "@" + idx; }) === "A1@0 B2@3", "RegExp.replace function");
				assert("foo".replace("o", function(m, idx) { return m.toUpperCase() + idx; }) === "fO1o", "String.replace function");
				assertThrows(function() { "abc".replaceAll(/a/, "b"); }, TypeError, "replaceAll non-global regex");

				// String.prototype.split & RegExp[Symbol.split]
				assert(JSON.stringify("a,b,c".split(",")) === '["a","b","c"]', "String.split comma");
				assert(JSON.stringify("a,b,c".split(",", 2)) === '["a","b"]', "String.split limit");
				assert(JSON.stringify("a,b,c".split(",", 0)) === '[]', "String.split limit 0");
				assert(JSON.stringify("abc".split("")) === '["a","b","c"]', "String.split empty");
				assert(JSON.stringify("".split(",")) === '[""]', "String.split empty str non-empty sep");
				assert(JSON.stringify("".split("")) === '[]', "String.split empty str empty sep");
				assert(JSON.stringify("a1b2c".split(/(\d)/)) === '["a","1","b","2","c"]', "RegExp.split capturing group");
				assert(JSON.stringify("a1b2c".split(/\d/, 2)) === '["a","b"]', "RegExp.split limit");

				// Array.prototype.fill
				assert(JSON.stringify([1, 2, 3, 4].fill(0, 1, 3)) === "[1,0,0,4]", "Array.fill range");
				assert(JSON.stringify([1, 2, 3].fill(9, -2)) === "[1,9,9]", "Array.fill negative start");
				assert(JSON.stringify([1, 2, 3].fill(9, 2, 1)) === "[1,2,3]", "Array.fill empty range");

				// Array.prototype.concat
				assert(JSON.stringify([1, 2].concat([3, 4], 5)) === "[1,2,3,4,5]", "Array.concat basic");
				var nonSpread = [3, 4];
				nonSpread[Symbol.isConcatSpreadable] = false;
				assert(JSON.stringify([1].concat(nonSpread)) === "[1,[3,4]]", "Array.concat non-spreadable");
				var sparseConcat = [1, , 3].concat([4]);
				assert(sparseConcat.length === 4 && !(1 in sparseConcat) && sparseConcat[3] === 4, "Array.concat sparse hole");

				// Array.prototype.flat
				assert(JSON.stringify([1, [2, [3, [4]]]].flat()) === "[1,2,[3,[4]]]", "Array.flat default depth");
				assert(JSON.stringify([1, [2, [3, [4]]]].flat(2)) === "[1,2,3,[4]]", "Array.flat depth 2");
				assert(JSON.stringify([1, [2, [3, [4]]]].flat(Infinity)) === "[1,2,3,4]", "Array.flat Infinity");
				assert(JSON.stringify([1, , [2, , 3]].flat()) === "[1,2,3]", "Array.flat skips holes");

				// JSON.stringify
				assert(JSON.stringify({ a: 1, b: "x\n\"y", c: [true, false, null, undefined, NaN, Infinity, -0] }) === '{"a":1,"b":"x\\n\\"y","c":[true,false,null,null,null,null,0]}', "JSON.stringify primitives");
				assert(JSON.stringify(undefined) === undefined, "JSON.stringify undefined");
				assert(JSON.stringify({ a: 1, b: 2, c: 3 }, ["c", "a"]) === '{"c":3,"a":1}', "JSON.stringify array replacer");
				assert(JSON.stringify({ a: 1, b: 2 }, function(k, v) { return k === "b" ? undefined : v; }) === '{"a":1}', "JSON.stringify fn replacer");
				assert(JSON.stringify({ a: 1 }, null, 2) === '{\n  "a": 1\n}', "JSON.stringify space number");
				assert(JSON.stringify({ a: 1 }, null, "\t") === '{\n\t"a": 1\n}', "JSON.stringify space string");
				assert(JSON.stringify({ toJSON: function() { return { ok: true }; } }) === '{"ok":true}', "JSON.stringify toJSON");
				assert(JSON.stringify([new Number(5), new String("hi"), new Boolean(false)]) === '[5,"hi",false]', "JSON.stringify boxed primitives");
				assertThrows(function() { var cyc = {}; cyc.self = cyc; JSON.stringify(cyc); }, TypeError, "JSON.stringify circular");
				assertThrows(function() { JSON.stringify(1n); }, TypeError, "JSON.stringify BigInt");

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

		for _, badCode := range []string{
			`"a".repeat(1e9)`,
			`new Uint8Array(1e9)`,
			`new Array(1e7).join("aaaa")`,
			`(() => { const s = "a".repeat(8192); return s.replaceAll("a", "b".repeat(4096)); })()`,
			`(() => { const s = "a".repeat(8192); return s.replace(/a/g, "b".repeat(4096)); })()`,
			`new Uint8Array(1024 * 1024).join("x".repeat(32))`,
			`(() => { let o = {a: "x".repeat(1024)}; for (let i = 0; i < 15; i++) o = {x: o, y: o}; return JSON.stringify(o); })()`,
			`(() => { const s = "a".repeat(8 * 1024 * 1024); return s.concat(s, s); })()`,
			`new Array(2 * 1024 * 1024).fill(1)`,
			`"a".repeat(2 * 1024 * 1024).split("")`,
			`(() => { const b = new Array(512 * 1024).fill(1); return b.concat(b, b, b); })()`,
			`(() => { const r = new Array(1024).fill(1); return new Array(2048).fill(r).flat(); })()`,
		} {
			rBad := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				SessionId: sessID,
				TimeoutMs: 2000,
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

func TestBuiltinAllocLimitsRemainingNineBuiltins(t *testing.T) {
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
