package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/dop251/goja"
)

func TestDefaultSessionPersistenceIsolationAndVars(t *testing.T) {
	dir := t.TempDir()
	prev := getServerDefaultSession()
	setServerDefaultSession("test-default-" + t.Name())
	defer setServerDefaultSession(prev)

	// Read-only turn 1 sets vars and verifies session metadata.
	r1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var myCount = 42;
var myFiles = ["a.go", "b.go"];
var myName = "polybot";
print(session.id(), session.persistent(), session.evalCount());
JSON.stringify(session.vars());
`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 error: %s", r1.Error)
	}
	if !strings.Contains(r1.Stdout, "true 1") {
		t.Fatalf("unexpected r1 stdout: %q", r1.Stdout)
	}
	resStr, ok := r1.Result.(string)
	if !ok {
		t.Fatalf("expected string result, got %T (%v)", r1.Result, r1.Result)
	}
	if !strings.Contains(resStr, `"name":"myCount"`) || !strings.Contains(resStr, `"type":"number"`) {
		t.Fatalf("expected myCount in session.vars(), got %s", resStr)
	}
	if !strings.Contains(resStr, `"name":"myFiles"`) || !strings.Contains(resStr, `"isArray":true`) || !strings.Contains(resStr, `"length":2`) {
		t.Fatalf("expected myFiles metadata in session.vars(), got %s", resStr)
	}
	if strings.Contains(resStr, "polybot") || strings.Contains(resStr, "a.go") {
		t.Fatalf("session.vars() must not dump variable values, got %s", resStr)
	}
	if strings.Contains(resStr, `"name":"fs"`) || strings.Contains(resStr, `"name":"session"`) || strings.Contains(resStr, `"name":"Object"`) {
		t.Fatalf("session.vars() must exclude host/builtin globals, got %s", resStr)
	}

	// Read-only turn 2 sees turn 1 state.
	r2 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `({ id: session.id(), evalCount: session.evalCount(), sum: myCount + 1 })`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 error: %s", r2.Error)
	}
	m2, ok := r2.Result.(map[string]any)
	if !ok || m2["evalCount"] != int64(2) || m2["sum"] != int64(43) {
		t.Fatalf("unexpected r2 result: %#v", r2.Result)
	}

	// Read-write call with same default session MUST be isolated from read-only VM.
	rw := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code:     `({ hasMyCount: typeof myCount !== "undefined", evalCount: session.evalCount() })`,
	})
	if rw.Error != "" {
		t.Fatalf("rw error: %s", rw.Error)
	}
	mrw, ok := rw.Result.(map[string]any)
	if !ok || mrw["hasMyCount"] != false || mrw["evalCount"] != int64(1) {
		t.Fatalf("expected ro/rw isolation, got %#v", rw.Result)
	}

	// Explicit sessionId overrides default session.
	override := runCodeExec(ExecRequest{
		ReadOnly:  true,
		Cwd:       dir,
		SessionId: "explicit-" + t.Name(),
		Code:      `({ id: session.id(), hasMyCount: typeof myCount !== "undefined" })`,
	})
	if override.Error != "" {
		t.Fatalf("override error: %s", override.Error)
	}
	mov, ok := override.Result.(map[string]any)
	if !ok || mov["hasMyCount"] != false || mov["id"] != "explicit-"+t.Name() {
		t.Fatalf("expected explicit session override, got %#v", override.Result)
	}

	// Persistent let redeclaration gets actionable hint.
	l1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `let dupVar = 1;`,
	})
	if l1.Error != "" {
		t.Fatalf("l1 error: %s", l1.Error)
	}
	l2 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `let dupVar = 2;`,
	})
	if l2.Error == "" || !strings.Contains(l2.Error, "use var for reusable names") {
		t.Fatalf("expected persistent redeclaration hint, got %q", l2.Error)
	}

	// Ephemeral call reports persistent: false.
	setServerDefaultSession("")
	eph := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `session.info()`,
	})
	if eph.Error != "" {
		t.Fatalf("eph error: %s", eph.Error)
	}
	meph := eph.Result.(map[string]any)
	if meph["persistent"] != false || meph["id"] != "" || meph["evalCount"] != 0 {
		t.Fatalf("unexpected ephemeral session info: %#v", meph)
	}
}

func TestReadManyAndGrepManyParallel(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"a.go":    "package a\nfunc Alpha() {}\n// CALL Beta()\n",
		"b.go":    "package b\nfunc Beta() {}\n// CALL Gamma()\n",
		"c.go":    "package c\nfunc Gamma() {}\n// NOTE Alpha\n",
		"d.go":    "package d\nfunc Delta() {}\n// line2\n// line3\n// line4\n",
		"e.go":    "package e\nfunc Epsilon() {}\n// CALL Delta()\n",
		"f.go":    "package f\nfunc Zeta() {}\n// CALL Epsilon()\n",
		"bin.dat": "abc\x00def",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// fs.readMany: 6+ items triggers parallel wave path, supports line slices, missing optional, binary, truncation.
	r := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var res = fs.readMany([
  "a.go",
  { path: "d.go", startLine: 2, endLine: 4, numbered: true },
  "missing.go",
  "bin.dat",
  "b.go",
  "c.go"
], { maxBytesPerFile: 120 });
if (!Array.isArray(res) || res.map(function(x){ return x.path; }).length !== 6) throw new Error("not JS array");
JSON.stringify(res);
`,
	})
	if r.Error != "" {
		t.Fatalf("readMany error: %s", r.Error)
	}
	var got []readManyResult
	if err := json.Unmarshal([]byte(r.Result.(string)), &got); err != nil {
		t.Fatalf("unmarshal readMany: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 results, got %d", len(got))
	}
	if !got[0].Exists || got[0].Path != "a.go" || !strings.Contains(got[0].Text, "func Alpha") {
		t.Fatalf("unexpected item 0: %+v", got[0])
	}
	if !got[1].Exists || got[1].StartLine != 2 || got[1].EndLine != 4 || !strings.Contains(got[1].Text, "2:func Delta") {
		t.Fatalf("unexpected item 1: %+v", got[1])
	}
	if got[2].Exists || got[2].Error == "" {
		t.Fatalf("expected missing optional item 2, got %+v", got[2])
	}
	if !got[3].Exists || got[3].Error != "binary file" {
		t.Fatalf("expected binary file marker on item 3, got %+v", got[3])
	}

	// optional: false fails on missing file.
	rFail := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.readMany(["a.go", "nope.go"], { optional: false })`,
	})
	if rFail.Error == "" {
		t.Fatalf("expected error for missing file with optional:false")
	}

	// Truncation check.
	rTrunc := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.readMany(["d.go"], { maxBytesPerFile: 10 })`,
	})
	if rTrunc.Error != "" {
		t.Fatalf("readMany trunc error: %s", rTrunc.Error)
	}
	tArr := rTrunc.Result.([]any)
	tItem := tArr[0].(readManyResult)
	if !tItem.Truncated {
		t.Fatalf("expected truncated:true, got %+v", tItem)
	}

	// fs.readMany sees staged edits in code_exec.
	rStaged := runCodeExec(ExecRequest{
		ReadOnly: false,
		DryRun:   true,
		Cwd:      dir,
		Code: `
fs.edit("a.go", "Alpha", "AlphaStaged");
var res = fs.readMany(["a.go"]);
res[0].text;
`,
	})
	if rStaged.Error != "" || !strings.Contains(rStaged.Result.(string), "AlphaStaged") {
		t.Fatalf("expected staged edit visible to readMany, err=%q res=%#v", rStaged.Error, rStaged.Result)
	}

	// fs.grepMany single-pass grouped search + mixed object spec.
	g := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var hits = fs.grepMany([
  /func Alpha/,
  { pattern: "CALL \\w+", name: "calls", maxHits: 3 },
  { pattern: "epsilon", glob: "e.go", maxHits: 5 }
], "*.go");
JSON.stringify({ totalHits: hits.totalHits, truncated: hits.truncated, items: hits });
`,
	})
	if g.Error != "" {
		t.Fatalf("grepMany error: %s", g.Error)
	}
	var gm struct {
		TotalHits int              `json:"totalHits"`
		Truncated bool             `json:"truncated"`
		Items     []grepManyResult `json:"items"`
	}
	if err := json.Unmarshal([]byte(g.Result.(string)), &gm); err != nil {
		t.Fatalf("unmarshal grepMany: %v", err)
	}
	if len(gm.Items) != 3 {
		t.Fatalf("expected 3 grepMany results, got %d", len(gm.Items))
	}
	if gm.Items[0].Count != 1 || gm.Items[0].Hits[0].File != "a.go" {
		t.Fatalf("unexpected item 0: %+v", gm.Items[0])
	}
	if gm.Items[1].Name != "calls" || gm.Items[1].Count != 3 || !gm.Items[1].Truncated || !gm.Truncated {
		t.Fatalf("unexpected item 1 (expect truncated at 3): %+v (top trunc=%v)", gm.Items[1], gm.Truncated)
	}
	if gm.Items[2].Count != 0 {
		// Case-sensitive string pattern "epsilon" should not match "Epsilon".
		t.Fatalf("expected case-sensitive miss on item 2, got %+v", gm.Items[2])
	}
}

func TestReadManyAndGrepManyTypeErrorsAndSparseArrays(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	typeErrCases := []struct {
		name    string
		code    string
		wantSub string
	}{
		{
			name:    "readMany missing arg",
			code:    `fs.readMany()`,
			wantSub: "fs.readMany(paths, opts?) requires an array of paths or {path, startLine?, endLine?, numbered?} objects",
		},
		{
			name:    "readMany null arg",
			code:    `fs.readMany(null)`,
			wantSub: "fs.readMany(paths, opts?) requires an array of paths or {path, startLine?, endLine?, numbered?} objects",
		},
		{
			name:    "readMany non-array first arg",
			code:    `fs.readMany("a.go")`,
			wantSub: "fs.readMany(paths, opts?): first argument must be an array",
		},
		{
			name:    "readMany non-object opts",
			code:    `fs.readMany(["a.go"], "bad")`,
			wantSub: "fs.readMany(paths, opts?): opts must be an object",
		},
		{
			name:    "readMany item missing path",
			code:    `fs.readMany([{ startLine: 1 }])`,
			wantSub: "fs.readMany(paths, opts?): item 0 missing non-empty path",
		},
		{
			name:    "readMany item blank path",
			code:    `fs.readMany(["a.go", { path: "   " }])`,
			wantSub: "fs.readMany(paths, opts?): item 1 missing non-empty path",
		},
		{
			name:    "grepMany missing arg",
			code:    `fs.grepMany()`,
			wantSub: "fs.grepMany(patterns, globOrDir?, opts?) requires an array of patterns",
		},
		{
			name:    "grepMany null arg",
			code:    `fs.grepMany(null)`,
			wantSub: "fs.grepMany(patterns, globOrDir?, opts?) requires an array of patterns",
		},
		{
			name:    "grepMany non-array first arg",
			code:    `fs.grepMany("Alpha")`,
			wantSub: "fs.grepMany(patterns, globOrDir?, opts?): first argument must be an array",
		},
		{
			name:    "grepMany item missing pattern",
			code:    `fs.grepMany([/Alpha/, { name: "missing" }])`,
			wantSub: "fs.grepMany(patterns, globOrDir?, opts?): item 1 missing pattern",
		},
	}
	for _, tc := range typeErrCases {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{
				ReadOnly: true,
				Cwd:      dir,
				Code:     tc.code,
			})
			if r.Error == "" || !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.wantSub) {
				t.Fatalf("expected TypeError containing %q, got %q", tc.wantSub, r.Error)
			}
		})
	}

	// Empty and sparse/null/whitespace arrays for fs.readMany and fs.grepMany.
	rSparse := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var rEmpty = fs.readMany([]);
var rSparse = fs.readMany([null, undefined, "   ", ,]);
var rMixed = fs.readMany([null, "a.go", undefined, "  "]);
var gEmpty = fs.grepMany([]);
var gAllNull = fs.grepMany([null, undefined, ,]);
var gMixed = fs.grepMany([null, /Alpha/, undefined], "*.go");
JSON.stringify({
  rEmptyIsArr: Array.isArray(rEmpty),
  rEmptyLen: rEmpty.length,
  rSparseIsArr: Array.isArray(rSparse),
  rSparseLen: rSparse.length,
  rMixedLen: rMixed.length,
  rMixedPath: rMixed[0].path,
  gEmptyIsArr: Array.isArray(gEmpty),
  gEmptyLen: gEmpty.length,
  gEmptyTotal: gEmpty.totalHits,
  gEmptyTrunc: gEmpty.truncated,
  gAllNullIsArr: Array.isArray(gAllNull),
  gAllNullLen: gAllNull.length,
  gAllNullTotal: gAllNull.totalHits,
  gAllNullTrunc: gAllNull.truncated,
  gMixedLen: gMixed.length,
  gMixedTotal: gMixed.totalHits
});
`,
	})
	if rSparse.Error != "" {
		t.Fatalf("sparse array test error: %s", rSparse.Error)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(rSparse.Result.(string)), &got); err != nil {
		t.Fatalf("unmarshal sparse result: %v", err)
	}
	if got["rEmptyIsArr"] != true || got["rEmptyLen"] != float64(0) ||
		got["rSparseIsArr"] != true || got["rSparseLen"] != float64(0) ||
		got["rMixedLen"] != float64(1) || got["rMixedPath"] != "a.go" {
		t.Fatalf("unexpected readMany sparse results: %#v", got)
	}
	if got["gEmptyIsArr"] != true || got["gEmptyLen"] != float64(0) ||
		got["gEmptyTotal"] != float64(0) || got["gEmptyTrunc"] != false ||
		got["gAllNullIsArr"] != true || got["gAllNullLen"] != float64(0) ||
		got["gAllNullTotal"] != float64(0) || got["gAllNullTrunc"] != false ||
		got["gMixedLen"] != float64(1) || got["gMixedTotal"] != float64(1) {
		t.Fatalf("unexpected grepMany sparse results: %#v", got)
	}
}

func TestReadManyQuotaExhaustionCancelsEvenWhenOptional(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("line of text\n", 10)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(realDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name string
		code string
	}{
		{
			name: "full file read",
			code: `readMany(["a.txt", "b.txt", "c.txt"], { optional: true })`,
		},
		{
			name: "line range read",
			code: `readMany([{ path: "a.txt", startLine: 1, endLine: 5 }, { path: "b.txt", startLine: 1, endLine: 5 }], { optional: true })`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := &sandbox{
				ctx:      context.Background(),
				root:     realDir,
				realRoot: realDir,
				staged:   make(map[string][]byte),
				ledger:   newExecLedger(),
			}
			// Leave only 5 bytes of read budget so every file exceeds quota.
			if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - 5); err != nil {
				t.Fatal(err)
			}
			vm := goja.New()
			if err := vm.Set("readMany", func(call goja.FunctionCall) goja.Value {
				return fsReadMany(vm, sb, call)
			}); err != nil {
				t.Fatal(err)
			}
			_, runErr := vm.RunString(tc.code)
			if runErr == nil {
				t.Fatalf("expected quota error even with optional:true, got nil")
			}
			if !errors.Is(runErr, errReadQuotaExceeded) && !strings.Contains(runErr.Error(), errReadQuotaExceeded.Error()) {
				t.Fatalf("expected errReadQuotaExceeded, got %v", runErr)
			}
		})
	}
}

func TestGrepManyIgnoreOrderGrouping(t *testing.T) {
	// Unit test groupGrepManySpecs: identical (globPat, ignore) in different order share one group.
	ig1 := []string{"vendor/**", "dist/**"}
	ig2 := []string{"dist/**", "vendor/**"}
	specs := []grepManySpec{
		{origIdx: 0, rawPattern: "p0", globPat: "*.go", ignore: ig1},
		{origIdx: 1, rawPattern: "p1", globPat: "*.txt", ignore: []string{"tmp/**"}},
		{origIdx: 2, rawPattern: "p2", globPat: "*.go", ignore: ig2},
		{origIdx: 3, rawPattern: "p3", globPat: "*.go", ignore: []string{"dist/**"}},
	}
	groups := groupGrepManySpecs(specs)
	if len(groups) != 3 {
		t.Fatalf("expected 3 groups, got %d: %#v", len(groups), groups)
	}
	if len(groups[0]) != 2 || groups[0][0].origIdx != 0 || groups[0][1].origIdx != 2 {
		t.Fatalf("expected group 0 to merge specs 0 and 2, got %#v", groups[0])
	}
	if len(groups[1]) != 1 || groups[1][0].origIdx != 1 {
		t.Fatalf("expected group 1 to contain spec 1 (preserving first-seen order), got %#v", groups[1])
	}
	if len(groups[2]) != 1 || groups[2][0].origIdx != 3 {
		t.Fatalf("expected group 2 to contain spec 3, got %#v", groups[2])
	}
	// Verify original ignore slice was not mutated in place.
	if ig1[0] != "vendor/**" || ig1[1] != "dist/**" {
		t.Fatalf("groupGrepManySpecs mutated input ignore slice: %#v", ig1)
	}

	// End-to-end JS verification with differently ordered ignore lists.
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"keep.go":        "package main\n// TOKEN_ONE TOKEN_TWO\n",
		"skip1/bad1.go":  "package skip1\n// TOKEN_ONE\n",
		"skip2/bad2.go":  "package skip2\n// TOKEN_TWO\n",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	r := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var hits = fs.grepMany([
  { pattern: "TOKEN_ONE", glob: "**/*.go", ignore: ["skip2/**", "skip1/**"] },
  { pattern: "TOKEN_TWO", glob: "**/*.go", ignore: ["skip1/**", "skip2/**"] }
]);
JSON.stringify({ totalHits: hits.totalHits, truncated: hits.truncated, items: hits });
`,
	})
	if r.Error != "" {
		t.Fatalf("grepMany ignore-order error: %s", r.Error)
	}
	var gm struct {
		TotalHits int              `json:"totalHits"`
		Truncated bool             `json:"truncated"`
		Items     []grepManyResult `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.Result.(string)), &gm); err != nil {
		t.Fatalf("unmarshal grepMany ignore-order: %v", err)
	}
	if gm.TotalHits != 2 || gm.Truncated || len(gm.Items) != 2 {
		t.Fatalf("unexpected ignore-order grepMany summary: %+v", gm)
	}
	if gm.Items[0].Count != 1 || gm.Items[0].Hits[0].File != "keep.go" ||
		gm.Items[1].Count != 1 || gm.Items[1].Hits[0].File != "keep.go" {
		t.Fatalf("expected only keep.go hits, got %+v", gm.Items)
	}
}

func TestAsyncAwaitHintsAndPromiseUnwrap(t *testing.T) {
	dir := t.TempDir()

	// Top-level await triggers a targeted hint mentioning async wrappers and parallel helpers.
	rTopAwait := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `await Promise.resolve(1);`,
	})
	if rTopAwait.Error == "" || !strings.Contains(rTopAwait.Error, "fs.readMany") || !strings.Contains(rTopAwait.Error, "fs.grepMany") {
		t.Fatalf("expected targeted top-level await hint, got %q", rTopAwait.Error)
	}

	// async function + await settles synchronously and unwraps fulfilled Promise result.
	rAsync := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `(async function run() { var a = await Promise.all([Promise.resolve(10), 20]); return a[0] + a[1]; })();`,
	})
	if rAsync.Error != "" || rAsync.Result != int64(30) {
		t.Fatalf("expected async/await Promise.all to unwrap to 30, err=%q res=%#v", rAsync.Error, rAsync.Result)
	}

	rFulfilled := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `Promise.all([Promise.resolve(1), Promise.resolve(2), 3])`,
	})
	if rFulfilled.Error != "" {
		t.Fatalf("Promise.all error: %s", rFulfilled.Error)
	}
	arr, ok := rFulfilled.Result.([]any)
	if !ok || len(arr) != 3 || arr[0] != int64(1) || arr[2] != int64(3) {
		t.Fatalf("expected unwrapped Promise.all [1,2,3], got %#v", rFulfilled.Result)
	}

	rRejected := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `Promise.reject("boom")`,
	})
	if !strings.Contains(rRejected.Error, "Promise rejected: boom") {
		t.Fatalf("expected rejected promise error, got %q", rRejected.Error)
	}

	rPending := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `new Promise(function() {})`,
	})
	if rPending.Error != "" {
		t.Fatalf("unexpected error on pending promise: %s", rPending.Error)
	}
	if s, ok := rPending.Result.(string); !ok || !strings.Contains(s, "pending Promise") || !strings.Contains(s, "no async event loop") {
		t.Fatalf("expected pending promise hint, got %#v", rPending.Result)
	}
}

func TestAuditLogRecordsExecShellAndErrors(t *testing.T) {
	dir := t.TempDir()
	auditPath := filepath.Join(t.TempDir(), "nested", "audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatalf("openAuditLogger: %v", err)
	}
	prev := setGlobalAuditLogger(logger)
	defer func() {
		setGlobalAuditLogger(prev)
		_ = logger.Close()
	}()

	// Verify 0600 permissions.
	if info, err := os.Stat(auditPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 audit file mode, got %o", info.Mode().Perm())
	}

	r1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `print("hi")`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 error: %s", r1.Error)
	}
	r2 := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code:     `fs.write("x.txt", "hello"); sh.parallel(["echo one", "echo two"]);`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 error: %s", r2.Error)
	}
	r3 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `const = broken;`,
	})
	if r3.Error == "" {
		t.Fatal("expected syntax error")
	}

	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 audit lines, got %d:\n%s", len(lines), string(raw))
	}
	var e1, e2, e3 auditEntry
	if err := json.Unmarshal([]byte(lines[0]), &e1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &e2); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[2]), &e3); err != nil {
		t.Fatal(err)
	}
	if e1.Tool != "code_read" || e1.CodeHash == "" {
		t.Fatalf("unexpected e1: %+v", e1)
	}
	if e2.Tool != "code_exec" || len(e2.EditedFiles) != 1 || e2.EditedFiles[0] != "x.txt" || len(e2.ShellCommands) != 2 {
		t.Fatalf("unexpected e2: %+v", e2)
	}
	if e3.Error == "" || !strings.Contains(e3.Error, "SyntaxError") {
		t.Fatalf("unexpected e3: %+v", e3)
	}
}

func TestNetFetchSecurityAndBehavior(t *testing.T) {
	dir := t.TempDir()

	// Disabled by default: net is undefined.
	prev := setGlobalNetPolicy(nil)
	defer setGlobalNetPolicy(prev)
	rOff := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `typeof net`,
	})
	if rOff.Error != "" || rOff.Result != "undefined" {
		t.Fatalf("expected net undefined when disabled, err=%q res=%#v", rOff.Error, rOff.Result)
	}

	// Host allowlist matching rules.
	allow := parseFetchAllowHosts("API.Example.com, *.trusted.org, https://foo.bar:8443/path")
	if !isHostAllowed("api.example.com", allow) || !isHostAllowed("api.example.com.", allow) {
		t.Fatalf("expected exact host match in %v", allow)
	}
	if !isHostAllowed("sub.trusted.org", allow) || isHostAllowed("trusted.org", allow) || isHostAllowed("eviltrusted.org", allow) {
		t.Fatalf("wildcard host check failed for %v", allow)
	}
	if !isHostAllowed("foo.bar", allow) || isHostAllowed("evil.com", allow) {
		t.Fatalf("normalized host check failed for %v", allow)
	}

	// SSRF IP blocking.
	blocked := []string{
		"127.0.0.1", "::1", "::ffff:127.0.0.1",
		"10.0.0.1", "172.16.5.4", "192.168.1.2",
		"169.254.169.254", "fe80::1", "100.64.0.1",
		"0.0.0.0", "224.0.0.1", "255.255.255.255",
	}
	for _, s := range blocked {
		if !isBlockedIP(netip.MustParseAddr(s)) {
			t.Fatalf("expected IP %s to be blocked", s)
		}
	}
	allowedIPs := []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"}
	for _, s := range allowedIPs {
		if isBlockedIP(netip.MustParseAddr(s)) {
			t.Fatalf("expected public IP %s to be allowed", s)
		}
	}

	// URL validation: fail-closed empty allowlist, bad scheme, userinfo.
	emptyPol := &netPolicy{Enabled: true}
	if _, err := validateFetchURL("https://example.com", emptyPol); err == nil {
		t.Fatal("expected empty allowlist to fail closed")
	}
	pol := &netPolicy{Enabled: true, AllowHosts: []string{"example.com"}}
	for _, bad := range []string{"file:///etc/passwd", "ftp://example.com/a", "https://u:p@example.com/", "https://evil.com/"} {
		if _, err := validateFetchURL(bad, pol); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}

	// Live httptest server for SSRF guard + allowed local test mode.
	var otherHeaders http.Header
	var srvFinalHeaders http.Header
	var srvURLStr string
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHeaders = r.Header.Clone()
		if r.URL.Path == "/bounce-back" {
			http.Redirect(w, r, srvURLStr+"/final", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("other"))
	}))
	defer otherSrv.Close()
	otherURL, _ := url.Parse(otherSrv.URL)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"method":"` + r.Method + `"}`))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("x", 100)))
		case "/redir-evil":
			http.Redirect(w, r, "https://evil.example/secret", http.StatusFound)
		case "/redir-other":
			http.Redirect(w, r, otherSrv.URL+"/x", http.StatusFound)
		case "/redir-same":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/redir-bounce":
			http.Redirect(w, r, otherSrv.URL+"/bounce-back", http.StatusFound)
		case "/final":
			srvFinalHeaders = r.Header.Clone()
			_, _ = w.Write([]byte("final"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURLStr = srv.URL
	srvURL, _ := url.Parse(srv.URL)

	// SSRF dial guard blocks 127.0.0.1 even when host is allowlisted.
	setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{srvURL.Hostname()}})
	rSSRF := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch(` + `"` + srv.URL + `/json")`,
	})
	if !strings.Contains(rSSRF.Error, "SSRF guard") {
		t.Fatalf("expected SSRF guard block on loopback, got %q", rSSRF.Error)
	}

	// Test-only private-IP bypass on the same host tests full fetch semantics.
	sid := "net-toggle-" + t.Name()
	setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{srvURL.Hostname(), otherURL.Hostname(), "localhost"}, allowPrivateForTest: true})

	rGet := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Cwd:       dir,
		Code: `
var res = net.fetch("` + srv.URL + `/json");
var big = net.fetch("` + srv.URL + `/big", { maxBytes: 20 });
JSON.stringify({ ok: res.ok, status: res.status, data: res.json(), bigTrunc: big.truncated, bigBytes: big.bytes });
`,
	})
	if rGet.Error != "" {
		t.Fatalf("rGet error: %s", rGet.Error)
	}
	if !strings.Contains(rGet.Result.(string), `"method":"GET"`) || !strings.Contains(rGet.Result.(string), `"bigTrunc":true`) || !strings.Contains(rGet.Result.(string), `"bigBytes":20`) {
		t.Fatalf("unexpected rGet: %s", rGet.Result.(string))
	}

	// Read-only mode blocks POST; exec mode allows POST.
	rROPost := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Cwd:       dir,
		Code:      `net.fetch("` + srv.URL + `/json", { method: "POST" })`,
	})
	if !strings.Contains(rROPost.Error, "not allowed in read-only") {
		t.Fatalf("expected read-only POST block, got %q", rROPost.Error)
	}

	rRWPost := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/json", { method: "POST", body: "hi" }).json().method`,
	})
	if rRWPost.Error != "" || rRWPost.Result != "POST" {
		t.Fatalf("expected exec POST to succeed, err=%q res=%#v", rRWPost.Error, rRWPost.Result)
	}

	// Redirect to non-allowlisted host is blocked.
	rRedir := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/redir-evil")`,
	})
	if !strings.Contains(rRedir.Error, "redirect blocked") {
		t.Fatalf("expected redirect block, got %q", rRedir.Error)
	}

	// Same-origin redirect preserves caller headers.
	srvFinalHeaders = nil
	rSameOrig := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `net.fetch("` + srv.URL + `/redir-same", {
			headers: {
				"Authorization": "Bearer secret",
				"Cookie": "sid=abc",
				"X-API-Key": "k-123",
				"Proxy-Authorization": "Basic p",
				"Accept": "text/plain"
			}
		}).body`,
	})
	if rSameOrig.Error != "" || rSameOrig.Result != "final" {
		t.Fatalf("expected same-origin redirect to succeed, err=%q res=%#v", rSameOrig.Error, rSameOrig.Result)
	}
	if srvFinalHeaders.Get("Authorization") != "Bearer secret" || srvFinalHeaders.Get("Cookie") != "sid=abc" || srvFinalHeaders.Get("X-API-Key") != "k-123" || srvFinalHeaders.Get("Accept") != "text/plain" {
		t.Fatalf("expected same-origin redirect to keep headers, got %v", srvFinalHeaders)
	}

	// Cross-port redirect on same host (127.0.0.1:<portA> -> 127.0.0.1:<portB>) strips sensitive headers.
	otherHeaders = nil
	rCrossPort := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `net.fetch("` + srv.URL + `/redir-other", {
			headers: {
				"Authorization": "Bearer secret",
				"Cookie": "sid=abc",
				"Cookie2": "v=1",
				"X-API-Key": "k-123",
				"X-Auth-Token": "tok-123",
				"Proxy-Authorization": "Basic p",
				"Accept": "text/plain"
			}
		}).body`,
	})
	if rCrossPort.Error != "" || rCrossPort.Result != "other" {
		t.Fatalf("expected cross-port redirect to succeed, err=%q res=%#v", rCrossPort.Error, rCrossPort.Result)
	}
	for _, h := range []string{"Authorization", "Cookie", "Cookie2", "X-API-Key", "X-Auth-Token", "Proxy-Authorization"} {
		if got := otherHeaders.Get(h); got != "" {
			t.Fatalf("expected %s stripped on cross-port redirect, got %q", h, got)
		}
	}
	if got := otherHeaders.Get("Accept"); got != "text/plain" {
		t.Fatalf("expected non-sensitive Accept header preserved on cross-port redirect, got %q", got)
	}

	// Cross-host redirect (localhost:<portA> -> 127.0.0.1:<portB>) strips custom auth headers.
	otherHeaders = nil
	rCrossHost := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `net.fetch("http://localhost:` + srvURL.Port() + `/redir-other", {
			headers: {
				"Authorization": "Bearer secret",
				"Cookie": "sid=abc",
				"X-API-Key": "k-123",
				"Proxy-Authorization": "Basic p"
			}
		}).body`,
	})
	if rCrossHost.Error != "" || rCrossHost.Result != "other" {
		t.Fatalf("expected cross-host redirect to succeed, err=%q res=%#v", rCrossHost.Error, rCrossHost.Result)
	}
	for _, h := range []string{"Authorization", "Cookie", "X-API-Key", "Proxy-Authorization"} {
		if got := otherHeaders.Get(h); got != "" {
			t.Fatalf("expected %s stripped on cross-host redirect, got %q", h, got)
		}
	}

	// Multi-hop A -> B -> A redirect must not re-attach stripped credentials when returning to A.
	srvFinalHeaders = nil
	rBounce := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `net.fetch("` + srv.URL + `/redir-bounce", {
			headers: {
				"Authorization": "Bearer secret",
				"Cookie": "sid=abc",
				"X-API-Key": "k-123",
				"Proxy-Authorization": "Basic p"
			}
		}).body`,
	})
	if rBounce.Error != "" || rBounce.Result != "final" {
		t.Fatalf("expected A->B->A redirect to succeed, err=%q res=%#v", rBounce.Error, rBounce.Result)
	}
	for _, h := range []string{"Authorization", "Cookie", "X-API-Key", "Proxy-Authorization"} {
		if got := srvFinalHeaders.Get(h); got != "" {
			t.Fatalf("expected %s not re-attached on A->B->A redirect, got %q", h, got)
		}
	}

	// Origin normalization and CheckRedirect unit checks.
	mustURL := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return u
	}
	if !sameOrigin(mustURL("https://a.example.com:443/p"), mustURL("https://A.Example.Com./q")) {
		t.Fatal("expected explicit default HTTPS port and trailing dot to match sameOrigin")
	}
	if !sameOrigin(mustURL("http://a.example.com:80/p"), mustURL("http://a.example.com/q")) {
		t.Fatal("expected explicit default HTTP port to match sameOrigin")
	}
	if sameOrigin(mustURL("https://a.example.com/p"), mustURL("http://a.example.com/p")) {
		t.Fatal("expected different schemes not to match sameOrigin")
	}
	if sameOrigin(mustURL("https://a.example.com:8443/p"), mustURL("https://a.example.com/p")) {
		t.Fatal("expected different ports not to match sameOrigin")
	}

	redirClient := buildSafeHTTPClient(&netPolicy{Enabled: true, AllowHosts: []string{"a.example.com", "b.example.com"}}, 0)

	// Cross-host redirect strips Authorization, Cookie, Cookie2, X-API-Key, Proxy-Authorization, X-Auth-Token.
	prevReq, _ := http.NewRequest("GET", "https://a.example.com/start", nil)
	prevReq.Header.Set("Authorization", "Bearer secret")
	prevReq.Header.Set("Cookie", "sid=abc")
	nextReq, _ := http.NewRequest("GET", "https://b.example.com/end", nil)
	nextReq.Header.Set("Authorization", "Bearer secret")
	nextReq.Header.Set("Cookie", "sid=abc")
	nextReq.Header.Set("Cookie2", "v=1")
	nextReq.Header.Set("X-API-Key", "k-123")
	nextReq.Header.Set("Proxy-Authorization", "Basic p")
	nextReq.Header.Set("X-Auth-Token", "tok-123")
	nextReq.Header.Set("Accept", "application/json")
	if err := redirClient.CheckRedirect(nextReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("expected allowlisted redirect to pass: %v", err)
	}
	for _, h := range []string{"Authorization", "Cookie", "Cookie2", "X-API-Key", "Proxy-Authorization", "X-Auth-Token"} {
		if got := nextReq.Header.Get(h); got != "" {
			t.Fatalf("expected %s stripped on cross-host redirect, got %q", h, got)
		}
	}
	if nextReq.Header.Get("Accept") != "application/json" {
		t.Fatalf("expected Accept preserved, got %q", nextReq.Header.Get("Accept"))
	}

	// Same-origin redirect with explicit default port and trailing dot preserves headers.
	sameNormPrev, _ := http.NewRequest("GET", "https://a.example.com:443/start", nil)
	sameNormNext, _ := http.NewRequest("GET", "https://a.example.com./next", nil)
	sameNormNext.Header.Set("Authorization", "Bearer keep")
	sameNormNext.Header.Set("X-API-Key", "k-keep")
	if err := redirClient.CheckRedirect(sameNormNext, []*http.Request{sameNormPrev}); err != nil {
		t.Fatalf("expected normalized same-origin redirect to pass: %v", err)
	}
	if sameNormNext.Header.Get("Authorization") != "Bearer keep" || sameNormNext.Header.Get("X-API-Key") != "k-keep" {
		t.Fatalf("expected normalized same-origin redirect to keep headers, got %v", sameNormNext.Header)
	}

	// HTTPS -> HTTP downgrade is blocked (single-hop and multi-hop).
	downNext, _ := http.NewRequest("GET", "http://a.example.com/downgraded", nil)
	if err := redirClient.CheckRedirect(downNext, []*http.Request{prevReq}); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected HTTPS->HTTP downgrade error, got %v", err)
	}
	httpInit, _ := http.NewRequest("GET", "http://a.example.com/init", nil)
	httpsMid, _ := http.NewRequest("GET", "https://a.example.com/mid", nil)
	if err := redirClient.CheckRedirect(downNext, []*http.Request{httpInit, httpsMid}); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected multi-hop HTTP->HTTPS->HTTP downgrade error, got %v", err)
	}

	// HTTP -> HTTPS upgrade is allowed but treated as cross-origin (strips sensitive headers).
	upNext, _ := http.NewRequest("GET", "https://a.example.com/upgraded", nil)
	upNext.Header.Set("Authorization", "Bearer secret")
	upNext.Header.Set("X-API-Key", "k-123")
	if err := redirClient.CheckRedirect(upNext, []*http.Request{httpInit}); err != nil {
		t.Fatalf("expected HTTP->HTTPS upgrade to pass: %v", err)
	}
	if upNext.Header.Get("Authorization") != "" || upNext.Header.Get("X-API-Key") != "" {
		t.Fatalf("expected sensitive headers stripped on HTTP->HTTPS scheme change, got %v", upNext.Header)
	}

	// Toggling global net policy off unbinds net in existing persistent session.
	setGlobalNetPolicy(nil)
	rAfterOff := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Cwd:       dir,
		Code:      `typeof net`,
	})
	if rAfterOff.Error != "" || rAfterOff.Result != "undefined" {
		t.Fatalf("expected net unbound after disabling policy, err=%q res=%#v", rAfterOff.Error, rAfterOff.Result)
	}
}

func TestSanitizeAuditURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"https://api.example.com/v1/items?api_key=secret&x=1#frag", "https://api.example.com/v1/items"},
		{"https://user:pass@api.example.com:8443/v1/items?tok=abc#sec", "https://api.example.com:8443/v1/items"},
		{"https://api.example.com/v1/items?", "https://api.example.com/v1/items"},
		{"http://[::1]:8080/v1/items?k=v#f", "http://[::1]:8080/v1/items"},
		{"http://127.0.0.1:8080/bad\x7fpath?api_key=secret#frag", "http://127.0.0.1:8080/bad\x7fpath"},
		{"http://u:p@bad host/path?secret=1#frag", "http://bad host/path"},
		{"https://example.com/path#frag?k=v", "https://example.com/path"},
	}
	for _, tc := range cases {
		if got := sanitizeAuditURL(tc.in); got != tc.want {
			t.Errorf("sanitizeAuditURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNetFetchAuditLogSanitizesURLsErrorsAndRedirects(t *testing.T) {
	dir := t.TempDir()
	const (
		queryMarker     = "INERT_QUERY_MARKER_9F2A"
		fragMarker      = "INERT_FRAG_MARKER_7C1B"
		redirTokMarker  = "INERT_REDIR_TOKEN_4D8E"
		redirFragMarker = "INERT_REDIR_FRAG_2B6C"
		evilTokMarker   = "INERT_EVIL_TOKEN_1A2B"
		evilFragMarker  = "INERT_EVIL_FRAG_3C4D"
	)
	if err := os.WriteFile(filepath.Join(dir, "creds.txt"), []byte(queryMarker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatalf("openAuditLogger: %v", err)
	}
	prevLogger := setGlobalAuditLogger(logger)
	defer func() {
		setGlobalAuditLogger(prevLogger)
		_ = logger.Close()
	}()
	prevPolicy := setGlobalNetPolicy(nil)
	defer setGlobalNetPolicy(prevPolicy)

	var gotServerQuery string
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"dest":"final"}`))
	}))
	defer otherSrv.Close()
	otherURL, _ := url.Parse(otherSrv.URL)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/items":
			gotServerQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/redir":
			http.Redirect(w, r, otherSrv.URL+"/final/dest?redirect_token="+redirTokMarker+"#"+redirFragMarker, http.StatusFound)
		case "/redir-evil":
			http.Redirect(w, r, "https://evil.example/secret?leak="+evilTokMarker+"#"+evilFragMarker, http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL, _ := url.Parse(srv.URL)

	// 1. Failed fetch (SSRF block) with dynamic query param + fragment.
	setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{srvURL.Hostname()}})
	rSSRF := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var tok = fs.read("creds.txt").trim();
net.fetch("` + srv.URL + `/v1/items?api_key=" + tok + "#` + fragMarker + `");
`,
	})
	if rSSRF.Error == "" || !strings.Contains(rSSRF.Error, "SSRF guard") {
		t.Fatalf("expected SSRF guard error, got %q", rSSRF.Error)
	}
	if strings.Contains(rSSRF.Error, queryMarker) || strings.Contains(rSSRF.Error, fragMarker) {
		t.Fatalf("SSRF error leaked query/fragment: %q", rSSRF.Error)
	}

	// 2. Successful fetch with dynamic query param + fragment (allowPrivateForTest).
	setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname(), otherURL.Hostname()},
		allowPrivateForTest: true,
	})
	rOK := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var tok = fs.read("creds.txt").trim();
var res = net.fetch("` + srv.URL + `/v1/items?api_key=" + tok + "#` + fragMarker + `");
res.url;
`,
	})
	if rOK.Error != "" {
		t.Fatalf("rOK error: %s", rOK.Error)
	}
	if gotServerQuery != "api_key="+queryMarker {
		t.Fatalf("expected outbound request to keep query, got %q", gotServerQuery)
	}
	if resURL, ok := rOK.Result.(string); !ok || !strings.Contains(resURL, "api_key="+queryMarker) {
		t.Fatalf("expected JS res.url to remain intact, got %#v", rOK.Result)
	}

	// 3. Redirecting fetch records sanitized final destination URL in audit log.
	rRedir := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var tok = fs.read("creds.txt").trim();
var res = net.fetch("` + srv.URL + `/redir?api_key=" + tok + "#` + fragMarker + `");
res.url;
`,
	})
	if rRedir.Error != "" {
		t.Fatalf("rRedir error: %s", rRedir.Error)
	}
	if resURL, ok := rRedir.Result.(string); !ok || !strings.Contains(resURL, redirTokMarker) {
		t.Fatalf("expected JS res.url to keep final redirect query, got %#v", rRedir.Result)
	}

	// 4. Blocked redirect with query + fragment must not leak redirect URL secrets.
	rBlockedRedir := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var tok = fs.read("creds.txt").trim();
net.fetch("` + srv.URL + `/redir-evil?api_key=" + tok + "#` + fragMarker + `");
`,
	})
	if rBlockedRedir.Error == "" || !strings.Contains(rBlockedRedir.Error, "redirect blocked") {
		t.Fatalf("expected redirect blocked error, got %q", rBlockedRedir.Error)
	}
	if strings.Contains(rBlockedRedir.Error, evilTokMarker) || strings.Contains(rBlockedRedir.Error, evilFragMarker) ||
		strings.Contains(rBlockedRedir.Error, queryMarker) || strings.Contains(rBlockedRedir.Error, fragMarker) {
		t.Fatalf("blocked redirect error leaked query/fragment: %q", rBlockedRedir.Error)
	}

	// 5. Malformed URL parse error must not leak query or fragment.
	rMalformed := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var tok = fs.read("creds.txt").trim();
net.fetch("` + srv.URL + `/bad\x7f?api_key=" + tok + "#` + fragMarker + `");
`,
	})
	if rMalformed.Error == "" {
		t.Fatal("expected malformed URL error")
	}
	if strings.Contains(rMalformed.Error, queryMarker) || strings.Contains(rMalformed.Error, fragMarker) {
		t.Fatalf("malformed URL error leaked query/fragment: %q", rMalformed.Error)
	}

	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 audit entries, got %d:\n%s", len(lines), string(raw))
	}

	entries := make([]auditEntry, len(lines))
	allSecrets := []string{queryMarker, fragMarker, redirTokMarker, redirFragMarker, evilTokMarker, evilFragMarker}
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &entries[i]); err != nil {
			t.Fatalf("unmarshal audit line %d: %v", i, err)
		}
		for _, secret := range allSecrets {
			if strings.Contains(entries[i].Error, secret) {
				t.Errorf("entry[%d].error leaked %q: %q", i, secret, entries[i].Error)
			}
			for j, nr := range entries[i].NetRequests {
				if strings.Contains(nr.URL, secret) {
					t.Errorf("entry[%d].netRequests[%d].url leaked %q: %q", i, j, secret, nr.URL)
				}
				if strings.Contains(nr.Error, secret) {
					t.Errorf("entry[%d].netRequests[%d].error leaked %q: %q", i, j, secret, nr.Error)
				}
			}
		}
	}

	// Entry 0: failed SSRF fetch.
	if len(entries[0].NetRequests) != 1 || entries[0].NetRequests[0].URL != srv.URL+"/v1/items" {
		t.Fatalf("unexpected entry[0].NetRequests: %+v", entries[0].NetRequests)
	}
	if !strings.Contains(entries[0].NetRequests[0].Error, "SSRF guard") {
		t.Fatalf("expected SSRF guard in entry[0].NetRequests[0].Error, got %q", entries[0].NetRequests[0].Error)
	}

	// Entry 1: successful fetch.
	if len(entries[1].NetRequests) != 1 || entries[1].NetRequests[0].URL != srv.URL+"/v1/items" || entries[1].NetRequests[0].Status != http.StatusOK {
		t.Fatalf("unexpected entry[1].NetRequests: %+v", entries[1].NetRequests)
	}

	// Entry 2: redirected fetch logs sanitized final destination URL.
	wantFinalURL := otherSrv.URL + "/final/dest"
	if len(entries[2].NetRequests) != 1 || entries[2].NetRequests[0].URL != wantFinalURL || entries[2].NetRequests[0].Status != http.StatusOK {
		t.Fatalf("expected sanitized final redirect URL %q, got %+v", wantFinalURL, entries[2].NetRequests)
	}

	// Entry 3: blocked redirect logs sanitized URL and sanitized error.
	if len(entries[3].NetRequests) != 1 || entries[3].NetRequests[0].URL != srv.URL+"/redir-evil" {
		t.Fatalf("unexpected entry[3].NetRequests: %+v", entries[3].NetRequests)
	}
	if !strings.Contains(entries[3].NetRequests[0].Error, "https://evil.example/secret") {
		t.Fatalf("expected sanitized redirect target in error, got %q", entries[3].NetRequests[0].Error)
	}
}

func TestNetFetchQuotas(t *testing.T) {
	dir := t.TempDir()
	prev := getGlobalNetPolicy()
	defer setGlobalNetPolicy(prev)

	// Nil ledger handles checkNetQuota safely.
	var nilLedger *execLedger
	if err := nilLedger.checkNetQuota(1); err != nil {
		t.Fatalf("nil checkNetQuota(1) unexpected error: %v", err)
	}
	if err := nilLedger.checkNetQuota(maxNetCallsPerExec + 1); err == nil || !strings.Contains(err.Error(), "net call quota exceeded") {
		t.Fatalf("nil checkNetQuota(max+1) expected quota error, got: %v", err)
	}

	chunk := []byte(strings.Repeat("a", hardNetMaxBytes))
	var smallHits, chunkHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small":
			smallHits.Add(1)
			_, _ = w.Write([]byte("ok"))
		case "/chunk":
			chunkHits.Add(1)
			_, _ = w.Write(chunk)
		case "/redir-evil":
			http.Redirect(w, r, "https://evil.example/secret", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})

	// Sub-check 1: 50 calls to /small in one code_read execution must hit net call quota.
	rCalls := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
for (var i = 0; i < 50; i++) {
	net.fetch("` + srv.URL + `/small");
}
`,
	})
	if !strings.Contains(rCalls.Error, "net call quota exceeded") {
		t.Fatalf("expected net call quota error, got err=%q res=%#v", rCalls.Error, rCalls.Result)
	}
	if got := int(smallHits.Load()); got != maxNetCallsPerExec {
		t.Fatalf("expected exactly %d server hits before quota cutoff, got %d", maxNetCallsPerExec, got)
	}

	// Failed/errored attempts caught in try/catch still count toward maxNetCallsPerExec.
	rErrLoop := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var quotaErrors = 0;
for (var i = 0; i < 50; i++) {
	try {
		net.fetch("` + srv.URL + `/redir-evil");
	} catch (e) {
		if (String(e).indexOf("net call quota exceeded") >= 0) quotaErrors++;
	}
}
quotaErrors;
`,
	})
	if rErrLoop.Error != "" {
		t.Fatalf("unexpected rErrLoop error: %s", rErrLoop.Error)
	}
	if got, ok := rErrLoop.Result.(int64); !ok || got != int64(50-maxNetCallsPerExec) {
		t.Fatalf("expected %d quota errors in error loop, got %#v", 50-maxNetCallsPerExec, rErrLoop.Result)
	}

	// Sub-check 2: 36 x 2 MiB (72 MiB) downloads in one code_read execution must hit 64 MiB read quota.
	rBytes := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
for (var i = 0; i < 36; i++) {
	net.fetch("` + srv.URL + `/chunk", { maxBytes: 2 * 1024 * 1024 });
}
`,
	})
	if !strings.Contains(rBytes.Error, "file read byte quota exceeded") {
		t.Fatalf("expected file read byte quota error, got err=%q res=%#v", rBytes.Error, rBytes.Result)
	}
	wantChunks := maxReadBytesPerExec / hardNetMaxBytes
	if got := int(chunkHits.Load()); got != wantChunks {
		t.Fatalf("expected exactly %d chunk downloads (64 MiB), got %d", wantChunks, got)
	}

	// Partial remaining budget: 31 x 2 MiB + 1 MiB leaves 1 MiB remaining; fetching a 2 MiB chunk with maxBytes=2 MiB must fail with read quota error.
	chunkHits.Store(0)
	rPartial := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
for (var i = 0; i < 31; i++) {
	net.fetch("` + srv.URL + `/chunk", { maxBytes: 2 * 1024 * 1024 });
}
net.fetch("` + srv.URL + `/chunk", { maxBytes: 1024 * 1024 });
net.fetch("` + srv.URL + `/chunk", { maxBytes: 2 * 1024 * 1024 });
`,
	})
	if !strings.Contains(rPartial.Error, "file read byte quota exceeded") {
		t.Fatalf("expected file read byte quota error on partial remaining budget, got err=%q res=%#v", rPartial.Error, rPartial.Result)
	}
}


func TestFSReadManyLineCountsFormattingAndUTF8Truncation(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"empty.txt":     "",
		"lf_nl.txt":     "alpha\nbeta\n",
		"lf_nonl.txt":   "alpha\nbeta",
		"crlf_nl.txt":   "alpha\r\nbeta\r\n",
		"crlf_nonl.txt": "alpha\r\nbeta",
		"bare_cr.txt":   "alpha\r",
		"only_nl.txt":   "\n",
		"only_crlf.txt": "\r\n",
		"utf8.txt":      "ab€c", // 6 bytes: 'a', 'b', 0xE2, 0x82, 0xAC, 'c'
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Unnumbered reads: exact line counts and raw text preservation.
	rPlain := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `JSON.stringify(fs.readMany([
			"empty.txt", "lf_nl.txt", "lf_nonl.txt", "crlf_nl.txt",
			"crlf_nonl.txt", "bare_cr.txt", "only_nl.txt", "only_crlf.txt"
		]))`,
	})
	if rPlain.Error != "" {
		t.Fatalf("unnumbered readMany error: %s", rPlain.Error)
	}
	var plain []readManyResult
	if err := json.Unmarshal([]byte(rPlain.Result.(string)), &plain); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	wantPlain := []struct {
		path    string
		lines   int
		endLine int
		text    string
	}{
		{"empty.txt", 0, 0, ""},
		{"lf_nl.txt", 2, 2, "alpha\nbeta\n"},
		{"lf_nonl.txt", 2, 2, "alpha\nbeta"},
		{"crlf_nl.txt", 2, 2, "alpha\r\nbeta\r\n"},
		{"crlf_nonl.txt", 2, 2, "alpha\r\nbeta"},
		{"bare_cr.txt", 1, 1, "alpha\r"},
		{"only_nl.txt", 1, 1, "\n"},
		{"only_crlf.txt", 1, 1, "\r\n"},
	}
	for i, w := range wantPlain {
		got := plain[i]
		if !got.Exists || got.Path != w.path || got.Lines != w.lines || got.EndLine != w.endLine || got.Text != w.text {
			t.Fatalf("plain[%d] (%s): got %+v, want lines=%d endLine=%d text=%q", i, w.path, got, w.lines, w.endLine, w.text)
		}
	}

	// Numbered reads: strip \r from \r\n, keep bare \r, exact line counts.
	rNum := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `JSON.stringify(fs.readMany([
			"empty.txt", "lf_nl.txt", "lf_nonl.txt", "crlf_nl.txt",
			"crlf_nonl.txt", "bare_cr.txt", "only_nl.txt", "only_crlf.txt"
		], { numbered: true }))`,
	})
	if rNum.Error != "" {
		t.Fatalf("numbered readMany error: %s", rNum.Error)
	}
	var numbered []readManyResult
	if err := json.Unmarshal([]byte(rNum.Result.(string)), &numbered); err != nil {
		t.Fatalf("unmarshal numbered: %v", err)
	}
	wantNum := []struct {
		path    string
		lines   int
		endLine int
		text    string
	}{
		{"empty.txt", 0, 0, ""},
		{"lf_nl.txt", 2, 2, "1:alpha\n2:beta"},
		{"lf_nonl.txt", 2, 2, "1:alpha\n2:beta"},
		{"crlf_nl.txt", 2, 2, "1:alpha\n2:beta"},
		{"crlf_nonl.txt", 2, 2, "1:alpha\n2:beta"},
		{"bare_cr.txt", 1, 1, "1:alpha\r"},
		{"only_nl.txt", 1, 1, "1:"},
		{"only_crlf.txt", 1, 1, "1:"},
	}
	for i, w := range wantNum {
		got := numbered[i]
		if !got.Exists || got.Path != w.path || got.Lines != w.lines || got.EndLine != w.endLine || got.Text != w.text {
			t.Fatalf("numbered[%d] (%s): got %+v, want lines=%d endLine=%d text=%q", i, w.path, got, w.lines, w.endLine, w.text)
		}
	}

	// UTF-8 multi-byte truncation boundaries on disk files.
	for _, tc := range []struct {
		cap  int
		want string
	}{
		{3, "ab"},  // splits inside 3-byte €
		{4, "ab"},  // splits inside 3-byte €
		{5, "ab€"}, // ends cleanly right after €
	} {
		rUTF8 := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      dir,
			Code:     fmt.Sprintf(`JSON.stringify(fs.readMany(["utf8.txt"], { maxBytesPerFile: %d })[0])`, tc.cap),
		})
		if rUTF8.Error != "" {
			t.Fatalf("utf8 cap=%d error: %s", tc.cap, rUTF8.Error)
		}
		var item readManyResult
		if err := json.Unmarshal([]byte(rUTF8.Result.(string)), &item); err != nil {
			t.Fatalf("unmarshal utf8 cap=%d: %v", tc.cap, err)
		}
		if !item.Truncated || item.Text != tc.want || !utf8.ValidString(item.Text) {
			t.Fatalf("utf8 cap=%d: got truncated=%v text=%q valid=%v, want text=%q", tc.cap, item.Truncated, item.Text, utf8.ValidString(item.Text), tc.want)
		}
	}

	// UTF-8 truncation boundary on staged edits.
	rStagedUTF8 := runCodeExec(ExecRequest{
		ReadOnly: false,
		DryRun:   true,
		Cwd:      dir,
		Code: `
fs.write("staged_utf8.txt", "xy€z");
JSON.stringify(fs.readMany(["staged_utf8.txt"], { maxBytesPerFile: 4 })[0]);
`,
	})
	if rStagedUTF8.Error != "" {
		t.Fatalf("staged utf8 error: %s", rStagedUTF8.Error)
	}
	var stagedItem readManyResult
	if err := json.Unmarshal([]byte(rStagedUTF8.Result.(string)), &stagedItem); err != nil {
		t.Fatalf("unmarshal staged utf8: %v", err)
	}
	if !stagedItem.Truncated || stagedItem.Text != "xy" || !utf8.ValidString(stagedItem.Text) {
		t.Fatalf("staged utf8: got %+v, want truncated=true text=%q", stagedItem, "xy")
	}

	// Direct check of formatCompactNumberedLines across digit boundaries.
	if got := formatCompactNumberedLines(nil, 1); got != "" {
		t.Fatalf("formatCompactNumberedLines(nil) = %q, want empty", got)
	}
	if got := formatCompactNumberedLines([]string{"nine", "ten", "eleven"}, 9); got != "9:nine\n10:ten\n11:eleven" {
		t.Fatalf("formatCompactNumberedLines digit boundary = %q", got)
	}
}

func TestReadFileWithCapBinaryQuotaAndSentinel(t *testing.T) {
	dir := t.TempDir()

	// 1. Early binary NUL rejection charges only the sniffed prefix, not the full file size.
	binPath := filepath.Join(dir, "large.bin")
	binPayload := bytes.Repeat([]byte{'A'}, 256*1024)
	binPayload[128] = 0
	if err := os.WriteFile(binPath, binPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	newSB := func(remainingBudget int64) *sandbox {
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		if remainingBudget < maxReadBytesPerExec {
			if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - remainingBudget); err != nil {
				t.Fatal(err)
			}
		}
		return sb
	}

	sbBin := newSB(maxReadBytesPerExec)
	_, size, truncated, isBinary, err := readFileWithCap(sbBin, binPath, maxScanFileBytes)
	if err != nil {
		t.Fatalf("binary readFileWithCap err: %v", err)
	}
	if !isBinary || truncated || size != int64(len(binPayload)) {
		t.Fatalf("binary readFileWithCap: isBinary=%v truncated=%v size=%d, want true/false/%d", isBinary, truncated, size, len(binPayload))
	}
	charged := maxReadBytesPerExec - sbBin.ledger.remainingReadBytes()
	if charged <= 0 || charged > int64(scanStreamSniffBytes) {
		t.Fatalf("expected early binary sniff to charge <= %d bytes, charged %d", scanStreamSniffBytes, charged)
	}

	// 2. Remaining read quota smaller than maxBytes returns errReadQuotaExceeded instead of silently truncating.
	txtPath := filepath.Join(dir, "text.txt")
	if err := os.WriteFile(txtPath, bytes.Repeat([]byte("hello world\n"), 400), 0o644); err != nil {
		t.Fatal(err)
	}
	sbQuota := newSB(1024)
	_, _, truncated, isBinary, err = readFileWithCap(sbQuota, txtPath, 4096)
	if !errors.Is(err, errReadQuotaExceeded) {
		t.Fatalf("expected errReadQuotaExceeded when remaining quota < maxBytes, got err=%v truncated=%v isBinary=%v", err, truncated, isBinary)
	}

	// 3. NUL byte at the overflow sentinel index maxBytes must not misclassify an oversized text file as binary.
	sentinelPath := filepath.Join(dir, "sentinel.txt")
	sentinelPayload := append(bytes.Repeat([]byte{'x'}, 100), 0, 'y', 'z')
	if err := os.WriteFile(sentinelPath, sentinelPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	sbSentinel := newSB(maxReadBytesPerExec)
	data, size, truncated, isBinary, err := readFileWithCap(sbSentinel, sentinelPath, 100)
	if err != nil {
		t.Fatalf("sentinel disk readFileWithCap err: %v", err)
	}
	if isBinary || !truncated || len(data) != 100 || size != int64(len(sentinelPayload)) {
		t.Fatalf("sentinel disk: isBinary=%v truncated=%v len=%d size=%d", isBinary, truncated, len(data), size)
	}

	// 3b. Exact remaining == maxBytes with oversized file must succeed and charge exact maxBytes (not +1 sentinel).
	sbExact := newSB(100)
	dataExact, sizeExact, truncExact, binExact, errExact := readFileWithCap(sbExact, sentinelPath, 100)
	if errExact != nil || binExact || !truncExact || len(dataExact) != 100 || sizeExact != int64(len(sentinelPayload)) {
		t.Fatalf("exact boundary readFileWithCap: err=%v bin=%v trunc=%v len=%d size=%d", errExact, binExact, truncExact, len(dataExact), sizeExact)
	}
	if rem := sbExact.ledger.remainingReadBytes(); rem != 0 {
		t.Fatalf("expected 0 remaining bytes after exact maxBytes charge, got %d", rem)
	}
	// 3c. maxBytes == 0 reads and charges 0 bytes.
	sbZero := newSB(100)
	dataZero, sizeZero, truncZero, binZero, errZero := readFileWithCap(sbZero, sentinelPath, 0)
	if errZero != nil || binZero || !truncZero || len(dataZero) != 0 || sizeZero != int64(len(sentinelPayload)) || sbZero.ledger.remainingReadBytes() != 100 {
		t.Fatalf("zero maxBytes readFileWithCap: err=%v bin=%v trunc=%v len=%d size=%d rem=%d", errZero, binZero, truncZero, len(dataZero), sizeZero, sbZero.ledger.remainingReadBytes())
	}

	// Same sentinel guarantee for staged files, plus NUL inside maxBytes detected as binary.
	stagedSentinelPath := filepath.Join(dir, "staged_sentinel.txt")
	sbSentinel.staged[stagedSentinelPath] = sentinelPayload
	data, size, truncated, isBinary, err = readFileWithCap(sbSentinel, stagedSentinelPath, 100)
	if err != nil {
		t.Fatalf("sentinel staged readFileWithCap err: %v", err)
	}
	if isBinary || !truncated || len(data) != 100 || size != int64(len(sentinelPayload)) {
		t.Fatalf("sentinel staged: isBinary=%v truncated=%v len=%d size=%d", isBinary, truncated, len(data), size)
	}

	stagedBinPath := filepath.Join(dir, "staged_bin.dat")
	sbSentinel.staged[stagedBinPath] = []byte("abc\x00def")
	_, size, truncated, isBinary, err = readFileWithCap(sbSentinel, stagedBinPath, 100)
	if err != nil || !isBinary || truncated || size != 7 {
		t.Fatalf("staged binary: err=%v isBinary=%v truncated=%v size=%d", err, isBinary, truncated, size)
	}
}

func BenchmarkFSReadMany(b *testing.B) {
	dir := b.TempDir()
	line := "const value = computeMetric(input, offset, threshold);\n" // 55 bytes
	content := strings.Repeat(line, 954)                                // ~52,470 bytes (~51.25 KB)
	paths := make([]string, 50)
	for i := range paths {
		name := fmt.Sprintf("file_%02d.js", i)
		paths[i] = name
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	pathsJSON, err := json.Marshal(paths)
	if err != nil {
		b.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		numbered bool
	}{
		{"Unnumbered_50x51KB", false},
		{"Numbered_50x51KB", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			code := fmt.Sprintf(`fs.readMany(%s, { numbered: %t }).length`, string(pathsJSON), tc.numbered)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res := runCodeExec(ExecRequest{
					ReadOnly: true,
					Cwd:      dir,
					Code:     code,
				})
				if res.Error != "" {
					b.Fatalf("fs.readMany error: %s", res.Error)
				}
			}
		})
	}
}

