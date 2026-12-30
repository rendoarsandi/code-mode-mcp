package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodeExecGlobGrepReadEditAndDryRun(t *testing.T) {
	tmp := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmp, "src"))
	mustWriteFile(t, filepath.Join(tmp, "src", "app.js"), "const a = 1;\n// TODO fix bug\nconst b = 2;\n")

	// 1. Glob + Grep + Read + DryRun Edit
	res := runCodeExec(ExecRequest{
		Cwd:    tmp,
		DryRun: true,
		Code: `
			var files = fs.glob("**/*.js");
			var hits = fs.grep("TODO", "**/*.js");
			var editRes = fs.edit("src/app.js", "const a = 1;", "const a = 42;");
			print("files=" + files.join(","));
			print("hits=" + hits.length + " line=" + hits[0].line);
			({ changed: editRes.changed, occurrences: editRes.occurrences });
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !strings.Contains(res.Stdout, "files=src/app.js") || !strings.Contains(res.Stdout, "hits=1 line=2") {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
	if len(res.Diffs) != 1 || !strings.Contains(res.Diffs[0], "+const a = 42;") {
		t.Fatalf("expected dryRun diff, got: %#v", res.Diffs)
	}
	// Verify disk untouched on dryRun
	disk, _ := os.ReadFile(filepath.Join(tmp, "src", "app.js"))
	if !strings.Contains(string(disk), "const a = 1;") {
		t.Fatalf("dryRun modified disk!")
	}

	// 2. Real edit defaults to diffMode="stat" (low-token one-line summary)
	res2 := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.edit("src/app.js", "const a = 1;", "const a = 99;");`,
	})
	if res2.Error != "" {
		t.Fatalf("unexpected error: %s", res2.Error)
	}
	if len(res2.Diffs) != 1 || res2.Diffs[0] != "src/app.js (+1/-1 lines)" {
		t.Fatalf("expected default stat diff, got: %#v", res2.Diffs)
	}
	disk2, _ := os.ReadFile(filepath.Join(tmp, "src", "app.js"))
	if !strings.Contains(string(disk2), "const a = 99;") {
		t.Fatalf("real edit did not persist: %s", string(disk2))
	}

	// 2b. Explicit diffMode="auto" returns compact ±3-line unified diff for small edits
	resAuto := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "auto",
		Code:     `fs.edit("src/app.js", "const a = 99;", "const a = 97;");`,
	})
	if resAuto.Error != "" {
		t.Fatalf("unexpected error: %s", resAuto.Error)
	}
	if len(resAuto.Diffs) != 1 || !strings.Contains(resAuto.Diffs[0], "+const a = 97;") || !strings.Contains(resAuto.Diffs[0], " // TODO fix bug") {
		t.Fatalf("expected auto compact diff with surrounding context, got: %#v", resAuto.Diffs)
	}

	// 3. Explicit diffMode="stat" returns one-line summary
	resStat := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Code:     `fs.edit("src/app.js", "const a = 97;", "const a = 98;");`,
	})
	if resStat.Error != "" || len(resStat.Diffs) != 1 || resStat.Diffs[0] != "src/app.js (+1/-1 lines)" {
		t.Fatalf("expected stat diff, got err=%q diffs=%#v", resStat.Error, resStat.Diffs)
	}

	// 4. diffMode="none" omits diffs
	res3 := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "none",
		Code:     `fs.edit("src/app.js", "const a = 98;", "const a = 100;");`,
	})
	if res3.Error != "" || len(res3.Diffs) != 0 {
		t.Fatalf("expected no diffs with diffMode=none, got err=%q diffs=%#v", res3.Error, res3.Diffs)
	}
}

func TestEditStrictnessMultiEditAndPerHunkDiff(t *testing.T) {
	tmp := t.TempDir()
	// Build a 160-line file with two identical "if (flag) run();" lines far apart
	var lines []string
	for i := 1; i <= 160; i++ {
		switch i {
		case 5, 155:
			lines = append(lines, "if (flag) run();")
		default:
			lines = append(lines, "const line_"+string(rune('a'+(i%26)))+" = "+strings.Repeat("x", 1)+";")
		}
	}
	orig := strings.Join(lines, "\n") + "\n"
	fp := filepath.Join(tmp, "big.js")
	mustWriteFile(t, fp, orig)

	// 1. Unmatched target throws by default with target preview
	res := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.edit("big.js", "NO_SUCH_TEXT", "X");`,
	})
	if !strings.Contains(res.Error, `"NO_SUCH_TEXT" not found`) {
		t.Fatalf("expected target preview + not found error, got: %+v", res)
	}

	// 2. Unmatched target succeeds silently with { optional: true }
	resOpt := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.edit("big.js", "NO_SUCH_TEXT", "X", { optional: true });`,
	})
	if resOpt.Error != "" {
		t.Fatalf("expected optional edit to succeed, got: %s", resOpt.Error)
	}

	// 3. Ambiguous (>1 match) throws by default
	resAmb := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.edit("big.js", "if (flag) run();", "if (flag) runFast();");`,
	})
	if !strings.Contains(resAmb.Error, "matched 2 times") || !strings.Contains(resAmb.Error, "at lines ") {
		t.Fatalf("expected ambiguity error with line numbers, got: %+v", resAmb)
	}
	rbRendered := formatExecResult(ExecResult{
		RolledBack:           true,
		CompletedBeforeError: []string{`fs.edit("a.js")`},
		Error:                "TypeError: Object has no member 'list'",
		DurationMs:           5,
	})
	if !strings.Contains(rbRendered, "[rolled back before error (no files changed):") {
		t.Fatalf("expected honest rolled-back label, got:\n%s", rbRendered)
	}
	if !strings.Contains(rbRendered, "TypeError: Object has no member 'list'") {
		t.Fatalf("expected raw missing-member error, got:\n%s", rbRendered)
	}
	if strings.Contains(rbRendered, "fs.glob") {
		t.Fatalf("did not expect obsolete fs.glob hint for missing 'list' member, got:\n%s", rbRendered)
	}

	// 4. Ambiguous succeeds with { replaceAll: true } AND reports exact per-hunk (+2/-2 lines), NOT (+151/-151)!
	resAll := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Code:     `fs.edit("big.js", "if (flag) run();", "if (flag) runFast();", { replaceAll: true });`,
	})
	if resAll.Error != "" {
		t.Fatalf("expected replaceAll to succeed, got: %s", resAll.Error)
	}
	if len(resAll.Diffs) != 1 || resAll.Diffs[0] != "big.js (+2/-2 lines)" {
		t.Fatalf("expected exact per-hunk stat 'big.js (+2/-2 lines)', got: %#v", resAll.Diffs)
	}

	// 5. Atomic multi-edit: fails cleanly on 2nd edit without modifying disk
	beforeAtomic, _ := os.ReadFile(fp)
	resFailMulti := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `fs.edit("big.js", [
			{ target: "if (flag) runFast();", replacement: "if (flag) runV2();", replaceAll: true },
			{ target: "DOES_NOT_EXIST", replacement: "OOPS" }
		]);`,
	})
	if !strings.Contains(resFailMulti.Error, `edit[1] target "DOES_NOT_EXIST" not found`) {
		t.Fatalf("expected edit[1] error with target preview, got: %+v", resFailMulti)
	}
	afterFailAtomic, _ := os.ReadFile(fp)
	if string(afterFailAtomic) != string(beforeAtomic) {
		t.Fatalf("failed atomic multi-edit modified disk!")
	}

	// 6. Atomic multi-edit succeeds when all match
	resOkMulti := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "compact",
		Code: `fs.edit("big.js", [
			{ target: "if (flag) runFast();", replacement: "if (flag) runV2();", replaceAll: true },
			{ target: "MISSING_OPT", replacement: "NOOP", optional: true }
		]);`,
	})
	if resOkMulti.Error != "" {
		t.Fatalf("expected atomic multi-edit to succeed, got: %s", resOkMulti.Error)
	}
	if len(resOkMulti.Diffs) != 1 || strings.Count(resOkMulti.Diffs[0], "@@ -") != 2 {
		t.Fatalf("expected 2 separate unified hunks in compact diff, got: %#v", resOkMulti.Diffs)
	}
}

func TestGrepValidationAndReadFn(t *testing.T) {
	tmp := t.TempDir()
	js := `// header
function syncCoopLobby(lobby, myPeerId) {
  const isHost = lobby.hostId === myPeerId;
  if (isHost) {
    return "HOST";
  }
  return "GUEST";
}
// footer
`
	py := `def helper(x):
    if x > 0:
        return x * 2
    return 0

def next_fn():
    pass
`
	_ = os.WriteFile(filepath.Join(tmp, "ui.js"), []byte(js), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "util.py"), []byte(py), 0644)

	// 1. fs.grep accepts JS RegExp literals with /i flag
	resRe := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.grep(/ishost/i, "**/*.js");`,
	})
	if resRe.Error != "" {
		t.Fatalf("expected RegExp grep to work, got: %s", resRe.Error)
	}
	raw, _ := json.Marshal(resRe.Result)
	if !strings.Contains(string(raw), `"line":3`) || !strings.Contains(string(raw), `"line":4`) {
		t.Fatalf("expected case-insensitive hits on lines 3 & 4, got: %s", string(raw))
	}

	// 2. fs.grep detects swapped (filePath, regex) arguments and throws a helpful error
	resSwap := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.grep("ui.js", "isHost");`,
	})
	if !strings.Contains(resSwap.Error, "arguments look swapped") {
		t.Fatalf("expected swapped-arg error, got: %+v", resSwap)
	}

	// 3. fs.grep rejects non-string/non-RegExp first argument
	resBad := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.grep(123, "*.js");`,
	})
	if !strings.Contains(resBad.Error, "must be a string or RegExp") {
		t.Fatalf("expected type error on numeric regex, got: %+v", resBad)
	}

	// 4. fs.readFn extracts full JS function with line numbers
	resFn := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `var r = fs.readFn("ui.js", "syncCoopLobby"); print(r.text); r;`,
	})
	if resFn.Error != "" {
		t.Fatalf("readFn JS failed: %s", resFn.Error)
	}
	if !strings.Contains(resFn.Stdout, "2: function syncCoopLobby") || !strings.Contains(resFn.Stdout, "8: }") {
		t.Fatalf("expected full JS function body, got:\n%s", resFn.Stdout)
	}

	// 5. fs.readFn extracts full Python function
	resPy := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `var r = fs.readFn("util.py", "helper"); print(r.text); r;`,
	})
	if resPy.Error != "" {
		t.Fatalf("readFn Python failed: %s", resPy.Error)
	}
	if !strings.Contains(resPy.Stdout, "1: def helper(x):") || !strings.Contains(resPy.Stdout, "4:     return 0") {
		t.Fatalf("expected full Python function body, got:\n%s", resPy.Stdout)
	}

	// 6. fs.readFn returns ranked suggestions when symbol is slightly misnamed
	_ = os.WriteFile(filepath.Join(tmp, "room.js"), []byte(`
function createPlayerForPeer(peer) { return peer; }
function startMatch() {}
function broadcastLobby() {}
`), 0644)
	resMiss := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.readFn("room.js", "createPlayerEntity");`,
	})
	if resMiss.Error != "" {
		t.Fatalf("readFn miss unexpected error: %s", resMiss.Error)
	}
	missJSON, _ := json.Marshal(resMiss.Result)
	if !strings.Contains(string(missJSON), `"found":false`) || !strings.Contains(string(missJSON), `"createPlayerForPeer"`) {
		t.Fatalf("expected suggestions containing createPlayerForPeer, got: %s", string(missJSON))
	}
}

func TestSandboxGuards(t *testing.T) {
	tmp := t.TempDir()

	// 1. Path escape blocked
	res := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.read("../../etc/passwd")`,
	})
	if !strings.Contains(res.Error, "escapes workspace root") {
		t.Fatalf("expected path escape error, got: %+v", res)
	}

	// 2. allowShell=false blocks sh.run
	allow := false
	res2 := runCodeExec(ExecRequest{
		Cwd:        tmp,
		AllowShell: &allow,
		Code:       `sh.run("echo hi")`,
	})
	if !strings.Contains(res2.Error, "sh.run is disabled") {
		t.Fatalf("expected shell disabled error, got: %+v", res2)
	}

	// 3. Timeout interrupts infinite loop
	res3 := runCodeExec(ExecRequest{
		Cwd:       tmp,
		TimeoutMs: 120,
		Code:      `while (true) {}`,
	})
	if !strings.Contains(res3.Error, "timeout") {
		t.Fatalf("expected timeout error, got: %+v", res3)
	}

	// 4. Stdout cap truncates cleanly
	res4 := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 64,
		Code:       `for (var i = 0; i < 100; i++) print("0123456789");`,
	})
	if !res4.Truncated || len(res4.Stdout) > 64 {
		t.Fatalf("expected truncated stdout <= 64 bytes, got len=%d truncated=%v", len(res4.Stdout), res4.Truncated)
	}
}

func TestGlobBraceExpansion(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"**/*.{js,mjs,html,css}", "game/src/main.js", true},
		{"**/*.{js,mjs,html,css}", "serve.mjs", true},
		{"**/*.{js,mjs,html,css}", "game/index.html", true},
		{"**/*.{js,mjs,html,css}", "README.md", false},
		{"{worker,game}/**/*.js", "worker/room-core.js", true},
		{"{worker,game}/**/*.js", "test/foo.js", false},
	}
	for _, tc := range cases {
		if got := compileGlob(tc.pat).matchNormalized(tc.path); got != tc.want {
			t.Errorf("compileGlob(%q).matchNormalized(%q) = %v, want %v", tc.pat, tc.path, got, tc.want)
		}
	}
}

func TestMCPStdioHandshakeAndCall(t *testing.T) {
	dir := t.TempDir()
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":` + mustJSON(dir) + `,"code":"print('hello mcp'); 2 + 2"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := serveStdio(strings.NewReader(input), &out); err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}
	byID := parseRPCResponsesByID(t, out.String())
	if len(byID) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(byID), out.String())
	}
	line3, ok := byID["3"]
	if !ok {
		t.Fatalf("missing response id=3: %s", out.String())
	}
	var resp3 map[string]any
	if err := json.Unmarshal([]byte(line3), &resp3); err != nil {
		t.Fatalf("invalid json resp3: %v", err)
	}
	resObj := resp3["result"].(map[string]any)
	if resObj["isError"] == true {
		t.Fatalf("expected non-error tool call: %s", line3)
	}
	if !strings.Contains(line3, "hello mcp") {
		t.Fatalf("expected hello mcp in output: %s", line3)
	}
}

func TestCrossFileAtomicRollbackAndCommit(t *testing.T) {
	tmp := t.TempDir()
	aPath := filepath.Join(tmp, "a.js")
	bPath := filepath.Join(tmp, "b.js")
	_ = os.WriteFile(aPath, []byte("const a = 1;\n"), 0644)
	_ = os.WriteFile(bPath, []byte("const b = 2;\n"), 0644)

	// 1. File #1 succeeds, file #2 fails -> atomic rollback leaves a.js untouched on disk!
	resFail := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			fs.edit("a.js", "const a = 1;", "const a = 999;");
			fs.edit("b.js", "DOES_NOT_MATCH", "const b = 888;");
		`,
	})
	if resFail.Error == "" || !resFail.RolledBack {
		t.Fatalf("expected error + RolledBack=true, got: %+v", resFail)
	}
	if len(resFail.EditedFiles) != 0 {
		t.Fatalf("expected 0 editedFiles after rollback, got: %#v", resFail.EditedFiles)
	}
	diskA, _ := os.ReadFile(aPath)
	if string(diskA) != "const a = 1;\n" {
		t.Fatalf("rollback failed: a.js was modified on disk: %q", string(diskA))
	}

	// 2. Same-script read sees staged edit + sh.run auto-commits so tests see new files
	resOk := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			fs.edit("a.js", "const a = 1;", "const a = 42;");
			var staged = fs.read("a.js");
			if (staged.indexOf("42") === -1) throw new Error("read did not see staged edit");
			fs.edit("b.js", "const b = 2;", "const b = 84;");
			var shRes = sh.run("cat a.js");
			print("sh=" + shRes.stdout.trim());
		`,
	})
	if resOk.Error != "" || !strings.Contains(resOk.Stdout, "sh=const a = 42;") {
		t.Fatalf("expected atomic commit + sh.run visibility, got: %+v", resOk)
	}
	diskB, _ := os.ReadFile(bPath)
	if string(diskB) != "const b = 84;\n" {
		t.Fatalf("b.js did not persist: %q", string(diskB))
	}
}

func TestCodeReadToolAndEditLines(t *testing.T) {
	tmp := t.TempDir()
	fp := filepath.Join(tmp, "tpl.js")
	_ = os.WriteFile(fp, []byte("const title = 'hi';\nconst msg = `hello ${name}\\nworld`;\nconst end = true;\n"), 0644)

	// 1. code_read via MCP RPC allows read, omits sh (typeof sh === 'undefined'), and blocks writes
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(tmp) + `,"code":"print(fs.readLines('tpl.js', 1, 2)); typeof sh;"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(tmp) + `,"code":"fs.write('hack.txt', 'no');"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(tmp) + `,"code":"sh.run('echo nope');"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := serveStdio(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	byID := parseRPCResponsesByID(t, out.String())
	if len(byID) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(byID))
	}
	if !strings.Contains(byID["1"], "const title") || !strings.Contains(byID["1"], "undefined") || strings.Contains(byID["1"], `"isError":true`) {
		t.Fatalf("expected code_read readLines + typeof sh === 'undefined': %s", byID["1"])
	}
	if !strings.Contains(byID["2"], `"isError":true`) {
		t.Fatalf("expected code_read fs.write to fail: %s", byID["2"])
	}
	if !strings.Contains(byID["3"], `"isError":true`) {
		t.Fatalf("expected code_read sh.run to fail: %s", byID["3"])
	}

	// 2. fs.editLines rejects wrong expectStart
	resBadExpect := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.editLines("tpl.js", 2, 2, "const msg = 'clean';", { expectStart: "WRONG_PREFIX" });`,
	})
	if !strings.Contains(resBadExpect.Error, "does not contain expectStart") {
		t.Fatalf("expected expectStart mismatch error, got: %+v", resBadExpect)
	}

	// 3. fs.editLines replaces line 2 cleanly without escaping template literal target
	resLine := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.editLines("tpl.js", 2, 2, "const msg = 'clean';", { expectStart: "const msg" });`,
	})
	if resLine.Error != "" {
		t.Fatalf("fs.editLines failed: %s", resLine.Error)
	}
	disk, _ := os.ReadFile(fp)
	if string(disk) != "const title = 'hi';\nconst msg = 'clean';\nconst end = true;\n" {
		t.Fatalf("unexpected tpl.js content: %q", string(disk))
	}
}

func TestSymbolsReadFnAtPlainTextAndTruncation(t *testing.T) {
	tmp := t.TempDir()
	js := `// top-level config
const MAX_CHUNKS = 64;
const VIEW_DIST = 8;

class VoxelWorld {
  constructor(seed) {
    this.seed = seed;
  }

  buildMesh(cx, cz) {
    const verts = [];
    if (cx < 0 && cz > 0) {
      verts.push(cx, cz);
    }
    return verts;
  }
}

function helper(a, b) {
  return a + b;
}
`
	mustWriteFile(t, filepath.Join(tmp, "voxel.js"), js)

	// 1. fs.symbols extracts class, methods, and functions with line ranges
	resSyms := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.symbols("voxel.js");`,
	})
	if resSyms.Error != "" {
		t.Fatalf("fs.symbols failed: %s", resSyms.Error)
	}
	symsJSON := marshalCompactNoEscape(resSyms.Result)
	for _, want := range []string{`"name":"VoxelWorld"`, `"kind":"class"`, `"name":"constructor"`, `"name":"buildMesh"`, `"name":"helper"`} {
		if !strings.Contains(symsJSON, want) {
			t.Fatalf("expected %s in symbols output, got: %s", want, symsJSON)
		}
	}

	// 2. fs.readFnAt picks innermost enclosing method (buildMesh), NOT outer VoxelWorld class
	resAt := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `var r = fs.readFnAt("voxel.js", 12); print(r.text); r;`,
	})
	if resAt.Error != "" {
		t.Fatalf("fs.readFnAt failed: %s", resAt.Error)
	}
	atJSON := marshalCompactNoEscape(resAt.Result)
	if !strings.Contains(atJSON, `"found":true`) || !strings.Contains(atJSON, `"symbol":"buildMesh"`) {
		t.Fatalf("expected enclosing method buildMesh, got: %s", atJSON)
	}
	if !strings.Contains(resAt.Stdout, "10:   buildMesh(cx, cz) {") || !strings.Contains(resAt.Stdout, "16:   }") {
		t.Fatalf("expected full buildMesh body, got:\n%s", resAt.Stdout)
	}

	// 3. fs.readFnAt on top-level line returns found:false + numbered fallback context
	resTop := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.readFnAt("voxel.js", 2);`,
	})
	if resTop.Error != "" {
		t.Fatalf("fs.readFnAt top-level failed: %s", resTop.Error)
	}
	topJSON := marshalCompactNoEscape(resTop.Result)
	if !strings.Contains(topJSON, `"found":false`) || !strings.Contains(topJSON, `MAX_CHUNKS`) {
		t.Fatalf("expected found:false with fallback text for top-level line, got: %s", topJSON)
	}

	// 4. Plain-text MCP formatting avoids JSON/HTML escaping (<, >, &) and reports truncation cleanly
	resTrunc := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 64,
		Code:       `for (var i = 0; i < 20; i++) print("0123456789");`,
	})
	if !resTrunc.Truncated || resTrunc.TotalBytes != 220 {
		t.Fatalf("expected truncated=true totalBytes=220, got truncated=%v totalBytes=%d", resTrunc.Truncated, resTrunc.TotalBytes)
	}
	if !strings.HasSuffix(resTrunc.Stdout, "\n") || len(resTrunc.Stdout) != 55 {
		t.Fatalf("expected clean newline-snapped 55 bytes, got len=%d stdout=%q", len(resTrunc.Stdout), resTrunc.Stdout)
	}
	formatted := formatExecResult(resTrunc)
	if !strings.Contains(formatted, "[truncated: showed 55/220 bytes (165 dropped)") {
		t.Fatalf("expected truncation summary in formatted text, got:\n%s", formatted)
	}

	// 5. UTF-8 rune boundary safety on single-line truncation
	resUTF8 := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 10,
		Code:       `print("éééééééé");`,
	})
	if !resUTF8.Truncated || len(resUTF8.Stdout) > 10 || len(resUTF8.Stdout)%2 != 0 {
		t.Fatalf("expected valid UTF-8 prefix <= 10 bytes, got len=%d stdout=%q", len(resUTF8.Stdout), resUTF8.Stdout)
	}

	// 6. MCP stdio response uses plain text without \u003c / \u003e / \u0026 escaping & includes initialize instructions
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(tmp) + `,"code":"print('if (a < b && c > d) {}');"}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := serveStdio(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	byID := parseRPCResponsesByID(t, out.String())
	if len(byID) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(byID))
	}
	var initResp, callResp map[string]any
	_ = json.Unmarshal([]byte(byID["1"]), &initResp)
	_ = json.Unmarshal([]byte(byID["2"]), &callResp)
	initRes := initResp["result"].(map[string]any)
	if instr, ok := initRes["instructions"].(string); !ok || !strings.Contains(instr, "code_read") {
		t.Fatalf("expected initialize instructions mentioning code_read, got: %v", initRes["instructions"])
	}
	callRes := callResp["result"].(map[string]any)
	content := callRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(content, "if (a < b && c > d) {}") || strings.Contains(content, `\u003c`) {
		t.Fatalf("expected unescaped plain-text stdout, got:\n%s", content)
	}
}

func TestHeadTailTruncationOutputCursorOutBudgetAndResultBound(t *testing.T) {
	tmp := t.TempDir()

	// 1. Head + tail preservation when limit >= 512 keeps BOTH start and trailing SUMMARY line!
	res := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 800,
		Code: `
			print("HEADER_START");
			for (var i = 0; i < 60; i++) {
				print("middle-line-" + i + "-payload-abcdefghij");
			}
			print("FINAL_SUMMARY_OK=42");
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !res.Truncated || res.OutputId == "" || res.NextOffset <= 0 {
		t.Fatalf("expected truncated + outputId + nextOffset, got: truncated=%v id=%q next=%d", res.Truncated, res.OutputId, res.NextOffset)
	}
	if len(res.Stdout) > 800 {
		t.Fatalf("expected combined head+tail <= 800 bytes, got %d", len(res.Stdout))
	}
	if !strings.Contains(res.Stdout, "HEADER_START") || !strings.Contains(res.Stdout, "bytes omitted") || !strings.Contains(res.Stdout, "FINAL_SUMMARY_OK=42") {
		t.Fatalf("expected head+tail with omitted marker and trailing summary, got:\n%s", res.Stdout)
	}

	// 2. Continue reading dropped bytes via code_read({ outputId, outputOffset }) without re-running script!
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(tmp) + `,"outputId":` + mustJSON(res.OutputId) + `,"outputOffset":` + mustJSON(res.NextOffset) + `,"maxOutputBytes":1000}}}` + "\n"
	var rpcOut bytes.Buffer
	if err := serveStdio(strings.NewReader(input), &rpcOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rpcOut.String(), "middle-line-") || strings.Contains(rpcOut.String(), `"isError":true`) {
		t.Fatalf("expected cached continuation chunk, got: %s", rpcOut.String())
	}

	// 3. out.{limit,used,remaining,truncated}() lets scripts budget their own output
	resBudget := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 200,
		Code: `
			var lim = out.limit();
			print("0123456789");
			var u1 = out.used();
			var r1 = out.remaining();
			var t1 = out.truncated();
			({ lim: lim, u1: u1, r1: r1, t1: t1 });
		`,
	})
	if resBudget.Error != "" {
		t.Fatalf("out budget helper failed: %s", resBudget.Error)
	}
	bj := marshalCompactNoEscape(resBudget.Result)
	if !strings.Contains(bj, `"lim":200`) || !strings.Contains(bj, `"u1":11`) || !strings.Contains(bj, `"r1":189`) || !strings.Contains(bj, `"t1":false`) {
		t.Fatalf("unexpected out budget result: %s", bj)
	}

	// 4. Returning a huge expression directly is bounded and paginated via outputId
	resBig := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 1200,
		Code:       `var s = ""; for (var i = 0; i < 400; i++) s += "0123456789"; s;`,
	})
	formatted := formatExecResult(resBig)
	if !strings.Contains(formatted, "[result truncated:") || len(formatted) > 1200 {
		t.Fatalf("expected bounded res.Result in formatExecResult, got len=%d:\n%s", len(formatted), formatted[:min(300, len(formatted))])
	}
	if resBig.resultOutputId == "" || !strings.Contains(formatted, `outputId: "`+resBig.resultOutputId+`"`) || !strings.Contains(formatted, "outputOffset:") {
		t.Fatalf("expected outputId continuation hint on truncated return value, got:\n%s", formatted)
	}
	firstLine, _, _ := strings.Cut(formatted, "\n")
	gotFull := strings.TrimPrefix(firstLine, "=> ")
	offset := len(gotFull)
	for offset < 4000 {
		page := runCodeExec(ExecRequest{
			Cwd:          tmp,
			ReadOnly:     true,
			OutputId:     resBig.resultOutputId,
			OutputOffset: offset,
			MaxOutByte:   1200,
		})
		if page.Error != "" {
			t.Fatalf("paging truncated return value at offset %d failed: %s", offset, page.Error)
		}
		gotFull += page.Stdout
		if !page.Truncated {
			break
		}
		offset = page.NextOffset
	}
	wantFull := strings.Repeat("0123456789", 400)
	if gotFull != wantFull {
		t.Fatalf("paged return value mismatch: got len=%d want len=%d", len(gotFull), len(wantFull))
	}

	// 5. Returning a huge single-key object compacts cleanly and caches full JSON for lossless paging from offset 0
	resObj := runCodeExec(ExecRequest{
		Cwd:        tmp,
		MaxOutByte: 1200,
		Code:       `var arr = []; for (var i = 0; i < 120; i++) arr.push({ i: i, v: "item_" + i, meta: { idx: i } }); ({ items: arr });`,
	})
	objFmt := formatExecResult(resObj)
	if resObj.resultOutputId == "" || !strings.Contains(objFmt, `outputId: "`+resObj.resultOutputId+`"`) || !strings.Contains(objFmt, "outputOffset: 0") || len(objFmt) > 1200 {
		t.Fatalf("expected bounded compacted JSON return value with outputOffset: 0, got len=%d id=%q:\n%s", len(objFmt), resObj.resultOutputId, objFmt)
	}
	firstObjLine, _, _ := strings.Cut(objFmt, "\n")
	var compactedObj map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(firstObjLine, "=> ")), &compactedObj); err != nil {
		t.Fatalf("expected compacted single-key object to be valid JSON: %v\n%s", err, firstObjLine)
	}
	if _, ok := compactedObj["items"]; !ok {
		t.Fatalf("expected compacted single-key object to preserve 'items' key, got: %#v", compactedObj)
	}
	gotJSON := ""
	off := 0
	for {
		page := runCodeExec(ExecRequest{
			Cwd:          tmp,
			ReadOnly:     true,
			OutputId:     resObj.resultOutputId,
			OutputOffset: off,
			MaxOutByte:   1200,
		})
		if page.Error != "" {
			t.Fatalf("paging cached JSON return value at offset %d failed: %s", off, page.Error)
		}
		gotJSON += page.Stdout
		if !page.Truncated {
			break
		}
		off = page.NextOffset
	}
	if wantJSON := marshalCompactNoEscape(resObj.Result); gotJSON != wantJSON {
		t.Fatalf("paged JSON return value mismatch: got len=%d want len=%d", len(gotJSON), len(wantJSON))
	}
}

func TestHardenedReadFnCommentsRegexTSGenericsAndMultiMatch(t *testing.T) {
	tmp := t.TempDir()
	ts := `/*
function fakeInsideComment() {
  return "}";
}
*/
export class Engine {
  public async buildMesh(
    cx: number,
    cz: number,
  ): Promise<string> {
    const re = /\{|\}/g;
    const tpl = ` + "`" + `
      } fake closing brace in template
      ${format({ a: 1 })}
    ` + "`" + `;
    /* } fake closing brace in block comment */
    return tpl.replace(re, "");
  }

  render(): void {
    return;
  }
}

export class Overlay {
  render(): void {
    return;
  }
}
`
	goSrc := `package demo

func Map[T any, U any](
	in []T,
	fn func(T) U,
) []U {
	raw := ` + "`" + `
}
func fakeInRawString() {}
` + "`" + `
	_ = raw
	return nil
}
`
	_ = os.WriteFile(filepath.Join(tmp, "engine.ts"), []byte(ts), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "map.go"), []byte(goSrc), 0644)

	// 1. TS multiline method with return type, regex /\{|\}/, template literal, and block comment braces
	resTS := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `var syms = fs.symbols("engine.ts"); var fn = fs.readFn("engine.ts", "buildMesh"); ({ syms: syms, fn: fn });`,
	})
	if resTS.Error != "" {
		t.Fatalf("TS readFn failed: %s", resTS.Error)
	}
	jTS := marshalCompactNoEscape(resTS.Result)
	if strings.Contains(jTS, "fakeInsideComment") {
		t.Fatalf("should skip symbols inside block comment, got: %s", jTS)
	}
	if !strings.Contains(jTS, `"symbol":"buildMesh"`) || !strings.Contains(jTS, `return tpl.replace(re,`) {
		t.Fatalf("expected full buildMesh body past regex/template/comment braces, got: %s", jTS)
	}

	// 2. Multi-match reporting on duplicate method name "render"
	resMulti := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.readFn("engine.ts", "render");`,
	})
	jMulti := marshalCompactNoEscape(resMulti.Result)
	if !strings.Contains(jMulti, `"matches":[20,26]`) {
		t.Fatalf("expected matches:[20,26] for duplicate render methods, got: %s", jMulti)
	}

	// 3. Go generic function with raw backtick string containing "}" and fake func
	resGo := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `var syms = fs.symbols("map.go"); var fn = fs.readFn("map.go", "Map"); ({ syms: syms, fn: fn });`,
	})
	if resGo.Error != "" {
		t.Fatalf("Go generic readFn failed: %s", resGo.Error)
	}
	resGoMap := resGo.Result.(map[string]any)
	symsGo := marshalCompactNoEscape(resGoMap["syms"])
	fnGo := marshalCompactNoEscape(resGoMap["fn"])
	if strings.Contains(symsGo, "fakeInRawString") || strings.Contains(symsGo, `"name":"func"`) {
		t.Fatalf("should only extract real Go func Map, got syms: %s", symsGo)
	}
	if !strings.Contains(fnGo, `"symbol":"Map"`) || !strings.Contains(fnGo, `return nil`) {
		t.Fatalf("expected full generic Go func Map body, got: %s", fnGo)
	}
}

func TestGlobIgnoreGrepFnAndShCheck(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, "src"), 0755)
	_ = os.MkdirAll(filepath.Join(tmp, "vendor"), 0755)
	_ = os.WriteFile(filepath.Join(tmp, "src", "a.js"), []byte("function alpha() {\n  const x = TARGET;\n  const y = TARGET;\n  return x + y;\n}\n"), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "src", "b.js"), []byte("function beta() {\n  return TARGET;\n}\n"), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "vendor", "c.js"), []byte("function ignored() { return TARGET; }\n"), 0644)

	// 1. fs.glob with { maxFiles, ignore } + .truncated
	resGlob := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			var all = fs.glob("**/*.js", { ignore: ["vendor/**"] });
			var capped = fs.glob("**/*.js", { maxFiles: 1, ignore: ["vendor/**"] });
			({ all: all, allTrunc: all.truncated, capLen: capped.length, capTrunc: capped.truncated });
		`,
	})
	if resGlob.Error != "" {
		t.Fatalf("fs.glob opts failed: %s", resGlob.Error)
	}
	jg := marshalCompactNoEscape(resGlob.Result)
	if strings.Contains(jg, "vendor/c.js") || !strings.Contains(jg, `"allTrunc":false`) || !strings.Contains(jg, `"capLen":1`) || !strings.Contains(jg, `"capTrunc":true`) {
		t.Fatalf("unexpected glob opts result: %s", jg)
	}

	// 2. fs.grepFn deduplicates hits inside alpha() and attaches hitLines
	resGrepFn := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			var fns = fs.grepFn(/TARGET/, "**/*.js", { ignore: ["vendor/**"], maxFns: 5 });
			({ count: fns.length, f0: fns[0].symbol, h0: fns[0].hitLines, f1: fns[1].symbol, trunc: fns.truncated });
		`,
	})
	if resGrepFn.Error != "" {
		t.Fatalf("fs.grepFn failed: %s", resGrepFn.Error)
	}
	jgf := marshalCompactNoEscape(resGrepFn.Result)
	if !strings.Contains(jgf, `"count":2`) || !strings.Contains(jgf, `"f0":"alpha"`) || !strings.Contains(jgf, `"h0":[2,3]`) || !strings.Contains(jgf, `"f1":"beta"`) {
		t.Fatalf("unexpected grepFn result: %s", jgf)
	}

	// 3. sh.check distills failure lines + tail
	resCheck := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `sh.check("printf 'ok 1\\nFAIL test_auth\\nok 2\\nAssertionError: bad token\\ndone\\n'; exit 1");`,
	})
	if resCheck.Error != "" {
		t.Fatalf("sh.check failed: %s", resCheck.Error)
	}
	jc := marshalCompactNoEscape(resCheck.Result)
	if !strings.Contains(jc, `"ok":false`) || !strings.Contains(jc, `"code":1`) || !strings.Contains(jc, `"matchCount":2`) || !strings.Contains(jc, `FAIL test_auth`) {
		t.Fatalf("unexpected sh.check result: %s", jc)
	}
}

func TestEditSafetyGuardsNetDiffsAndRevert(t *testing.T) {
	tmp := t.TempDir()
	fp := filepath.Join(tmp, "vars.js")
	orig := "const id = 1;\nconst width = 10;\nconst valid = id + width;\nreturn id;\n"
	_ = os.WriteFile(fp, []byte(orig), 0644)

	// 1. wholeWord: true renames identifier `id` without corrupting `width` or `valid`!
	resWW := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.edit("vars.js", "id", "userId", { wholeWord: true, expectCount: 3 });`,
	})
	if resWW.Error != "" {
		t.Fatalf("wholeWord edit failed: %s", resWW.Error)
	}
	afterWW, _ := os.ReadFile(fp)
	wantWW := "const userId = 1;\nconst width = 10;\nconst valid = userId + width;\nreturn userId;\n"
	if string(afterWW) != wantWW {
		t.Fatalf("wholeWord corrupted file:\ngot:  %q\nwant: %q", string(afterWW), wantWW)
	}

	// 2. maxReplacements rejects unexpectedly broad replaceAll and leaves file untouched
	resMax := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.edit("vars.js", "userId", "uid", { replaceAll: true, maxReplacements: 2 });`,
	})
	if !strings.Contains(resMax.Error, "exceeds maxReplacements=2") {
		t.Fatalf("expected maxReplacements error, got: %+v", resMax)
	}

	// 3. editLines expectEnd rejects shifted closing line
	resEnd := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `fs.editLines("vars.js", 1, 4, "// replaced", { expectStart: "const userId", expectEnd: "WRONG_END" });`,
	})
	if !strings.Contains(resEnd.Error, "does not contain expectEnd") {
		t.Fatalf("expected expectEnd mismatch error, got: %+v", resEnd)
	}

	// 4. Net-per-file diffs: two edits to same file produce ONE diff, not two
	resNet := runCodeExec(ExecRequest{
		Cwd:      tmp,
		DiffMode: "stat",
		Code: `
			fs.edit("vars.js", "const userId = 1;", "const userId = 2;");
			fs.edit("vars.js", "const width = 10;", "const width = 20;");
		`,
	})
	if resNet.Error != "" {
		t.Fatalf("net diff edit failed: %s", resNet.Error)
	}
	if len(resNet.Diffs) != 1 || resNet.Diffs[0] != "vars.js (+2/-2 lines)" {
		t.Fatalf("expected single consolidated net diff, got: %#v", resNet.Diffs)
	}

	// 5. fs.revert() restores disk even AFTER sh.run() auto-committed edits!
	beforeRevert, _ := os.ReadFile(fp)
	resRev := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			fs.edit("vars.js", "const userId = 2;", "const userId = 999;");
			fs.write("temp_new.js", "hello");
			var chk = sh.check("grep 999 vars.js && exit 1");
			if (!chk.ok) fs.revert();
		`,
	})
	if resRev.Error != "" {
		t.Fatalf("fs.revert failed: %s", resRev.Error)
	}
	afterRevert, _ := os.ReadFile(fp)
	if string(afterRevert) != string(beforeRevert) {
		t.Fatalf("fs.revert did not restore vars.js:\ngot:  %q\nwant: %q", string(afterRevert), string(beforeRevert))
	}
	if _, err := os.Stat(filepath.Join(tmp, "temp_new.js")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fs.revert did not remove newly created temp_new.js")
	}
}

func TestGoASTFindSymbolCallersFlexibleOptsAndCheckContext(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, "pkg"), 0755)
	_ = os.MkdirAll(filepath.Join(tmp, "web"), 0755)

	svcGo := `package pkg

type Status int
type Alias = Status

const DefaultTimeout = 30

type Client struct{}
type Server struct{}

func (c *Client) Start() string {
	return "client"
}

func (s *Server) Start() string {
	return "server"
}
`
	callerGo := `package pkg

// Start is mentioned in a comment and should be skipped
func RunAll(c *Client, s *Server) string {
	a := c.Start()
	b := s.Start()
	return a + b
}
`
	cfgJS := `export const SHRINE_POWERUPS = Object.freeze({
  frost_bastion: { id: "frost_bastion" },
});
export const helper = () => 42;
`
	_ = os.WriteFile(filepath.Join(tmp, "pkg", "svc.go"), []byte(svcGo), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "pkg", "caller.go"), []byte(callerGo), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "web", "config.js"), []byte(cfgJS), 0644)

	// 1. Go AST extracts receivers, type aliases, consts, and supports receiver-qualified readFn
	resAST := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var syms = fs.symbols("pkg/svc.go");
			var srvStart = fs.readFn("pkg/svc.go", "(*Server).Start");
			var cliStart = fs.readFn("pkg/svc.go", "Client.Start");
			var jsSyms = fs.symbols("web/config.js");
			({ syms: syms, srvStart: srvStart, cliStart: cliStart, jsSyms: jsSyms });
		`,
	})
	if resAST.Error != "" {
		t.Fatalf("Go AST / JS const symbols failed: %s", resAST.Error)
	}
	jAST := marshalCompactNoEscape(resAST.Result)
	if !strings.Contains(jAST, `"receiver":"*Client"`) || !strings.Contains(jAST, `"receiver":"*Server"`) || !strings.Contains(jAST, `"name":"DefaultTimeout","kind":"const","line":6`) || !strings.Contains(jAST, `"name":"Alias","kind":"type","line":4`) {
		t.Fatalf("expected Go AST receivers/const/type alias, got: %s", jAST)
	}
	if !strings.Contains(jAST, `return \"server\"`) || !strings.Contains(jAST, `return \"client\"`) {
		t.Fatalf("expected receiver-qualified readFn to distinguish Client.Start vs (*Server).Start, got: %s", jAST)
	}
	if !strings.Contains(jAST, `"name":"SHRINE_POWERUPS","kind":"const","line":1`) || !strings.Contains(jAST, `"name":"helper","kind":"function","line":4`) {
		t.Fatalf("expected JS exported const and arrow fn symbols, got: %s", jAST)
	}

	// 2. fs.grep and fs.grepFn accept { glob } options object as 2nd argument
	resOpts := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var g = fs.grep("Start", { glob: "**/*.go", maxHits: 10 });
			var gf = fs.grepFn("Start", { glob: "**/*.go", maxFns: 5 });
			({ gLen: g.length, gfLen: gf.length });
		`,
	})
	if resOpts.Error != "" {
		t.Fatalf("flexible { glob } options failed: %s", resOpts.Error)
	}
	jOpts := marshalCompactNoEscape(resOpts.Result)
	if !strings.Contains(jOpts, `"gLen":5`) || !strings.Contains(jOpts, `"gfLen":4`) {
		t.Fatalf("unexpected flexible opts grep/grepFn result: %s", jOpts)
	}

	// 3. fs.findSymbol and fs.callers across files
	resNav := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var defs = fs.findSymbol("Start", { glob: "**/*.go" });
			var srvDef = fs.findSymbol("(*Server).Start", "**/*.go", { includeText: true });
			var callers = fs.callers("Start", "**/*.go");
			({ defs: defs, srvDef: srvDef, callers: callers });
		`,
	})
	if resNav.Error != "" {
		t.Fatalf("findSymbol/callers failed: %s", resNav.Error)
	}
	jNav := marshalCompactNoEscape(resNav.Result)
	if !strings.Contains(jNav, `"receiver":"*Server"`) || !strings.Contains(jNav, `return \"server\"`) {
		t.Fatalf("expected findSymbol to return receiver-qualified definition with text, got: %s", jNav)
	}
	if !strings.Contains(jNav, `"caller":"RunAll"`) || !strings.Contains(jNav, `"hitLines":[5,6]`) || strings.Contains(jNav, `"hitLines":[3`) {
		t.Fatalf("expected callers to group RunAll lines [5,6] and skip comment/definition lines, got: %s", jNav)
	}

	// 4. sh.check captures failure context lines after --- FAIL while keeping matchCount exact
	resChk := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			var c1 = sh.check("printf '=== RUN   TestDemo\\n--- FAIL: TestDemo (0.01s)\\n    demo_test.go:42: got 1, want 2\\n    extra detail\\nPASS\\n'; exit 1");
			var c0 = sh.check("printf '--- FAIL: TestDemo\\n    demo_test.go:42: got 1, want 2\\n'; exit 1", { contextLines: 0 });
			({ c1: c1, c0: c0 });
		`,
	})
	if resChk.Error != "" {
		t.Fatalf("sh.check contextLines failed: %s", resChk.Error)
	}
	jChk := marshalCompactNoEscape(resChk.Result)
	if !strings.Contains(jChk, `"matchCount":1`) || !strings.Contains(jChk, `demo_test.go:42: got 1, want 2`) {
		t.Fatalf("expected sh.check to capture following assertion detail with matchCount=1, got: %s", jChk)
	}
	c0Matches := marshalCompactNoEscape(resChk.Result.(map[string]any)["c0"].(map[string]any)["matches"])
	if strings.Contains(c0Matches, "demo_test.go:42") {
		t.Fatalf("expected contextLines:0 to omit following lines, got: %s", c0Matches)
	}
}

func TestMCPStickyDefaultCwd(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	dirEnv := t.TempDir()
	subDir := filepath.Join(dirEnv, "sub")
	mustMkdirAll(t, subDir)
	mustWriteFile(t, filepath.Join(dir1, "where.txt"), "from-dir1")
	mustWriteFile(t, filepath.Join(dir2, "where.txt"), "from-dir2")
	mustWriteFile(t, filepath.Join(dirEnv, "where.txt"), "from-env")
	mustWriteFile(t, filepath.Join(subDir, "where.txt"), "from-sub")
	escapeLink := filepath.Join(dirEnv, "escape-link")
	mustSymlink(t, dir1, escapeLink)

	// 1. CODE_MODE_CWD acts as both default and enforced workspace boundary
	t.Run("enforced_code_mode_cwd", func(t *testing.T) {
		setConfiguredRoot("")
		t.Setenv("CODE_MODE_CWD", dirEnv)

		traversal := filepath.Join(dirEnv, "..", filepath.Base(dir1))
		input := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":{"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(dir1) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":` + mustJSON(traversal) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(escapeLink) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(subDir) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":"fs.read('where.txt')"}}}`,
		}, "\n") + "\n"
		var out bytes.Buffer
		if err := serveStdio(strings.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		byID := parseRPCResponsesByID(t, out.String())
		if len(byID) != 6 {
			t.Fatalf("expected 6 responses, got %d: %s", len(byID), out.String())
		}
		if !strings.Contains(byID["1"], "from-env") || strings.Contains(byID["1"], `"isError":true`) {
			t.Fatalf("expected CODE_MODE_CWD fallback to read from-env, got: %s", byID["1"])
		}
		for _, tc := range []struct {
			id    string
			label string
		}{
			{"2", "external dir"},
			{"3", "traversal"},
			{"4", "symlink escape"},
		} {
			line := byID[tc.id]
			if !strings.Contains(line, `"isError":true`) || !strings.Contains(line, "escapes configured workspace root") || strings.Contains(line, "from-dir1") {
				t.Fatalf("expected %s to be rejected without leaking content, got: %s", tc.label, line)
			}
		}
		if !strings.Contains(byID["5"], "from-sub") || strings.Contains(byID["5"], `"isError":true`) {
			t.Fatalf("expected subdirectory inside CODE_MODE_CWD to succeed, got: %s", byID["5"])
		}
		if !strings.Contains(byID["6"], "from-env") || strings.Contains(byID["6"], `"isError":true`) {
			t.Fatalf("expected code_read subdirectory cwd NOT to mutate code_exec default cwd, got: %s", byID["6"])
		}
	})

	// 2. Unconfined stateless calls: no process-global sticky cwd; omitting cwd fails fast.
	t.Run("unconfined_stateless_requires_explicit_cwd", func(t *testing.T) {
		setConfiguredRoot("")
		t.Setenv("CODE_MODE_CWD", "")

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		srvDone := make(chan error, 1)
		go func() {
			err := serveStdio(inR, outW)
			_ = outW.Close()
			srvDone <- err
		}()

		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		readResponses := func(count int) map[string]string {
			t.Helper()
			var lines []string
			for i := range count {
				if !scanner.Scan() {
					t.Fatalf("expected %d responses, got %d (err=%v)", count, i, scanner.Err())
				}
				lines = append(lines, scanner.Text())
			}
			return parseRPCResponsesByID(t, strings.Join(lines, "\n"))
		}

		// Turn 1: explicit cwd succeeds for both code_exec and code_read
		turn1 := strings.Join([]string{
			`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":` + mustJSON(dir2) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(dir1) + `,"code":"fs.read('where.txt')"}}}`,
		}, "\n") + "\n"
		if _, err := io.WriteString(inW, turn1); err != nil {
			t.Fatal(err)
		}
		resp1 := readResponses(2)
		if !strings.Contains(resp1["10"], "from-dir2") || !strings.Contains(resp1["11"], "from-dir1") {
			t.Fatalf("expected dir2 for code_exec and dir1 for code_read, got:\n%s\n%s", resp1["10"], resp1["11"])
		}

		// Turn 2: omitting cwd without sessionId or -cwd fails fast instead of reading global/process cwd
		turn2 := strings.Join([]string{
			`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"code_read","arguments":{"code":"fs.read('where.txt')"}}}`,
		}, "\n") + "\n"
		if _, err := io.WriteString(inW, turn2); err != nil {
			t.Fatal(err)
		}
		_ = inW.Close()
		resp2 := readResponses(2)
		_ = outR.Close()
		if err := <-srvDone; err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"12", "13"} {
			if !strings.Contains(resp2[id], `"isError":true`) || !strings.Contains(resp2[id], "cwd is required") {
				t.Fatalf("expected id=%s omitting cwd to fail fast with cwd is required, got: %s", id, resp2[id])
			}
		}
	})

	// 3. Per-sessionId sticky cwd is shared across code_read and code_exec and isolated across sessions.
	t.Run("session_sticky_cwd_shared_across_read_and_exec_isolated_per_session", func(t *testing.T) {
		setConfiguredRoot("")
		t.Setenv("CODE_MODE_CWD", "")
		sidA := "conv-a-" + t.Name()
		sidB := "conv-b-" + t.Name()

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		srvDone := make(chan error, 1)
		go func() {
			err := serveStdio(inR, outW)
			_ = outW.Close()
			srvDone <- err
		}()

		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		readResponses := func(count int) map[string]string {
			t.Helper()
			var lines []string
			for i := range count {
				if !scanner.Scan() {
					t.Fatalf("expected %d responses, got %d (err=%v)", count, i, scanner.Err())
				}
				lines = append(lines, scanner.Text())
			}
			return parseRPCResponsesByID(t, strings.Join(lines, "\n"))
		}

		// Turn 1: conv-a sets cwd via code_read (dir1); conv-b sets cwd via code_exec (dir2).
		turn1 := strings.Join([]string{
			`{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"code_read","arguments":{"sessionId":` + mustJSON(sidA) + `,"cwd":` + mustJSON(dir1) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"code_exec","arguments":{"sessionId":` + mustJSON(sidB) + `,"cwd":` + mustJSON(dir2) + `,"code":"fs.read('where.txt')"}}}`,
		}, "\n") + "\n"
		if _, err := io.WriteString(inW, turn1); err != nil {
			t.Fatal(err)
		}
		resp1 := readResponses(2)
		if !strings.Contains(resp1["20"], "from-dir1") || !strings.Contains(resp1["21"], "from-dir2") {
			t.Fatalf("turn1 mismatch:\n%s\n%s", resp1["20"], resp1["21"])
		}

		// Turn 2: conv-a calls code_exec omitting cwd -> inherits dir1 from its code_read; conv-b calls code_read omitting cwd -> inherits dir2 from its code_exec.
		turn2 := strings.Join([]string{
			`{"jsonrpc":"2.0","id":22,"method":"tools/call","params":{"name":"code_exec","arguments":{"sessionId":` + mustJSON(sidA) + `,"code":"fs.read('where.txt')"}}}`,
			`{"jsonrpc":"2.0","id":23,"method":"tools/call","params":{"name":"code_read","arguments":{"sessionId":` + mustJSON(sidB) + `,"code":"fs.read('where.txt')"}}}`,
		}, "\n") + "\n"
		if _, err := io.WriteString(inW, turn2); err != nil {
			t.Fatal(err)
		}
		resp2 := readResponses(2)
		if !strings.Contains(resp2["22"], "from-dir1") || strings.Contains(resp2["22"], `"isError":true`) {
			t.Fatalf("expected conv-a code_exec to inherit dir1 from conv-a code_read, got: %s", resp2["22"])
		}
		if !strings.Contains(resp2["23"], "from-dir2") || strings.Contains(resp2["23"], `"isError":true`) {
			t.Fatalf("expected conv-b code_read to inherit dir2 from conv-b code_exec, got: %s", resp2["23"])
		}

		// Turn 3: conv-a updates cwd via code_read to dir2; conv-a code_exec omitting cwd switches to dir2.
		turn3 := `{"jsonrpc":"2.0","id":24,"method":"tools/call","params":{"name":"code_read","arguments":{"sessionId":` + mustJSON(sidA) + `,"cwd":` + mustJSON(dir2) + `,"code":"fs.read('where.txt')"}}}` + "\n"
		if _, err := io.WriteString(inW, turn3); err != nil {
			t.Fatal(err)
		}
		resp3 := readResponses(1)
		if !strings.Contains(resp3["24"], "from-dir2") {
			t.Fatalf("expected conv-a switch to dir2, got: %s", resp3["24"])
		}

		turn4 := `{"jsonrpc":"2.0","id":25,"method":"tools/call","params":{"name":"code_exec","arguments":{"sessionId":` + mustJSON(sidA) + `,"code":"fs.read('where.txt')"}}}` + "\n"
		if _, err := io.WriteString(inW, turn4); err != nil {
			t.Fatal(err)
		}
		resp4 := readResponses(1)
		if !strings.Contains(resp4["25"], "from-dir2") || strings.Contains(resp4["25"], `"isError":true`) {
			t.Fatalf("expected conv-a code_exec to observe updated dir2, got: %s", resp4["25"])
		}

		// Turn 5: resetSession clears sticky cwd so omitting cwd fails fast.
		turn5 := `{"jsonrpc":"2.0","id":26,"method":"tools/call","params":{"name":"code_read","arguments":{"sessionId":` + mustJSON(sidA) + `,"resetSession":true,"code":"fs.read('where.txt')"}}}` + "\n"
		if _, err := io.WriteString(inW, turn5); err != nil {
			t.Fatal(err)
		}
		_ = inW.Close()
		resp5 := readResponses(1)
		_ = outR.Close()
		if err := <-srvDone; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(resp5["26"], `"isError":true`) || !strings.Contains(resp5["26"], "cwd is required") {
			t.Fatalf("expected resetSession without cwd to clear sticky cwd and fail fast, got: %s", resp5["26"])
		}
	})
}

func TestMCPConfiguredRootContainment(t *testing.T) {
	parent := t.TempDir()
	allowedDir := filepath.Join(parent, "allowed")
	outsideDir := filepath.Join(parent, "outside")
	mustMkdirAll(t, allowedDir)
	mustMkdirAll(t, outsideDir)
	mustWriteFile(t, filepath.Join(allowedDir, "marker.txt"), "allowed")
	mustWriteFile(t, filepath.Join(outsideDir, "canary.txt"), "TOP_SECRET_CANARY")

	resolvedAllowed, err := resolveCanonicalDir(allowedDir)
	if err != nil {
		t.Fatal(err)
	}
	setConfiguredRoot(resolvedAllowed)
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"verifier","version":"1.0"},"capabilities":{}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(outsideDir) + `,"code":"print(fs.read('canary.txt').trim())"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":"print('outside=' + fs.stat('canary.txt').exists + ',allowed=' + fs.stat('marker.txt').exists)"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := serveStdio(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	byID := parseRPCResponsesByID(t, out.String())
	if len(byID) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(byID), out.String())
	}
	if !strings.Contains(byID["2"], `"isError":true`) || strings.Contains(byID["2"], "TOP_SECRET_CANARY") {
		t.Fatalf("expected code_read against outsideDir to fail without canary text, got: %s", byID["2"])
	}
	if strings.Contains(byID["3"], `"isError":true`) || !strings.Contains(byID["3"], "outside=false,allowed=true") {
		t.Fatalf("expected code_exec to stay in allowedDir and print outside=false,allowed=true, got: %s", byID["3"])
	}
}

func parseRPCResponsesByID(t *testing.T, output string) map[string]string {
	t.Helper()
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return map[string]string{}
	}
	lines := strings.Split(trimmed, "\n")
	byID := make(map[string]string, len(lines))
	for _, line := range lines {
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid JSON-RPC response line %q: %v", line, err)
		}
		id := strings.TrimSpace(string(resp.ID))
		if id == "" {
			t.Fatalf("missing JSON-RPC id in response line: %s", line)
		}
		if _, dup := byID[id]; dup {
			t.Fatalf("duplicate JSON-RPC id %s in output:\n%s", id, output)
		}
		byID[id] = line
	}
	return byID
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestFormatExecResultTruncatedStdoutDoesNotSpillResult(t *testing.T) {
	formatted := formatExecResult(ExecResult{
		Stdout:     strings.Repeat("x", defaultMaxOutByte),
		Truncated:  true,
		TotalBytes: defaultMaxOutByte + 500,
		ShownBytes: defaultMaxOutByte,
		OutputId:   "out_99",
		NextOffset: defaultMaxOutByte,
		Result:     strings.Repeat("r", 4000),
		DurationMs: 12,
	})
	if len(formatted) >= maxOutByteLimit {
		t.Fatalf("expected formatted result < %d bytes to avoid MCP spillover, got %d", maxOutByteLimit, len(formatted))
	}
	if strings.Contains(formatted, "=> rrrr") || !strings.Contains(formatted, "[result omitted: stdout truncated]") {
		t.Fatalf("expected omitted-truncated notice when stdout already truncated, got tail: %q", formatted[max(0, len(formatted)-160):])
	}
	omitted := formatExecResult(ExecResult{
		Stdout:     strings.Repeat("y", defaultMaxOutByte-20),
		Result:     strings.Repeat("z", 200),
		DurationMs: 5,
	})
	if !strings.Contains(omitted, "[result omitted: stdout filled inline budget]") || len(omitted) >= maxOutByteLimit {
		t.Fatalf("expected omitted-result notice under %d bytes, got len=%d", maxOutByteLimit, len(omitted))
	}
	small := formatExecResult(ExecResult{
		Stdout:     "hi\n",
		Result:     42,
		maxOut:     200,
		DurationMs: 1,
	})
	if !strings.Contains(small, "=> 42") {
		t.Fatalf("expected small maxOutputBytes to keep return value, got: %q", small)
	}
	emptyHuge := formatExecResult(ExecResult{
		Result:     strings.Repeat("r", 20000),
		maxOut:     maxOutByteLimit,
		DurationMs: 1234,
	})
	if !strings.Contains(emptyHuge, "[result truncated:") || len(emptyHuge) > maxOutByteLimit {
		t.Fatalf("expected empty-stdout huge result truncated within %d bytes, got len=%d", maxOutByteLimit, len(emptyHuge))
	}
}

func TestFormatExecResultSections(t *testing.T) {
	t.Run("truncation_notice_variants", func(t *testing.T) {
		withNextOffsetAndClamp := formatExecResult(ExecResult{
			Stdout:        "hello\n",
			Truncated:     true,
			TotalBytes:    200,
			ShownBytes:    50,
			OutputId:      "out_1",
			NextOffset:    50,
			maxOutClamped: true,
			DurationMs:    3,
		})
		wantClamp := "hello\n" +
			"[truncated: showed 50/200 bytes (150 dropped) | maxOutputBytes capped at 10000 | next: code_read({ outputId: \"out_1\", outputOffset: 50 })]\n" +
			"[3ms]"
		if withNextOffsetAndClamp != wantClamp {
			t.Fatalf("unexpected clamped truncation output:\ngot:  %q\nwant: %q", withNextOffsetAndClamp, wantClamp)
		}

		withOutputIDOnly := formatExecResult(ExecResult{
			Stdout:     "abcd",
			Truncated:  true,
			TotalBytes: 100,
			ShownBytes: 0, // falls back to len(Stdout) == 4
			OutputId:   "out_2",
			NextOffset: 0,
			DurationMs: 4,
		})
		wantIDOnly := "abcd\n" +
			"[truncated: showed 4/100 bytes (96 dropped) | next: code_read({ outputId: \"out_2\", outputOffset: 0 })]\n" +
			"[4ms]"
		if withOutputIDOnly != wantIDOnly {
			t.Fatalf("unexpected outputId-only truncation output:\ngot:  %q\nwant: %q", withOutputIDOnly, wantIDOnly)
		}

		withoutOutputID := formatExecResult(ExecResult{
			Stdout:     "xy",
			Truncated:  true,
			TotalBytes: 20,
			ShownBytes: 2,
			DurationMs: 5,
		})
		wantNoID := "xy\n" +
			"[truncated: showed 2/20 bytes (18 dropped)]\n" +
			"[5ms]"
		if withoutOutputID != wantNoID {
			t.Fatalf("unexpected no-outputId truncation output:\ngot:  %q\nwant: %q", withoutOutputID, wantNoID)
		}
	})

	t.Run("diagnostics_and_metadata_footer", func(t *testing.T) {
		got := formatExecResult(ExecResult{
			Stdout:         "ok\n\n",
			Result:         map[string]any{"a": 1},
			Diffs:          []string{"--- a.go\n+++ a.go\n+line\n\n"},
			SyntaxWarnings: []string{"a.go:1: syntax error"},
			FailedChecks:   []string{"go test ./... (exit 1)"},
			RunningJobs: []JobSummary{
				{ID: 7, Cmd: "sleep 5", ElapsedMs: 120},
			},
			SessionId:   "sess-1",
			DryRun:      true,
			RolledBack:  true,
			EditedFiles: []string{"a.go", "b.go"},
			DurationMs:  42,
		})
		want := strings.Join([]string{
			"ok",
			`=> {"a":1}`,
			"--- diffs ---",
			"--- a.go",
			"+++ a.go",
			"+line",
			"[SYNTAX WARNINGS (1) — fix before running tests:]",
			"  - a.go:1: syntax error",
			"[FAILED CHECKS (1) — do NOT ignore:]",
			"  - go test ./... (exit 1)",
			`[running jobs: #7 "sleep 5" (120ms)]`,
			"[42ms | session=sess-1 | dryRun=true | rolledBack=true | edited=2 files]",
		}, "\n")
		if got != want {
			t.Fatalf("unexpected diagnostics/meta output:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("error_rollback_summary_omits_stale_list_hint", func(t *testing.T) {
		steps := []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "s10"}
		rolledBack := formatExecResult(ExecResult{
			CompletedBeforeError: steps,
			RolledBack:           true,
			Error:                "TypeError: Object has no member 'list'\n",
			DurationMs:           9,
		})
		wantRolledBack := strings.Join([]string{
			"[rolled back before error (no files changed): s1, s2, s3, s4, s5, s6, s7, s8 (+2 more)]",
			"--- error ---",
			"TypeError: Object has no member 'list'",
			"[9ms | rolledBack=true]",
		}, "\n")
		if rolledBack != wantRolledBack {
			t.Fatalf("unexpected rolled-back error output:\ngot:\n%s\nwant:\n%s", rolledBack, wantRolledBack)
		}

		completed := formatExecResult(ExecResult{
			CompletedBeforeError: []string{"edit a.go", "edit b.go"},
			RolledBack:           false,
			Error:                "boom",
			DurationMs:           11,
		})
		wantCompleted := strings.Join([]string{
			"[completed before error: edit a.go, edit b.go]",
			"--- error ---",
			"boom",
			"[11ms]",
		}, "\n")
		if completed != wantCompleted {
			t.Fatalf("unexpected completed-before-error output:\ngot:\n%s\nwant:\n%s", completed, wantCompleted)
		}
	})
}

func TestHandleCodeToolCallReadOnlyIsolation(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	dirExec := t.TempDir()
	dirRead := t.TempDir()
	mustWriteFile(t, filepath.Join(dirExec, "file.txt"), "exec-dir")
	mustWriteFile(t, filepath.Join(dirRead, "file.txt"), "read-dir")

	// Invalid JSON arguments return JSON-RPC -32602.
	badResp := handleCodeToolCall(json.RawMessage(`1`), json.RawMessage(`{bad`), true)
	if badResp == nil || badResp.Error == nil || badResp.Error.Code != -32602 || !strings.Contains(badResp.Error.Message, "invalid arguments:") {
		t.Fatalf("expected -32602 invalid arguments error, got: %#v", badResp)
	}

	// Set sticky exec CWD via code_exec.
	execResp := handleCodeToolCall(json.RawMessage(`2`), json.RawMessage(`{"cwd":`+mustJSON(dirExec)+`,"code":"fs.read('file.txt')"}`), false)
	if execResp == nil || execResp.Error != nil {
		t.Fatalf("expected code_exec success, got: %#v", execResp)
	}
	execResMap := execResp.Result.(map[string]any)
	if execResMap["isError"] != false {
		t.Fatalf("expected isError=false for code_exec, got: %#v", execResMap)
	}

	// Caller-supplied dryRun=true and allowShell=true must be overwritten for code_read,
	// and code_read cwd must not overwrite serverDefaultCwd.
	readResp := handleCodeToolCall(
		json.RawMessage(`3`),
		json.RawMessage(`{"cwd":`+mustJSON(dirRead)+`,"dryRun":true,"allowShell":true,"code":"({ file: fs.read('file.txt'), hasSh: typeof sh !== 'undefined', hasWrite: typeof fs.write !== 'undefined' })"}`),
		true,
	)
	if readResp == nil || readResp.Error != nil {
		t.Fatalf("expected code_read success, got: %#v", readResp)
	}
	readResMap := readResp.Result.(map[string]any)
	if readResMap["isError"] != false {
		t.Fatalf("expected isError=false for code_read, got: %#v", readResMap)
	}
	text := readResMap["content"].([]map[string]any)[0]["text"].(string)
	if !strings.Contains(text, `"file":"read-dir"`) || !strings.Contains(text, `"hasSh":false`) || !strings.Contains(text, `"hasWrite":false`) {
		t.Fatalf("expected read-only bindings without sh/write, got: %s", text)
	}
	if strings.Contains(text, "dryRun=true") {
		t.Fatalf("expected code_read to overwrite caller dryRun=true, got: %s", text)
	}

	// Verify neither code_exec nor code_read persists a process-global cwd for subsequent stateless calls.
	for _, tc := range []struct {
		name     string
		readOnly bool
	}{
		{"code_exec", false},
		{"code_read", true},
	} {
		resp := handleCodeToolCall(json.RawMessage(`4`), json.RawMessage(`{"code":"fs.read('file.txt')"}`), tc.readOnly)
		if resp == nil || resp.Error != nil {
			t.Fatalf("expected tool error result for %s, got: %#v", tc.name, resp)
		}
		resMap := resp.Result.(map[string]any)
		respText := resMap["content"].([]map[string]any)[0]["text"].(string)
		if resMap["isError"] != true || !strings.Contains(respText, "cwd is required") {
			t.Fatalf("expected stateless %s without cwd to fail fast, got: %s", tc.name, respText)
		}
	}
}

func TestShellCheckAndRunRejectArgsArrayWithClearHint(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		code string
		want string
	}{
		{
			name: "sh.check args array",
			code: `sh.check("go", ["build", "./..."])`,
			want: `sh.check(command, optsOrFilterRegex?) takes a single shell command string`,
		},
		{
			name: "sh.run args array",
			code: `sh.run("go", ["build", "./..."])`,
			want: `sh.run(command, opts?) takes a single shell command string`,
		},
		{
			name: "sh.checkAll opts array",
			code: `sh.checkAll(["true"], ["bad"])`,
			want: `sh.checkAll: second argument must be an options object or filter RegExp, not an array`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Code: tc.code,
				Cwd:  dir,
			})
			if res.Error == "" {
				t.Fatalf("expected error for %s, got nil", tc.code)
			}
			if !strings.Contains(res.Error, tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, res.Error)
			}
			if strings.Contains(res.Error, "first argument must be a string or RegExp") {
				t.Fatalf("should not leak Array.prototype.filter error: %q", res.Error)
			}
		})
	}
}

func TestCompactPrettyJSONOverflowAndCallersOmitEmptyFields(t *testing.T) {
	// 1. Pretty-printed JSON string that overflows inline budget is losslessly compacted instead of truncated.
	items := make([]map[string]any, 0, 130)
	for i := range 130 {
		items = append(items, map[string]any{"file": "pkg/file.go", "caller": "fn", "hitLine": i + 1})
	}
	prettyBytes, err := json.MarshalIndent(map[string]any{"items": items}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(prettyBytes) <= defaultMaxOutByte {
		t.Fatalf("expected pretty fixture > %d bytes, got %d", defaultMaxOutByte, len(prettyBytes))
	}
	res := ExecResult{
		Result:     string(prettyBytes),
		maxOut:     defaultMaxOutByte,
		DurationMs: 2,
	}
	cacheTruncatedInlineResult(&res, "", "")
	if res.resultOutputId != "" {
		t.Fatalf("expected compacted JSON to fit without caching outputId, got %q", res.resultOutputId)
	}
	formatted := formatExecResult(res)
	if strings.Contains(formatted, "[result truncated:") {
		t.Fatalf("expected pretty JSON to auto-compact without truncation, got tail: %q", formatted[max(0, len(formatted)-160):])
	}
	if !strings.Contains(formatted, `"hitLine":130`) {
		t.Fatalf("expected last element preserved after lossless compaction")
	}

	// 2. fs.callers omits empty receiver/text fields in JS objects so JSON.stringify stays compact.
	dir := t.TempDir()
	src := "package p\nfunc Target() {}\nfunc Caller() { Target() }\n"
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	callRes := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `JSON.stringify(fs.callers("Target", "**/*.go"))`,
	})
	if callRes.Error != "" {
		t.Fatalf("fs.callers failed: %s", callRes.Error)
	}
	got, _ := callRes.Result.(string)
	if strings.Contains(got, `"receiver"`) || strings.Contains(got, `"text"`) {
		t.Fatalf("expected empty receiver/text omitted from fs.callers JS output, got: %s", got)
	}
	if !strings.Contains(got, `"caller":"Caller"`) || !strings.Contains(got, `"hitLines":[3]`) {
		t.Fatalf("unexpected fs.callers output: %s", got)
	}
}

func resetServerGlobalsForTest(t *testing.T) {
	t.Helper()
	prevRoot := getConfiguredRoot()
	prevSess := getServerDefaultSession()
	prevAudit := setGlobalAuditLogger(nil)
	prevNet := setGlobalNetPolicy(nil)

	setConfiguredRoot("")
	setServerDefaultSession("")

	t.Cleanup(func() {
		closeGlobalAuditLogger()
		closeGlobalNetPolicy()
		setGlobalAuditLogger(prevAudit)
		setGlobalNetPolicy(prevNet)
		setConfiguredRoot(prevRoot)
		setServerDefaultSession(prevSess)
	})
}

func TestRunStartupFlagsEnvPrecedenceAndErrors(t *testing.T) {
	t.Run("defaults when no flags or env", func(t *testing.T) {
		resetServerGlobalsForTest(t)
		var stderr bytes.Buffer
		var gotWorkers int
		called := false
		code := run(
			nil,
			strings.NewReader(""),
			&bytes.Buffer{},
			&stderr,
			func(string) string { return "" },
			func(_ io.Reader, _ io.Writer, workers int) error {
				called = true
				gotWorkers = workers
				if getConfiguredRoot() != "" || getServerDefaultSession() != "" {
					t.Errorf("expected empty root/cwd/session defaults")
				}
				if getGlobalAuditLogger() != nil || getGlobalNetPolicy() != nil {
					t.Errorf("expected nil audit logger and net policy by default")
				}
				return nil
			},
		)
		if code != 0 || !called || gotWorkers != defaultStdioWorkers || stderr.Len() != 0 {
			t.Fatalf("unexpected result: code=%d called=%v workers=%d stderr=%q", code, called, gotWorkers, stderr.String())
		}
	})

	t.Run("help and invalid flags exit 2 matching flag.ExitOnError", func(t *testing.T) {
		resetServerGlobalsForTest(t)
		var stderr bytes.Buffer
		code := run([]string{"-h"}, strings.NewReader(""), &bytes.Buffer{}, &stderr, func(string) string { return "" }, func(io.Reader, io.Writer, int) error {
			t.Fatal("serve should not be called on -h")
			return nil
		})
		if code != 2 || !strings.Contains(stderr.String(), "Usage of code-mode-mcp:") {
			t.Fatalf("expected exit 0 with usage, got code=%d stderr=%q", code, stderr.String())
		}

		stderr.Reset()
		code = run([]string{"-unknown-flag"}, strings.NewReader(""), &bytes.Buffer{}, &stderr, func(string) string { return "" }, func(io.Reader, io.Writer, int) error {
			t.Fatal("serve should not be called on invalid flag")
			return nil
		})
		if code != 2 || !strings.Contains(stderr.String(), "flag provided but not defined") {
			t.Fatalf("expected exit 1 with flag error, got code=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("CLI flags override environment variables and defers clean up globals", func(t *testing.T) {
		resetServerGlobalsForTest(t)
		flagDir := t.TempDir()
		envDir := t.TempDir()
		flagAudit := filepath.Join(t.TempDir(), "flag-audit.jsonl")
		envAudit := filepath.Join(t.TempDir(), "env-audit.jsonl")
		canonFlagDir, err := resolveCanonicalDir(flagDir)
		if err != nil {
			t.Fatal(err)
		}

		env := map[string]string{
			"CODE_MODE_CWD":               envDir,
			"CODE_MODE_WORKERS":           "9",
			"CODE_MODE_DEFAULT_SESSION":   "env-session",
			"CODE_MODE_AUDIT_LOG":         envAudit,
			"CODE_MODE_ALLOW_FETCH":       "0",
			"CODE_MODE_FETCH_ALLOW_HOSTS": "env.example.com",
		}
		var stderr bytes.Buffer
		var gotWorkers int
		code := run(
			[]string{
				"-cwd", flagDir,
				"-workers", "3",
				"-default-session", "flag-session",
				"-audit-log", flagAudit,
				"-allow-fetch",
				"-fetch-allow-hosts", "api.example.com, *.github.com",
			},
			strings.NewReader(""),
			&bytes.Buffer{},
			&stderr,
			func(k string) string { return env[k] },
			func(_ io.Reader, _ io.Writer, workers int) error {
				gotWorkers = workers
				if getConfiguredRoot() != canonFlagDir {
					t.Errorf("cwd mismatch: root=%q want=%q", getConfiguredRoot(), canonFlagDir)
				}
				if getServerDefaultSession() != "flag-session" {
					t.Errorf("session = %q, want flag-session", getServerDefaultSession())
				}
				if getGlobalAuditLogger() == nil {
					t.Errorf("expected globalAuditLogger to be installed during serve")
				}
				p := getGlobalNetPolicy()
				if p == nil || !p.Enabled || !slices.Equal(p.AllowHosts, []string{"api.example.com", "*.github.com"}) {
					t.Errorf("unexpected netPolicy: %+v", p)
				}
				return nil
			},
		)
		if code != 0 || gotWorkers != 3 || stderr.Len() != 0 {
			t.Fatalf("code=%d workers=%d stderr=%q", code, gotWorkers, stderr.String())
		}
		if getGlobalAuditLogger() != nil {
			t.Fatalf("expected closeGlobalAuditLogger defer to clear globalAuditLogger")
		}
		if getGlobalNetPolicy() != nil {
			t.Fatalf("expected closeGlobalNetPolicy defer to clear globalNetPolicy")
		}
		if _, err := os.Stat(flagAudit); err != nil {
			t.Fatalf("expected flag audit file to be created: %v", err)
		}
		if _, err := os.Stat(envAudit); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected env audit file not to be created, stat err=%v", err)
		}
	})

	t.Run("environment fallbacks apply when flags are omitted", func(t *testing.T) {
		for _, allowVal := range []string{"1", "true", "yes"} {
			t.Run("CODE_MODE_ALLOW_FETCH="+allowVal, func(t *testing.T) {
				resetServerGlobalsForTest(t)
				envDir := t.TempDir()
				canonEnvDir, err := resolveCanonicalDir(envDir)
				if err != nil {
					t.Fatal(err)
				}
				envAudit := filepath.Join(t.TempDir(), "env-audit.jsonl")
				env := map[string]string{
					"CODE_MODE_CWD":               envDir,
					"CODE_MODE_WORKERS":           "6",
					"CODE_MODE_DEFAULT_SESSION":   "env-sess",
					"CODE_MODE_AUDIT_LOG":         envAudit,
					"CODE_MODE_ALLOW_FETCH":       allowVal,
					"CODE_MODE_FETCH_ALLOW_HOSTS": "docs.example.com",
				}
				var stderr bytes.Buffer
				var gotWorkers int
				code := run(
					nil,
					strings.NewReader(""),
					&bytes.Buffer{},
					&stderr,
					func(k string) string { return env[k] },
					func(_ io.Reader, _ io.Writer, workers int) error {
						gotWorkers = workers
						if getConfiguredRoot() != canonEnvDir {
							t.Errorf("cwd mismatch: root=%q want=%q", getConfiguredRoot(), canonEnvDir)
						}
						if getServerDefaultSession() != "env-sess" {
							t.Errorf("session = %q, want env-sess", getServerDefaultSession())
						}
						if getGlobalAuditLogger() == nil {
							t.Errorf("expected globalAuditLogger to be set from env")
						}
						p := getGlobalNetPolicy()
						if p == nil || !p.Enabled || !slices.Equal(p.AllowHosts, []string{"docs.example.com"}) {
							t.Errorf("unexpected netPolicy from env: %+v", p)
						}
						return nil
					},
				)
				if code != 0 || gotWorkers != 6 || stderr.Len() != 0 {
					t.Fatalf("code=%d workers=%d stderr=%q", code, gotWorkers, stderr.String())
				}
				if getGlobalAuditLogger() != nil || getGlobalNetPolicy() != nil {
					t.Fatalf("expected deferred cleanup of audit logger and net policy")
				}
			})
		}
	})

	t.Run("error exits", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "does-not-exist")
		auditDirAsFile := t.TempDir()

		tests := []struct {
			name       string
			args       []string
			env        map[string]string
			serveErr   error
			wantStderr string
		}{
			{
				name:       "invalid -workers flag",
				args:       []string{"-workers", "0"},
				wantStderr: "code-mode-mcp invalid -workers:",
			},
			{
				name:       "invalid CODE_MODE_WORKERS env",
				env:        map[string]string{"CODE_MODE_WORKERS": "abc"},
				wantStderr: "code-mode-mcp invalid CODE_MODE_WORKERS:",
			},
			{
				name:       "invalid -cwd flag",
				args:       []string{"-cwd", missingDir},
				wantStderr: "code-mode-mcp invalid -cwd:",
			},
			{
				name:       "invalid CODE_MODE_CWD env",
				env:        map[string]string{"CODE_MODE_CWD": missingDir},
				wantStderr: "code-mode-mcp invalid CODE_MODE_CWD:",
			},
			{
				name:       "invalid -audit-log path",
				args:       []string{"-audit-log", auditDirAsFile},
				wantStderr: "code-mode-mcp open audit log",
			},
			{
				name:       "stdio server fatal error",
				serveErr:   errors.New("stdin read failure"),
				wantStderr: "code-mode-mcp fatal: stdin read failure",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				resetServerGlobalsForTest(t)
				var stderr bytes.Buffer
				code := run(
					tc.args,
					strings.NewReader(""),
					&bytes.Buffer{},
					&stderr,
					func(k string) string { return tc.env[k] },
					func(io.Reader, io.Writer, int) error { return tc.serveErr },
				)
				if code != 1 {
					t.Fatalf("code = %d, want 1 (stderr=%q)", code, stderr.String())
				}
				if !strings.Contains(stderr.String(), tc.wantStderr) {
					t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
				}
			})
		}
	})
}
