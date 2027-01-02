package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"code-mode-mcp/internal/mcpschema"
)

func TestStitchBatch5ShellCheckAndSearchValidation(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "a.go"), "package main\nfunc alpha() {}\n")

	// #1: sh.check / sh.checkAll reject extra args and give clear TypeError on invalid 2nd arg.
	for _, tc := range []struct {
		name string
		code string
		want string
	}{
		{
			name: "sh_check_extra_third_arg",
			code: `sh.check("echo hi", /hi/, { tailLines: 5 })`,
			want: "at most 2 arguments",
		},
		{
			name: "sh_check_invalid_second_arg_mentions_options",
			code: `sh.check("echo hi", 123)`,
			want: "options object",
		},
		{
			name: "sh_checkAll_extra_third_arg",
			code: `sh.checkAll(["echo hi"], /hi/, { tailLines: 5 })`,
			want: "at most 2 arguments",
		},
		{
			name: "sh_checkAll_invalid_second_arg_mentions_options",
			code: `sh.checkAll(["echo hi"], 123)`,
			want: "options object",
		},
		// #3: Search APIs reject trailing 4th arg and conflicting 2nd+3rd args.
		{
			name: "fs_grep_trailing_fourth_arg",
			code: `fs.grep("alpha", "*.go", 10, { ignoreCase: true })`,
			want: "at most 3 arguments",
		},
		{
			name: "fs_grep_conflicting_opts_then_opts",
			code: `fs.grep("alpha", { glob: "*.go" }, { ignoreCase: true })`,
			want: "cannot be passed after",
		},
		{
			name: "fs_grep_conflicting_limit_then_opts",
			code: `fs.grep("alpha", 10, { ignoreCase: true })`,
			want: "cannot be passed after",
		},
		{
			name: "fs_findSymbol_trailing_fourth_arg",
			code: `fs.findSymbol("alpha", "*.go", 10, { ignoreCase: true })`,
			want: "at most 3 arguments",
		},
		// #7: Invalid options validated even on empty/blank/overridden batch inputs.
		{
			name: "fs_readSmart_empty_array_bad_opts",
			code: `fs.readSmart([], { bogus: 1 })`,
			want: "unknown option",
		},
		{
			name: "fs_readSmart_blank_array_bad_opts",
			code: `fs.readSmart(["   "], 123)`,
			want: "plain object",
		},
		{
			name: "fs_grepMany_empty_array_bad_flags",
			code: `fs.grepMany([], { flags: "z" })`,
			want: "flags",
		},
		{
			name: "fs_grepMany_null_items_bad_flags",
			code: `fs.grepMany([null, undefined], { flags: "z" })`,
			want: "flags",
		},
		{
			name: "fs_grepMany_overridden_item_flags_bad_top_flags",
			code: `fs.grepMany([{ pattern: "alpha", flags: "i" }], { flags: "z" })`,
			want: "flags",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allow := true
			res := runCodeExec(ExecRequest{
				Cwd:        dir,
				AllowShell: &allow,
				Code:       tc.code,
			})
			if res.Error == "" || !strings.Contains(res.Error, tc.want) {
				t.Fatalf("%s: got err=%q, want substring %q", tc.name, res.Error, tc.want)
			}
		})
	}
}

func TestStitchBatch5ShellStartErrorSurfaced(t *testing.T) {
	// #2: Non-exit launch errors (e.g. non-existent cwd) must be surfaced in stderr instead of empty output.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist-dir")
	code, _, stderr, timedOut := runShellCmdRaw(context.Background(), missingDir, "echo hi", "")
	if code != -1 || timedOut {
		t.Fatalf("got code=%d timedOut=%v, want code=-1 timedOut=false", code, timedOut)
	}
	if strings.TrimSpace(stderr) == "" {
		t.Fatalf("expected non-empty stderr surfacing launch error, got empty stderr")
	}
}

func TestStitchBatch5SessionResetClearsSiblingCwd(t *testing.T) {
	// #6: Resetting one mode clears sticky cwd for sibling mode and peekCwd.
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "hello")
	sid := "stitch-batch5-sibling-reset"

	r1 := runCodeExec(ExecRequest{Cwd: ws, SessionId: sid, ReadOnly: false, Code: `fs.read("a.txt")`})
	if r1.Error != "" {
		t.Fatalf("r1 failed: %s", r1.Error)
	}
	r2 := runCodeExec(ExecRequest{Cwd: ws, SessionId: sid, ReadOnly: true, Code: `fs.read("a.txt")`})
	if r2.Error != "" {
		t.Fatalf("r2 failed: %s", r2.Error)
	}

	// Reset code_read session with a new explicit cwd? No, reset without cwd (fail fast on missing cwd),
	// or reset with ws2; here reset code_exec without RequireCwd (after seeding) then verify peekCwd is empty.
	_ = globalSessionPool.acquire(sid, true, true)
	if got := globalSessionPool.peekCwd(sid, false); got != "" {
		t.Fatalf("expected peekCwd(rw) to be empty after ro reset, got %q", got)
	}
	if got := globalSessionPool.peekCwd(sid, true); got != "" {
		t.Fatalf("expected peekCwd(ro) to be empty after ro reset, got %q", got)
	}
	// Sibling rw call omitting cwd with RequireCwd=true must fail fast instead of reusing pre-reset cwd.
	r3 := runCodeExec(ExecRequest{SessionId: sid, ReadOnly: false, RequireCwd: true, Code: `fs.read("a.txt")`})
	if r3.Error == "" {
		t.Fatalf("expected sibling rw call without cwd after ro reset to fail, got result=%v", r3.Result)
	}
}

func TestStitchBatch5OutputIDConflictsAndSchemaBounds(t *testing.T) {
	dir := t.TempDir()
	// #8: outputId combined with code/files/edits/resetSession and negative outputOffset are rejected.
	for _, tc := range []struct {
		name string
		req  ExecRequest
		want string
	}{
		{"outputId_with_code", ExecRequest{Cwd: dir, OutputId: "out_1", Code: `1+1`}, "outputId cannot be combined"},
		{"outputId_with_files", ExecRequest{Cwd: dir, OutputId: "out_1", Files: map[string]string{"a.txt": "x"}}, "outputId cannot be combined"},
		{"outputId_with_edits", ExecRequest{Cwd: dir, OutputId: "out_1", Edits: []StagedEdit{{Path: "a.txt", Target: "x", Replacement: "y"}}}, "outputId cannot be combined"},
		{"outputId_with_reset", ExecRequest{Cwd: dir, OutputId: "out_1", ResetSession: true}, "outputId cannot be combined"},
		{"negative_outputOffset", ExecRequest{Cwd: dir, OutputId: "out_1", OutputOffset: -5}, "outputOffset must be >= 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(tc.req)
			if res.Error == "" || !strings.Contains(res.Error, tc.want) {
				t.Fatalf("%s: got err=%q, want substring %q", tc.name, res.Error, tc.want)
			}
		})
	}

	// Verify numeric bounds on both schemas.
	for name, schema := range map[string]map[string]any{
		"code_read": mcpschema.CodeReadInputSchema(),
		"code_exec": mcpschema.CodeExecInputSchema(),
	} {
		props := schema["properties"].(map[string]any)
		if props["outputOffset"].(map[string]any)["minimum"] != 0 {
			t.Fatalf("%s outputOffset missing minimum:0", name)
		}
		if props["timeoutMs"].(map[string]any)["minimum"] != 1 || props["timeoutMs"].(map[string]any)["maximum"] != 300000 {
			t.Fatalf("%s timeoutMs missing bounds", name)
		}
		if props["maxOutputBytes"].(map[string]any)["minimum"] != 1 || props["maxOutputBytes"].(map[string]any)["maximum"] != 10000 {
			t.Fatalf("%s maxOutputBytes missing bounds", name)
		}
	}
}

func TestStitchBatch5MainJSONRPC20AndNoHTMLEscapeAndCodeAPIDocs(t *testing.T) {
	dir := t.TempDir()
	// #9 & #13: Parse error has id:null, array returns -32600, {} returns -32600, notification returns no output,
	// and code output is NOT HTML-escaped (<, >, & stay literal).
	in := strings.Join([]string{
		`{bad`,
		`[1,2,3]`,
		`{}`,
		`{"jsonrpc":"2.0","method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":` + mustJSON(dir) + `,"code":"'a < b && c > d'"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := serveStdioWithWorkers(strings.NewReader(in), &out, 1); err != nil {
		t.Fatalf("serveStdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"id":null`) || !strings.Contains(lines[0], "-32700") {
		t.Fatalf("line 0 expected parse error with id:null, got %s", lines[0])
	}
	if !strings.Contains(lines[1], `"id":null`) || !strings.Contains(lines[1], "-32600") {
		t.Fatalf("line 1 expected -32600 with id:null for array, got %s", lines[1])
	}
	if !strings.Contains(lines[2], `"id":null`) || !strings.Contains(lines[2], "-32600") {
		t.Fatalf("line 2 expected -32600 with id:null for {}, got %s", lines[2])
	}
	if strings.Contains(lines[3], `\u003c`) || strings.Contains(lines[3], `\u003e`) || strings.Contains(lines[3], `\u0026`) {
		t.Fatalf("line 3 unexpectedly HTML-escaped code output: %s", lines[3])
	}
	if !strings.Contains(lines[3], `a < b && c > d`) {
		t.Fatalf("line 3 missing unescaped code output: %s", lines[3])
	}

	// #10: code_api accurately documents files as {[path]: content} map and edits as non-global tool param.
	if !strings.Contains(apiReference, "files -> {[path]: content}") || !strings.Contains(apiReference, "not a JS global") {
		t.Fatalf("apiReference missing accurate files/edits global docs")
	}
}

func TestStitchBatch5BigIntCompoundAssignmentSingleEval(t *testing.T) {
	// #11: super[k] and yield RHS compound assignments must evaluate target/key once.
	dir := t.TempDir()
	code := `
let keyCalls = 0;
let objCalls = 0;
class Base {}
Base.prototype.a = 10n;
Base.prototype.b = 20n;
class Sub extends Base {
  testSuper() {
    const pick = () => { keyCalls++; return "a"; };
    super[pick()] += 5n;
    super.b += 3n;
    return [this.a.toString(), this.b.toString()];
  }
}
const s = new Sub();
const superRes = s.testSuper();

const arr = [100n, 200n];
let idx = 0;
const getObj = () => { objCalls++; return arr; };
function* gen() {
  getObj()[idx++] += yield 7n;
  return arr[0].toString() + "," + arr[1].toString();
}
const g = gen();
g.next();
const genDone = g.next(11n).value;

({
  keyCalls,
  objCalls,
  idx,
  superRes,
  genDone
})
`
	res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: code})
	if res.Error != "" {
		t.Fatalf("BigInt compound assignment test failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["keyCalls"] != int64(1) {
		t.Fatalf("super[pick()] += 5n evaluated pick() %v times, want 1", m["keyCalls"])
	}
	if m["objCalls"] != int64(1) || m["idx"] != int64(1) {
		t.Fatalf("getObj()[idx++] += yield evaluated objCalls=%v idx=%v, want 1, 1", m["objCalls"], m["idx"])
	}
	if m["genDone"] != "111,200" {
		t.Fatalf("genDone = %v, want 111,200", m["genDone"])
	}
}

func TestStitchBatch5DynamicArrayGrowthPrintCompactAndSortFastPath(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "a.go"), "package p\nfunc alpha() {}\nfunc beta() {}\n")

	// #12: Pushing 2,000 items onto a host-returned typedDynamicArray succeeds with geometric capacity growth.
	resPush := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
const arr = fs.glob("*.go");
for (let i = 0; i < 2000; i++) arr.push("item_" + i);
({ len: arr.length, first: arr[0], last: arr[arr.length - 1] })
`,
	})
	if resPush.Error != "" {
		t.Fatalf("dynamic array push failed: %s", resPush.Error)
	}
	pm := resPush.Result.(map[string]any)
	if pm["len"] != int64(2001) || pm["last"] != "item_1999" {
		t.Fatalf("unexpected push result: %+v", pm)
	}

	// #15: print/console.log uses compact MCP formatting for grep hits and tabular arrays.
	resPrint := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
print(fs.grep("func"));
console.log([
  { file: "a.go", lines: [1, 2], count: 2 },
  { file: "b.go", lines: [3, 4], count: 2 },
  { file: "c.go", lines: [5, 6], count: 2 }
]);
`,
	})
	if resPrint.Error != "" {
		t.Fatalf("print compact test failed: %s", resPrint.Error)
	}
	if !strings.Contains(resPrint.Stdout, "a.go:\n2: func alpha()") {
		t.Fatalf("expected compact grouped grep output in print stdout, got:\n%s", resPrint.Stdout)
	}
	if !strings.Contains(resPrint.Stdout, "count\tfile\tlines\n2\ta.go\t[1,2]") {
		t.Fatalf("expected compact TSV output with array cells in console.log stdout, got:\n%s", resPrint.Stdout)
	}

	// #18: Array.prototype.sort and toSorted native fast path correctness.
	resSort := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
const s = ["delta", "alpha", "charlie", "bravo"];
const sorted = s.toSorted();
const origFirst = s[0];
s.sort();
const nums = [10, 2, 30, 1].toSorted((a, b) => a - b);
({ origFirst, sorted: sorted.join(","), inPlace: s.join(","), nums: nums.join(",") })
`,
	})
	if resSort.Error != "" {
		t.Fatalf("sort test failed: %s", resSort.Error)
	}
	sm := resSort.Result.(map[string]any)
	if sm["origFirst"] != "delta" || sm["sorted"] != "alpha,bravo,charlie,delta" || sm["inPlace"] != "alpha,bravo,charlie,delta" || sm["nums"] != "1,2,10,30" {
		t.Fatalf("unexpected sort result: %+v", sm)
	}
}

func TestStitchBatch5CompleteGrepPrefiltersAndTabularArraysAndZeroCopyNormalize(t *testing.T) {
	// #19: Fold-case ASCII literals and pure literal alternations are marked complete.
	for _, pat := range []string{`(?i)error`, `alpha|beta|gamma`, `(?i)err|warn|fatal`} {
		re := regexp.MustCompile(pat)
		m := newGrepMatcher(re)
		if !m.complete {
			t.Fatalf("newGrepMatcher(%q).complete = false, want true", pat)
		}
		var gotLines []int
		data := []byte("line 1 ok\nERROR here\nwarn msg\nalpha hit\nBETA miss\n")
		m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			gotLines = append(gotLines, lineNum)
			return true
		})
		var wantLines []int
		for idx, l := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			if re.MatchString(l) {
				wantLines = append(wantLines, idx+1)
			}
		}
		if fmt.Sprint(gotLines) != fmt.Sprint(wantLines) {
			t.Fatalf("pattern %q: got lines %v, want %v", pat, gotLines, wantLines)
		}
	}
	// Non-complete patterns must stay complete=false.
	for _, pat := range []string{`^error$`, `\balpha\b`, `(?i)search`, `foo.*bar`} {
		m := newGrepMatcher(regexp.MustCompile(pat))
		if m.complete {
			t.Fatalf("newGrepMatcher(%q).complete = true, want false", pat)
		}
	}

	// #22: Object arrays with scalar array cells compact to TSV and save bytes over JSON.
	rows := []map[string]any{
		{"file": "a.go", "lines": []int{10, 24, 51}, "syms": []string{"foo", "bar"}},
		{"file": "b.go", "lines": []int{5, 19}, "syms": []string{"baz"}},
		{"file": "c.go", "lines": []int{100}, "syms": []string{"qux", "quux"}},
	}
	ts, ok := extractTabularSlice(rows)
	if !ok {
		t.Fatal("expected extractTabularSlice to compact object array with scalar slice cells")
	}
	rendered := renderTabularSliceFull(ts)
	if !strings.Contains(rendered, "a.go\t[10,24,51]\t[foo,bar]") {
		t.Fatalf("unexpected tabular rendering:\n%s", rendered)
	}

	// #17: normalizeExportedResult avoids reallocating unmodified plain maps/slices.
	plainRows := make([]any, 50)
	for i := range plainRows {
		plainRows[i] = map[string]any{"file": "f.go", "line": int64(i + 1), "ok": true}
	}
	allocs := testing.AllocsPerRun(50, func() {
		_ = normalizeExportedResult(plainRows, 0)
	})
	if allocs > 5 {
		t.Fatalf("expected <=5 allocs for 50-row unmodified plain container normalization, got %.1f", allocs)
	}
}
