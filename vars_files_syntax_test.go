package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodeExecVarsRawTextAndSessionIsolation(t *testing.T) {
	tmp := t.TempDir()
	goSrc := "package model\n\ntype User struct {\n\tID string `json:\"id\"`\n\tNote string `json:\"note\"` // ${notInterpolated}\n}\n"

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Vars: map[string]any{
			"model": goSrc,
			"meta":  map[string]any{"pkg": "model", "tags": []any{"a", "b"}},
		},
		Code: `
			const { model, meta } = vars;
			fs.write("model.go", model);
			print("keys=" + Object.keys(vars).sort().join(","));
			print("pkg=" + meta.pkg + " tags=" + meta.tags.join("+") + " arr=" + Array.isArray(meta.tags));
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !strings.Contains(res.Stdout, "keys=meta,model") || !strings.Contains(res.Stdout, "pkg=model tags=a+b arr=true") {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
	got := mustReadFile(t, filepath.Join(tmp, "model.go"))
	if string(got) != goSrc {
		t.Fatalf("file content mismatch:\ngot:  %q\nwant: %q", string(got), goSrc)
	}

	// Session isolation: Turn 1 vars must not leak into Turn 2 without vars.
	sid := "vars-isolation-" + t.Name()
	r1 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Vars:      map[string]any{"secret": "turn1"},
		Code:      `var saved = vars.secret; print("t1=" + vars.secret);`,
	})
	if r1.Error != "" || !strings.Contains(r1.Stdout, "t1=turn1") {
		t.Fatalf("turn 1 failed: err=%q stdout=%q", r1.Error, r1.Stdout)
	}
	r2 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Code:      `print("t2=" + typeof vars.secret + ",saved=" + saved + ",keys=" + Object.keys(vars).length);`,
	})
	if r2.Error != "" || !strings.Contains(r2.Stdout, "t2=undefined,saved=turn1,keys=0") {
		t.Fatalf("turn 2 failed: err=%q stdout=%q", r2.Error, r2.Stdout)
	}
}

func TestCodeExecFilesStagingDryRunRollbackAndNoCode(t *testing.T) {
	tmp := t.TempDir()
	goFile := "package demo\n\ntype Item struct {\n\tName string `json:\"name\"`\n}\n"
	mdFile := "# Demo\n\n```ts\nconst s = `hi ${name}`;\n```\n"

	// 1. files without code + dryRun: true -> computes diffs without touching disk.
	dry := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DryRun:   true,
		DiffMode: "stat",
		Files: map[string]string{
			"demo/item.go": goFile,
			"README.md":    mdFile,
		},
	})
	if dry.Error != "" {
		t.Fatalf("dryRun files failed: %s", dry.Error)
	}
	if !dry.DryRun || len(dry.EditedFiles) != 2 || len(dry.Diffs) != 2 {
		t.Fatalf("expected 2 dryRun diffs, got: %+v", dry)
	}
	if _, err := os.Stat(filepath.Join(tmp, "README.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dryRun should not write README.md to disk")
	}

	// 2. files without code (real atomic commit) with diffMode: stat.
	wr := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Files: map[string]string{
			"demo/item.go": goFile,
			"README.md":    mdFile,
		},
	})
	if wr.Error != "" {
		t.Fatalf("files write failed: %s", wr.Error)
	}
	if len(wr.EditedFiles) != 2 || wr.EditedFiles[0] != "README.md" || wr.EditedFiles[1] != "demo/item.go" {
		t.Fatalf("expected sorted editedFiles, got: %+v", wr.EditedFiles)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "demo/item.go")); err != nil || string(b) != goFile {
		t.Fatalf("demo/item.go mismatch: err=%v got=%q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "README.md")); err != nil || string(b) != mdFile {
		t.Fatalf("README.md mismatch: err=%v got=%q", err, string(b))
	}

	// 3. files + code: code sees staged content, can edit it, and exposes global files.
	combo := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Files: map[string]string{
			"notes.txt": "line1\nOLD_TOKEN\nline3\n",
		},
		Code: `
			print("hasGlobal=" + (typeof files["notes.txt"] === "string"));
			fs.edit("notes.txt", "OLD_TOKEN", "NEW_TOKEN");
			print("staged=" + fs.read("notes.txt").trim());
		`,
	})
	if combo.Error != "" {
		t.Fatalf("files+code failed: %s", combo.Error)
	}
	if !strings.Contains(combo.Stdout, "hasGlobal=true") || !strings.Contains(combo.Stdout, "NEW_TOKEN") {
		t.Fatalf("unexpected stdout: %q", combo.Stdout)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "notes.txt")); err != nil || !strings.Contains(string(b), "NEW_TOKEN") {
		t.Fatalf("notes.txt not updated: err=%v got=%q", err, string(b))
	}

	// 4. files + code throwing error -> atomic rollback leaves disk untouched.
	rollback := runCodeExec(ExecRequest{
		Cwd: tmp,
		Files: map[string]string{
			"should_not_exist.txt": "boom",
		},
		Code: `throw new Error("abort after staging");`,
	})
	if rollback.Error == "" || !rollback.RolledBack {
		t.Fatalf("expected atomic rollback, got: %+v", rollback)
	}
	if _, err := os.Stat(filepath.Join(tmp, "should_not_exist.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rolled back file must not exist on disk")
	}

	// 5. files + code with SyntaxError + atomic: false -> syntax check runs before staging so nothing is written.
	atomicFalse := false
	synFail := runCodeExec(ExecRequest{
		Cwd:    tmp,
		Atomic: &atomicFalse,
		Files: map[string]string{
			"never_written.txt": "nope",
		},
		Code: "const x = );",
	})
	if synFail.Error == "" || !strings.Contains(synFail.Error, "SyntaxError") {
		t.Fatalf("expected SyntaxError, got: %+v", synFail)
	}
	if _, err := os.Stat(filepath.Join(tmp, "never_written.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("syntax error must prevent staging files even when atomic=false")
	}

	// 6. files + fs.revert() restores pre-call disk state.
	rev := runCodeExec(ExecRequest{
		Cwd: tmp,
		Files: map[string]string{
			"notes.txt": "overwritten",
		},
		Code: `fs.commit(); fs.revert();`,
	})
	if rev.Error != "" {
		t.Fatalf("revert failed: %s", rev.Error)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "notes.txt")); err != nil || !strings.Contains(string(b), "NEW_TOKEN") {
		t.Fatalf("expected fs.revert to restore notes.txt, got: %q", string(b))
	}
}

func TestCodeExecFilesSecurityAndSessionBehavior(t *testing.T) {
	tmp := t.TempDir()

	// 1. code_read rejects files parameter.
	ro := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Files:    map[string]string{"a.txt": "nope"},
		Code:     `print("hi")`,
	})
	if ro.Error == "" || !strings.Contains(ro.Error, "disabled in read-only mode") {
		t.Fatalf("expected read-only rejection for files, got: %+v", ro)
	}

	// 2. Path traversal in files is blocked and rolls back earlier valid entries.
	esc := runCodeExec(ExecRequest{
		Cwd: tmp,
		Files: map[string]string{
			"aaa_valid.txt": "hello",
			"../escape.txt": "evil",
		},
	})
	if esc.Error == "" || !strings.Contains(esc.Error, "../escape.txt") {
		t.Fatalf("expected path escape error, got: %+v", esc)
	}
	if _, err := os.Stat(filepath.Join(tmp, "aaa_valid.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("atomic rollback should prevent writing aaa_valid.txt on later files error")
	}

	// 3. Bare git metadata decoy planted across multiple files keys is blocked when allowShell=false.
	noShell := false
	decoy := runCodeExec(ExecRequest{
		Cwd:        tmp,
		AllowShell: &noShell,
		Files: map[string]string{
			"decoy/HEAD":      "ref: refs/heads/main\n",
			"decoy/objects/x": "obj",
			"decoy/refs/y":    "ref",
			"decoy/config":    "[core]\n\tbare = true\n",
		},
	})
	if decoy.Error == "" || !strings.Contains(decoy.Error, "allowShell=false") {
		t.Fatalf("expected bare-git decoy write via files to be blocked, got: %+v", decoy)
	}

	// 4. Persistent session: server-bound files clears on next turn without files,
	// while user-declared `var files = ...` persists across turns when req.Files is omitted.
	sid := "files-sess-" + t.Name()
	s1 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Files:     map[string]string{"one.txt": "1"},
		Code:      `print("s1=" + files["one.txt"]);`,
	})
	if s1.Error != "" || !strings.Contains(s1.Stdout, "s1=1") {
		t.Fatalf("s1 failed: %+v", s1)
	}
	s2 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Code:      `print("s2=" + typeof files); var files = ["kept"];`,
	})
	if s2.Error != "" || !strings.Contains(s2.Stdout, "s2=undefined") {
		t.Fatalf("expected server-bound files to clear on s2, got: %+v", s2)
	}
	s3 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Code:      `print("s3=" + files.join(","));`,
	})
	if s3.Error != "" || !strings.Contains(s3.Stdout, "s3=kept") {
		t.Fatalf("expected user-declared files variable to persist on s3, got: %+v", s3)
	}
}

func TestMCPCodeExecVarsAndFilesViaJSONRPC(t *testing.T) {
	tmp := t.TempDir()
	args := map[string]any{
		"cwd":      tmp,
		"diffMode": "stat",
		"files": map[string]string{
			"pkg/a.go": "package pkg\n\ntype A struct { X int `json:\"x\"` }\n",
		},
		"vars": map[string]any{
			"b": "package pkg\n\ntype B struct { Y int `json:\"y\"` }\n",
		},
		"code": `fs.write("pkg/b.go", vars.b); print("ok");`,
	}
	paramsB, _ := json.Marshal(map[string]any{"name": "code_exec", "arguments": args})
	resp := handleRPCJob(rpcJob{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call", Params: paramsB}})
	if resp == nil || resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp)
	}
	resultMap := resp.Result.(map[string]any)
	if isErr, _ := resultMap["isError"].(bool); isErr {
		t.Fatalf("expected success, got: %+v", resultMap)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "pkg/a.go")); err != nil || !strings.Contains(string(b), "`json:\"x\"`") {
		t.Fatalf("pkg/a.go mismatch: err=%v got=%q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "pkg/b.go")); err != nil || !strings.Contains(string(b), "`json:\"y\"`") {
		t.Fatalf("pkg/b.go mismatch: err=%v got=%q", err, string(b))
	}
}

func TestCodeExecFilesRejectsQuotedAndControlCharPaths(t *testing.T) {
	tmp := t.TempDir()

	// 1. Mis-serialized quoted key with slashes fails fast even with atomic=false and writes nothing.
	atomicFalse := false
	quotedKey := `"internal/cli/apicheck/foo.go"`
	res := runCodeExec(ExecRequest{
		Cwd:    tmp,
		Atomic: &atomicFalse,
		Files: map[string]string{
			"000_valid.txt": "should not be written",
			quotedKey:       "package apicheck\n",
		},
	})
	if res.Error == "" || !strings.Contains(res.Error, "literal double quote") || !strings.Contains(res.Error, "vars") {
		t.Fatalf("expected literal double quote error with vars hint, got: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(tmp, "000_valid.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-validation must prevent writing earlier valid files even when atomic=false")
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty workspace after rejected files key, err=%v entries=%v", err, entries)
	}

	// 2. Embedded quote inside a path segment is also rejected (including in dryRun mode).
	dryQuoted := runCodeExec(ExecRequest{
		Cwd:    tmp,
		DryRun: true,
		Files: map[string]string{
			`internal/cli/"foo.go"`: "package cli\n",
		},
	})
	if dryQuoted.Error == "" || !strings.Contains(dryQuoted.Error, "literal double quote") {
		t.Fatalf("expected dryRun rejection for embedded quote, got: %+v", dryQuoted)
	}

	// 3. Control characters (NUL, LF, CR, TAB, DEL, C1) are rejected with zero disk writes.
	ctrlCases := []struct {
		name string
		key  string
	}{
		{"nul", "internal/foo\x00.go"},
		{"lf", "internal/foo\n.go"},
		{"cr", "internal/foo\r.go"},
		{"tab", "internal/\tfoo.go"},
		{"del", "internal/foo\x7f.go"},
		{"c1", "internal/foo\u0085.go"},
	}
	for _, tc := range ctrlCases {
		ctrlRes := runCodeExec(ExecRequest{
			Cwd:    tmp,
			Atomic: &atomicFalse,
			Files: map[string]string{
				"000_before.txt": "nope",
				tc.key:           "data",
			},
		})
		if ctrlRes.Error == "" || !strings.Contains(ctrlRes.Error, "control character") {
			t.Fatalf("%s: expected control character error, got: %+v", tc.name, ctrlRes)
		}
		if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
			t.Fatalf("%s: expected empty workspace, err=%v entries=%v", tc.name, err, entries)
		}
	}

	// 4. Empty / whitespace-only keys are rejected.
	for _, emptyKey := range []string{"", "   "} {
		emptyRes := runCodeExec(ExecRequest{
			Cwd:   tmp,
			Files: map[string]string{emptyKey: "data"},
		})
		if emptyRes.Error == "" || !strings.Contains(emptyRes.Error, "empty path") {
			t.Fatalf("key %q: expected empty path error, got: %+v", emptyKey, emptyRes)
		}
	}

	// 5. Persistent session: rejected files key does not bind `files` global in the session VM.
	sid := "files-reject-sess-" + t.Name()
	badSess := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Files:     map[string]string{quotedKey: "bad"},
		Code:      `print("should not run");`,
	})
	if badSess.Error == "" {
		t.Fatalf("expected error on bad session files key")
	}
	followSess := runCodeExec(ExecRequest{
		Cwd:       tmp,
		SessionId: sid,
		Code:      `print("type=" + typeof files);`,
	})
	if followSess.Error != "" || !strings.Contains(followSess.Stdout, "type=undefined") {
		t.Fatalf("expected files global to remain unbound after rejection, got: %+v", followSess)
	}

	// 6. JSON-RPC tools/call returns isError=true for mis-serialized quoted key and writes nothing.
	args := map[string]any{
		"cwd": tmp,
		"files": map[string]string{
			quotedKey: "package apicheck\n",
		},
	}
	paramsB, _ := json.Marshal(map[string]any{"name": "code_exec", "arguments": args})
	resp := handleRPCJob(rpcJob{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("99"), Method: "tools/call", Params: paramsB}})
	if resp == nil || resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp)
	}
	resultMap := resp.Result.(map[string]any)
	if isErr, _ := resultMap["isError"].(bool); !isErr {
		t.Fatalf("expected isError=true for quoted files key, got: %+v", resultMap)
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty workspace after RPC rejection, err=%v entries=%v", err, entries)
	}

	// 7. Workaround via simple vars keys + fs.write works cleanly with nested paths containing '/'.
	varsRes := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Vars: map[string]any{
			"a": "package apicheck\n\ntype Rule struct { Name string `json:\"name\"` }\n",
			"b": "package apicheck\n\nfunc Check() bool { return true }\n",
		},
		Code: `
			fs.write("internal/cli/apicheck/foo.go", vars.a);
			fs.write("internal/cli/apicheck/bar.go", vars.b);
		`,
	})
	if varsRes.Error != "" {
		t.Fatalf("vars + fs.write failed: %+v", varsRes)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "internal/cli/apicheck/foo.go")); err != nil || !strings.Contains(string(b), "`json:\"name\"`") {
		t.Fatalf("foo.go mismatch: err=%v got=%q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "internal/cli/apicheck/bar.go")); err != nil || !strings.Contains(string(b), "func Check()") {
		t.Fatalf("bar.go mismatch: err=%v got=%q", err, string(b))
	}
}

func TestGojaSyntaxErrorShowsOffendingLineSnippet(t *testing.T) {
	tmp := t.TempDir()

	// 1. Multi-line parser syntax error shows surrounding 3 lines with > marker and ^ caret.
	code := strings.Join([]string{
		"const a = 1;",
		"const b = 2;",
		"const c = foo(",
		"  bar(1, 2))",
		"  );",
		"const d = 4;",
	}, "\n")
	res := runCodeExec(ExecRequest{Cwd: tmp, Code: code})
	if res.Error == "" {
		t.Fatalf("expected SyntaxError")
	}
	for _, want := range []string{
		"SyntaxError",
		"4 |   bar(1, 2))",
		"> 5 |   );",
		"^",
		"6 | const d = 4;",
		"[hint: Goja runs synchronous ES6",
	} {
		if !strings.Contains(res.Error, want) {
			t.Fatalf("expected %q in syntax error output, got:\n%s", want, res.Error)
		}
	}

	// 2. CompilerSyntaxError (duplicate let) includes offending line snippet.
	dupRes := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: strings.Join([]string{
			"let x = 1;",
			"const y = 2;",
			"let x = 3;",
			"print(x);",
		}, "\n"),
	})
	if !strings.Contains(dupRes.Error, "> 3 | let x = 3;") || !strings.Contains(dupRes.Error, "2 | const y = 2;") {
		t.Fatalf("expected snippet around line 3 for duplicate let, got:\n%s", dupRes.Error)
	}

	// 3. Top-level return + syntax error (IIFE fallback) adjusts line numbers back to user script lines.
	iifeRes := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: strings.Join([]string{
			"if (false) return 1;",
			"const ok = 2;",
			"const bad = );",
			"const after = 4;",
		}, "\n"),
	})
	if !strings.Contains(iifeRes.Error, "Line 3:") || !strings.Contains(iifeRes.Error, "> 3 | const bad = );") {
		t.Fatalf("expected IIFE fallback to report user line 3, got:\n%s", iifeRes.Error)
	}

	// 4. EOF error on trailing newline clamps cleanly to last lines.
	eofRes := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: "function f() {\n  const x = 1;\n",
	})
	if !strings.Contains(eofRes.Error, "function f() {") || !strings.Contains(eofRes.Error, "const x = 1;") {
		t.Fatalf("expected EOF syntax error snippet, got:\n%s", eofRes.Error)
	}

	// 5. Very long offending line is windowed around the error column.
	longLine := "var s = \"" + strings.Repeat("a", 300) + "\"; const bad = );"
	longRes := runCodeExec(ExecRequest{Cwd: tmp, Code: longLine})
	if !strings.Contains(longRes.Error, "...") || !strings.Contains(longRes.Error, "const bad = );") || !strings.Contains(longRes.Error, "^") {
		t.Fatalf("expected windowed snippet for long line, got:\n%s", longRes.Error)
	}

	// 6. Runtime SyntaxError (JSON.parse) must NOT attach a bogus snippet from req.Code.
	rtRes := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: "const raw = \"{bad\";\nJSON.parse(raw);",
	})
	if !strings.Contains(rtRes.Error, "SyntaxError") {
		t.Fatalf("expected runtime SyntaxError from JSON.parse, got:\n%s", rtRes.Error)
	}
	if strings.Contains(rtRes.Error, "> 1 | ") || strings.Contains(rtRes.Error, "> 2 | ") {
		t.Fatalf("runtime JSON.parse SyntaxError should not attach source snippet, got:\n%s", rtRes.Error)
	}

	// 7. code_read syntax errors also show line snippet without suggesting vars/files write hint.
	roSyn := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     "const a = 1;\nconst b = );\nconst c = 3;",
	})
	if !strings.Contains(roSyn.Error, "> 2 | const b = );") || strings.Contains(roSyn.Error, "vars/files") {
		t.Fatalf("unexpected code_read syntax error output:\n%s", roSyn.Error)
	}
}

func TestCodeExecFilesArrayFormAndNullRejection(t *testing.T) {
	tmp := t.TempDir()

	// 1. Canonical array form [{path, content}] avoids '/' in JSON object keys and handles Go backticks cleanly.
	goSrc := "package server\n\nimport \"strings\"\n\nfunc hasQuote(s string) bool {\n\treturn strings.HasSuffix(s, `\"`)\n}\n"
	args := map[string]any{
		"cwd":      tmp,
		"diffMode": "stat",
		"files": []map[string]any{
			{"path": "internal/server/budget_test.go", "content": goSrc},
		},
		"code": `print("len=" + files["internal/server/budget_test.go"].length);`,
	}
	paramsB, _ := json.Marshal(map[string]any{"name": "code_exec", "arguments": args})
	resp := handleRPCJob(rpcJob{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("10"), Method: "tools/call", Params: paramsB}})
	if resp == nil || resp.Error != nil {
		t.Fatalf("unexpected RPC error for array files: %+v", resp)
	}
	resMap := resp.Result.(map[string]any)
	if isErr, _ := resMap["isError"].(bool); isErr {
		t.Fatalf("expected array files success, got: %+v", resMap)
	}
	got, err := os.ReadFile(filepath.Join(tmp, "internal/server/budget_test.go"))
	if err != nil || string(got) != goSrc {
		t.Fatalf("array files write mismatch: err=%v got=%q", err, string(got))
	}

	// 2. Legacy map form with null value (serializer placeholder bug) must fail loudly and write NOTHING.
	nullTmp := t.TempDir()
	nullParams := []byte(`{"name":"code_exec","arguments":{"cwd":` + string(mustJSONBytes(t, nullTmp)) + `,"files":{"internal_placeholder":null},"code":"return { ok: true };"}}`)
	nullResp := handleRPCJob(rpcJob{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("11"), Method: "tools/call", Params: nullParams}})
	if nullResp == nil || nullResp.Error == nil {
		t.Fatalf("expected RPC invalid-arguments error for null files value, got: %+v", nullResp)
	}
	if !strings.Contains(nullResp.Error.Message, "value is null") || !strings.Contains(nullResp.Error.Message, "vars") {
		t.Fatalf("expected actionable null error with vars/array hint, got: %q", nullResp.Error.Message)
	}
	if entries, err := os.ReadDir(nullTmp); err != nil || len(entries) != 0 {
		t.Fatalf("null files value must not create placeholder files on disk, err=%v entries=%v", err, entries)
	}

	// 3. Array form rejects duplicate paths and null content.
	dupParams := []byte(`{"name":"code_exec","arguments":{"cwd":` + string(mustJSONBytes(t, nullTmp)) + `,"files":[{"path":"a.go","content":"package a\n"},{"path":"a.go","content":"package b\n"}]}}`)
	dupResp := handleRPCJob(rpcJob{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("12"), Method: "tools/call", Params: dupParams}})
	if dupResp == nil || dupResp.Error == nil || !strings.Contains(dupResp.Error.Message, "duplicate path") {
		t.Fatalf("expected duplicate path error, got: %+v", dupResp)
	}

	nullArrParams := []byte(`{"name":"code_exec","arguments":{"cwd":` + string(mustJSONBytes(t, nullTmp)) + `,"files":[{"path":"a.go","content":null}]}}`)
	nullArrResp := handleRPCJob(rpcJob{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("13"), Method: "tools/call", Params: nullArrParams}})
	if nullArrResp == nil || nullArrResp.Error == nil || !strings.Contains(nullArrResp.Error.Message, "content") {
		t.Fatalf("expected null content error, got: %+v", nullArrResp)
	}
}

func TestGrepMaxMatchesAliases(t *testing.T) {
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "a.go"), "package a\n// hit 1\n// hit 2\n// hit 3\n")

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var g1 = fs.grep("hit", ".", { maxMatches: 2 });
			var g2 = fs.grepMany(["hit"], ".", { maxMatchesPerPattern: 2 });
			return { g1: g1.length, g2: g2[0].hits.length, g2Trunc: g2[0].truncated };
		`,
	})
	if res.Error != "" {
		t.Fatalf("expected maxMatches/maxMatchesPerPattern aliases to work, got: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok || m["g1"] != int64(2) || m["g2"] != int64(2) || m["g2Trunc"] != true {
		t.Fatalf("unexpected grep alias result: %#v", res.Result)
	}
}

func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return b
}
