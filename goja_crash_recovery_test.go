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
