package main

import (
	"bytes"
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

	// Persistent top-level let/const can be redeclared across turns without SyntaxError.
	l1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `let dupVar = 1; dupVar`,
	})
	if l1.Error != "" || l1.Result != int64(1) {
		t.Fatalf("l1 failed: err=%q res=%#v", l1.Error, l1.Result)
	}
	l2 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `let dupVar = dupVar + 1; dupVar`,
	})
	if l2.Error != "" || l2.Result != int64(2) {
		t.Fatalf("l2 expected rebindable let to succeed with 2, got err=%q res=%#v", l2.Error, l2.Result)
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
	tItem := tArr[0].(map[string]any)
	if tr, _ := tItem["truncated"].(bool); !tr {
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

	// Directory path fails via safepath.OpenRegularFileReadOnly and emits no isDir field.
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	rDir := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var res = fs.readMany(["subdir"]);
if ("isDir" in res[0]) throw new Error("unexpected isDir property");
JSON.stringify(res);
`,
	})
	if rDir.Error != "" {
		t.Fatalf("readMany dir error: %s", rDir.Error)
	}
	var dirGot []readManyResult
	if err := json.Unmarshal([]byte(rDir.Result.(string)), &dirGot); err != nil {
		t.Fatalf("unmarshal readMany dir: %v", err)
	}
	if len(dirGot) != 1 || dirGot[0].Exists || !strings.Contains(dirGot[0].Error, "is a directory") {
		t.Fatalf("expected directory error from safepath.OpenRegularFileReadOnly, got %+v", dirGot)
	}
	rDirFail := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.readMany(["subdir"], { optional: false })`,
	})
	if rDirFail.Error == "" || !strings.Contains(rDirFail.Error, "is a directory") {
		t.Fatalf("expected directory error with optional:false, got %q", rDirFail.Error)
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

func TestReadManyItemValidationAndGrepManyMaxAlias(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"a.go": "package a\n// HIT 1\n// HIT 2\n// HIT 3\n// HIT 4\n",
		"b.go": "package b\n// HIT 5\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// fs.readMany must reject non-plain objects and non-string primitives with TypeError naming sig and index.
	invalidItems := []struct {
		name      string
		code      string
		wantIndex string
	}{
		{name: "array", code: `fs.readMany([["a.go"]])`, wantIndex: "item 0"},
		{name: "regexp", code: `fs.readMany(["a.go", /a\.go/])`, wantIndex: "item 1"},
		{name: "number", code: `fs.readMany([123])`, wantIndex: "item 0"},
		{name: "boolean_true", code: `fs.readMany(["a.go", true])`, wantIndex: "item 1"},
		{name: "boolean_false", code: `fs.readMany([false])`, wantIndex: "item 0"},
	}
	for _, tc := range invalidItems {
		t.Run("readMany_reject_"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				ReadOnly: true,
				Cwd:      dir,
				Code:     tc.code,
			})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "fs.readMany(paths, opts?)") || !strings.Contains(res.Error, tc.wantIndex) {
				t.Fatalf("%s expected TypeError naming fs.readMany and %s, got: %q", tc.code, tc.wantIndex, res.Error)
			}
		})
	}

	// fs.readMany still skips null, undefined, and whitespace-only strings while reading valid strings and plain objects.
	rValid := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var res = fs.readMany([null, undefined, "   ", "a.go", { path: "b.go", startLine: 1, endLine: 2 }]);
JSON.stringify(res);
`,
	})
	if rValid.Error != "" {
		t.Fatalf("readMany valid items with skips failed: %s", rValid.Error)
	}
	var validGot []readManyResult
	if err := json.Unmarshal([]byte(rValid.Result.(string)), &validGot); err != nil {
		t.Fatalf("unmarshal readMany valid: %v", err)
	}
	if len(validGot) != 2 || validGot[0].Path != "a.go" || validGot[1].Path != "b.go" {
		t.Fatalf("unexpected valid readMany results: %+v", validGot)
	}

	// fs.grepMany honors per-item max alias, gives maxHits precedence over max, and keeps base maxCount for nullish max.
	rGrep := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var hits = fs.grepMany([
  { pattern: "HIT", name: "max_only", max: 2 },
  { pattern: "HIT", name: "maxHits_precedence", maxHits: 1, max: 4 },
  { pattern: "HIT", name: "max_null_fallback", max: null }
], "*.go", { max: 3 });
JSON.stringify({ totalHits: hits.totalHits, truncated: hits.truncated, items: hits });
`,
	})
	if rGrep.Error != "" {
		t.Fatalf("grepMany per-item max alias error: %s", rGrep.Error)
	}
	var gm struct {
		TotalHits int              `json:"totalHits"`
		Truncated bool             `json:"truncated"`
		Items     []grepManyResult `json:"items"`
	}
	if err := json.Unmarshal([]byte(rGrep.Result.(string)), &gm); err != nil {
		t.Fatalf("unmarshal grepMany max alias: %v", err)
	}
	if len(gm.Items) != 3 {
		t.Fatalf("expected 3 grepMany items, got %d", len(gm.Items))
	}
	wantCounts := []struct {
		name  string
		count int
		trunc bool
	}{
		{name: "max_only", count: 2, trunc: true},
		{name: "maxHits_precedence", count: 1, trunc: true},
		{name: "max_null_fallback", count: 3, trunc: true},
	}
	for i, want := range wantCounts {
		got := gm.Items[i]
		if got.Name != want.name || got.Count != want.count || got.Truncated != want.trunc {
			t.Fatalf("item %d (%s): got {name:%q count:%d truncated:%v}, want {name:%q count:%d truncated:%v}",
				i, want.name, got.Name, got.Count, got.Truncated, want.name, want.count, want.trunc)
		}
	}

	// Invalid non-nullish per-item max values must throw TypeError (strict optPosInt validation).
	for _, tc := range []struct {
		name string
		code string
	}{
		{name: "zero", code: `fs.grepMany([{ pattern: "HIT", max: 0 }], "*.go")`},
		{name: "negative", code: `fs.grepMany([{ pattern: "HIT", max: -2 }], "*.go")`},
		{name: "float", code: `fs.grepMany([{ pattern: "HIT", max: 1.5 }], "*.go")`},
		{name: "string", code: `fs.grepMany([{ pattern: "HIT", max: "2" }], "*.go")`},
	} {
		t.Run("grepMany_reject_max_"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "fs.grepMany") || !strings.Contains(res.Error, "max") {
				t.Fatalf("%s expected TypeError naming fs.grepMany and max, got: %q", tc.code, res.Error)
			}
		})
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
		"0.0.0.0", "0.0.0.1", "224.0.0.1", "255.255.255.255",
		"64:ff9b::169.254.169.254", "64:ff9b:1::10.0.0.1",
		"2002:a9fe:a9fe::1", "::ffff:0:127.0.0.1", "::127.0.0.1",
		"2001::1", "2001:db8::1", "fec0::1", "100::1",
		"2606:2800:220:1:248:1893:25c8:1946%eth0",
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
	_, _, size, truncated, isBinary, err := readFileWithCapInto(sbBin, binPath, nil, maxScanFileBytes)
	if err != nil {
		t.Fatalf("binary readFileWithCapInto err: %v", err)
	}
	if !isBinary || truncated || size != int64(len(binPayload)) {
		t.Fatalf("binary readFileWithCapInto: isBinary=%v truncated=%v size=%d, want true/false/%d", isBinary, truncated, size, len(binPayload))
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
	_, _, _, truncated, isBinary, err = readFileWithCapInto(sbQuota, txtPath, nil, 4096)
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
	data, _, size, truncated, isBinary, err := readFileWithCapInto(sbSentinel, sentinelPath, nil, 100)
	if err != nil {
		t.Fatalf("sentinel disk readFileWithCapInto err: %v", err)
	}
	if isBinary || !truncated || len(data) != 100 || size != int64(len(sentinelPayload)) {
		t.Fatalf("sentinel disk: isBinary=%v truncated=%v len=%d size=%d", isBinary, truncated, len(data), size)
	}

	// 3b. Exact remaining == maxBytes with oversized file must succeed and charge exact maxBytes (not +1 sentinel).
	sbExact := newSB(100)
	dataExact, _, sizeExact, truncExact, binExact, errExact := readFileWithCapInto(sbExact, sentinelPath, nil, 100)
	if errExact != nil || binExact || !truncExact || len(dataExact) != 100 || sizeExact != int64(len(sentinelPayload)) {
		t.Fatalf("exact boundary readFileWithCapInto: err=%v bin=%v trunc=%v len=%d size=%d", errExact, binExact, truncExact, len(dataExact), sizeExact)
	}
	if rem := sbExact.ledger.remainingReadBytes(); rem != 0 {
		t.Fatalf("expected 0 remaining bytes after exact maxBytes charge, got %d", rem)
	}
	// 3c. maxBytes == 0 reads and charges 0 bytes.
	sbZero := newSB(100)
	dataZero, _, sizeZero, truncZero, binZero, errZero := readFileWithCapInto(sbZero, sentinelPath, nil, 0)
	if errZero != nil || binZero || !truncZero || len(dataZero) != 0 || sizeZero != int64(len(sentinelPayload)) || sbZero.ledger.remainingReadBytes() != 100 {
		t.Fatalf("zero maxBytes readFileWithCapInto: err=%v bin=%v trunc=%v len=%d size=%d rem=%d", errZero, binZero, truncZero, len(dataZero), sizeZero, sbZero.ledger.remainingReadBytes())
	}

	// Same sentinel guarantee for staged files, plus NUL inside maxBytes detected as binary.
	stagedSentinelPath := filepath.Join(dir, "staged_sentinel.txt")
	sbSentinel.staged[stagedSentinelPath] = sentinelPayload
	data, _, size, truncated, isBinary, err = readFileWithCapInto(sbSentinel, stagedSentinelPath, nil, 100)
	if err != nil {
		t.Fatalf("sentinel staged readFileWithCapInto err: %v", err)
	}
	if isBinary || !truncated || len(data) != 100 || size != int64(len(sentinelPayload)) {
		t.Fatalf("sentinel staged: isBinary=%v truncated=%v len=%d size=%d", isBinary, truncated, len(data), size)
	}

	stagedBinPath := filepath.Join(dir, "staged_bin.dat")
	sbSentinel.staged[stagedBinPath] = []byte("abc\x00def")
	_, _, size, truncated, isBinary, err = readFileWithCapInto(sbSentinel, stagedBinPath, nil, 100)
	if err != nil || !isBinary || truncated || size != 7 {
		t.Fatalf("staged binary: err=%v isBinary=%v truncated=%v size=%d", err, isBinary, truncated, size)
	}

	// 4. Directory path is rejected by safepath.OpenRegularFileReadOnly.
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, _, err = readFileWithCapInto(newSB(maxReadBytesPerExec), subDir, nil, maxScanFileBytes)
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected directory error from readFileWithCapInto, got %v", err)
	}
}

func TestReadFileWithCapIntoScratchReuse(t *testing.T) {
	dir := t.TempDir()
	diskA := filepath.Join(dir, "a.txt")
	diskB := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(diskA, []byte("alpha line 1\nalpha line 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diskB, []byte("bravo line 1\nbravo line 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	scratch := make([]byte, 0, 1024)
	scratchPtr := &scratch[:1][0]

	// Disk read reuses caller's scratch backing array.
	data, nextScratch, size, truncated, isBinary, err := readFileWithCapInto(sb, diskA, scratch, maxScanFileBytes)
	if err != nil || truncated || isBinary || size != 26 || string(data) != "alpha line 1\nalpha line 2\n" {
		t.Fatalf("diskA readFileWithCapInto: err=%v trunc=%v bin=%v size=%d data=%q", err, truncated, isBinary, size, string(data))
	}
	if cap(nextScratch) < 1024 || &nextScratch[:1][0] != scratchPtr {
		t.Fatalf("expected diskA readFileWithCapInto to reuse scratch backing array")
	}

	// Staged hit must return incoming dst unchanged and never expose sb.staged as nextScratch.
	stagedPath := filepath.Join(dir, "staged.txt")
	stagedOrig := []byte("staged immutable payload\n")
	sb.staged[stagedPath] = append([]byte(nil), stagedOrig...)
	stagedData, stagedNextScratch, stagedSize, stagedTrunc, stagedBin, stagedErr := readFileWithCapInto(sb, stagedPath, nextScratch, maxScanFileBytes)
	if stagedErr != nil || stagedTrunc || stagedBin || stagedSize != int64(len(stagedOrig)) || string(stagedData) != string(stagedOrig) {
		t.Fatalf("staged readFileWithCapInto: err=%v trunc=%v bin=%v size=%d data=%q", stagedErr, stagedTrunc, stagedBin, stagedSize, string(stagedData))
	}
	if cap(stagedNextScratch) < 1024 || &stagedNextScratch[:1][0] != scratchPtr {
		t.Fatalf("expected staged hit to return incoming dst unchanged")
	}
	if &stagedNextScratch[:1][0] == &sb.staged[stagedPath][0] {
		t.Fatalf("staged slice must never be returned as nextScratch")
	}

	// Reusing stagedNextScratch for another disk read must not mutate sb.staged.
	dataB, nextScratchB, sizeB, truncB, binB, errB := readFileWithCapInto(sb, diskB, stagedNextScratch, maxScanFileBytes)
	if errB != nil || truncB || binB || sizeB != 26 || string(dataB) != "bravo line 1\nbravo line 2\n" {
		t.Fatalf("diskB readFileWithCapInto: err=%v trunc=%v bin=%v size=%d data=%q", errB, truncB, binB, sizeB, string(dataB))
	}
	if &nextScratchB[:1][0] != scratchPtr {
		t.Fatalf("expected diskB readFileWithCapInto to reuse scratch backing array")
	}
	if !bytes.Equal(sb.staged[stagedPath], stagedOrig) {
		t.Fatalf("sb.staged mutated: got %q, want %q", string(sb.staged[stagedPath]), string(stagedOrig))
	}
}

func TestFSReadManyPooledScratchMixedAndQuota(t *testing.T) {
	dir := t.TempDir()

	// Create 12+ heterogeneous files to force parallel worker execution (n > 4)
	// and verify scratch reuse across disk, staged, binary, truncated, and line-range items.
	for i := range 8 {
		name := fmt.Sprintf("disk_%02d.txt", i)
		body := fmt.Sprintf("file-%02d-line-1\nfile-%02d-line-2\nfile-%02d-line-3\n", i, i, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "binary.dat"), []byte("hdr\x00payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Multi-byte UTF-8 file to verify truncation boundary under parallel scratch reuse.
	if err := os.WriteFile(filepath.Join(dir, "trunc.txt"), []byte("1234567890éextra"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "staged_a.txt"), []byte("on-disk-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "staged_b.txt"), []byte("on-disk-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run through code_exec with staged writes mixed among parallel disk, binary, truncated,
	// line-range, and missing optional reads.
	r := runCodeExec(ExecRequest{
		Cwd:    dir,
		DryRun: true,
		Code: `
fs.write("staged_a.txt", "STAGED-A-1\nSTAGED-A-2");
fs.write("staged_b.txt", "STAGED-B-1\nSTAGED-B-2\nSTAGED-B-3");
var batch = fs.readMany([
	"disk_00.txt",
	"staged_a.txt",
	"disk_01.txt",
	"binary.dat",
	"disk_02.txt",
	"trunc.txt",
	"disk_03.txt",
	"staged_b.txt",
	{ path: "disk_04.txt", startLine: 2, endLine: 3, numbered: true },
	"disk_05.txt",
	"missing_optional.txt",
	{ path: "disk_06.txt", numbered: true },
	"disk_07.txt"
], { maxBytesPerFile: 11 });
JSON.stringify({
	batch: batch,
	stagedAAfter: fs.read("staged_a.txt"),
	stagedBAfter: fs.read("staged_b.txt")
});
`,
	})
	if r.Error != "" {
		t.Fatalf("mixed fs.readMany error: %s", r.Error)
	}
	var payload struct {
		Batch        []readManyResult `json:"batch"`
		StagedAAfter string           `json:"stagedAAfter"`
		StagedBAfter string           `json:"stagedBAfter"`
	}
	if err := json.Unmarshal([]byte(r.Result.(string)), &payload); err != nil {
		t.Fatalf("unmarshal mixed result: %v", err)
	}
	if len(payload.Batch) != 13 {
		t.Fatalf("got %d results, want 13", len(payload.Batch))
	}
	// Disk files truncated to 11 bytes.
	if payload.Batch[0].Text != "file-00-lin" || !payload.Batch[0].Truncated {
		t.Fatalf("disk_00: got %+v", payload.Batch[0])
	}
	// Staged files truncated to 11 bytes, and underlying staged buffers remain completely intact.
	if payload.Batch[1].Text != "STAGED-A-1\n" || !payload.Batch[1].Truncated {
		t.Fatalf("staged_a: got %+v", payload.Batch[1])
	}
	if payload.Batch[7].Text != "STAGED-B-1\n" || !payload.Batch[7].Truncated {
		t.Fatalf("staged_b: got %+v", payload.Batch[7])
	}
	if payload.StagedAAfter != "STAGED-A-1\nSTAGED-A-2" {
		t.Fatalf("staged_a mutated after readMany: got %q", payload.StagedAAfter)
	}
	if payload.StagedBAfter != "STAGED-B-1\nSTAGED-B-2\nSTAGED-B-3" {
		t.Fatalf("staged_b mutated after readMany: got %q", payload.StagedBAfter)
	}
	// Binary file detected.
	if !payload.Batch[3].Exists || payload.Batch[3].Error != "binary file" {
		t.Fatalf("binary.dat: got %+v", payload.Batch[3])
	}
	// UTF-8 boundary trimmed cleanly ("1234567890" = 10 bytes, 'é' is 2 bytes so 11-byte cap trims to 10).
	if payload.Batch[5].Text != "1234567890" || !payload.Batch[5].Truncated {
		t.Fatalf("trunc.txt UTF-8 boundary: got %+v", payload.Batch[5])
	}
	// Line-range request enforces maxBytesPerFile truncation and populates size/endLine metadata.
	if payload.Batch[8].Text != "2:file-04-lin" || !payload.Batch[8].Truncated || payload.Batch[8].StartLine != 2 || payload.Batch[8].EndLine != 2 || payload.Batch[8].Lines != 1 || payload.Batch[8].Size == 0 {
		t.Fatalf("disk_04 line range: got %+v", payload.Batch[8])
	}
	// Missing optional file recorded without aborting batch.
	if payload.Batch[10].Exists || payload.Batch[10].Error == "" {
		t.Fatalf("missing_optional: got %+v", payload.Batch[10])
	}
	// Per-item numbered override works.
	if payload.Batch[11].Text != "1:file-06-lin" || !payload.Batch[11].Truncated {
		t.Fatalf("disk_06 numbered: got %+v", payload.Batch[11])
	}

	// Quota-exceeded fatal error in parallel fs.readMany aborts and propagates errReadQuotaExceeded.
	sbQuota := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	// Leave only 64 bytes of read quota so reading 8 disk files (~45 bytes each) exceeds quota.
	if err := sbQuota.ledger.recordReadBytes(maxReadBytesPerExec - 64); err != nil {
		t.Fatal(err)
	}
	vm := goja.New()
	fsObj := vm.NewObject()
	_ = fsObj.Set("readMany", func(call goja.FunctionCall) goja.Value {
		return fsReadMany(vm, sbQuota, call)
	})
	_ = vm.Set("fs", fsObj)
	_, quotaErr := vm.RunString(`fs.readMany(["disk_00.txt","disk_01.txt","disk_02.txt","disk_03.txt","disk_04.txt","disk_05.txt"])`)
	if quotaErr == nil || !strings.Contains(quotaErr.Error(), errReadQuotaExceeded.Error()) {
		t.Fatalf("expected errReadQuotaExceeded from parallel fs.readMany, got %v", quotaErr)
	}
}

func TestFSReadManyUnnumberedImmutabilityAndNonAliasing(t *testing.T) {
	dir := t.TempDir()

	diskFiles := make([]string, 8)
	diskContents := make([]string, 8)
	for i := range diskFiles {
		name := fmt.Sprintf("imm_%02d.txt", i)
		diskFiles[i] = name
		diskContents[i] = fmt.Sprintf("disk-file-%02d-line-1\ndisk-file-%02d-line-2\n", i, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(diskContents[i]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Multi-byte UTF-8 file to verify truncated unnumbered read does not alias scratch or split runes.
	truncName := "imm_trunc.txt"
	if err := os.WriteFile(filepath.Join(dir, truncName), []byte("0123456789€tail"), 0o644); err != nil {
		t.Fatal(err)
	}
	binName := "imm_bin.dat"
	if err := os.WriteFile(filepath.Join(dir, binName), []byte("abc\x00def"), 0o644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	// Verify readFileWithCap ownership contract directly:
	// - disk with dst==nil -> owned == true (fresh allocation)
	// - disk with dst!=nil -> owned == false (reused scratch)
	// - staged with dst==nil -> owned == false (never aliases sb.staged via unsafe.String)
	stagedPath := filepath.Join(dir, "imm_staged.txt")
	stagedBuf := []byte("staged-initial-content\n")
	sb.staged[stagedPath] = stagedBuf

	diskAbs0 := filepath.Join(dir, diskFiles[0])
	dataOwned, _, owned, _, _, _, err := readFileWithCap(sb, diskAbs0, nil, maxScanFileBytes)
	if err != nil || !owned || string(dataOwned) != diskContents[0] {
		t.Fatalf("readFileWithCap(nil) disk: err=%v owned=%v data=%q", err, owned, string(dataOwned))
	}
	scratch := make([]byte, 0, 256)
	dataPooled, nextScratch, pooledOwned, _, _, _, err := readFileWithCap(sb, diskAbs0, scratch, maxScanFileBytes)
	if err != nil || pooledOwned || string(dataPooled) != diskContents[0] {
		t.Fatalf("readFileWithCap(scratch) disk: err=%v owned=%v data=%q", err, pooledOwned, string(dataPooled))
	}
	if &dataOwned[0] == &nextScratch[0] {
		t.Fatalf("owned disk buffer must not alias worker scratch")
	}
	dataStaged, _, stagedOwned, _, _, _, err := readFileWithCap(sb, stagedPath, nil, maxScanFileBytes)
	if err != nil || stagedOwned || string(dataStaged) != "staged-initial-content\n" {
		t.Fatalf("readFileWithCap(nil) staged: err=%v owned=%v data=%q", err, stagedOwned, string(dataStaged))
	}

	// Run parallel unnumbered fs.readMany mixing disk, truncated UTF-8, binary, numbered, and staged entries.
	vm := goja.New()
	fsObj := vm.NewObject()
	_ = fsObj.Set("readMany", func(call goja.FunctionCall) goja.Value {
		return fsReadMany(vm, sb, call)
	})
	_ = vm.Set("fs", fsObj)

	_, err = vm.RunString(`
		var res = fs.readMany([
			"imm_00.txt",
			"imm_01.txt",
			"imm_staged.txt",
			"imm_02.txt",
			"imm_trunc.txt",
			"imm_bin.dat",
			{ path: "imm_03.txt", numbered: true },
			"imm_04.txt",
			"imm_05.txt",
			"imm_06.txt",
			"imm_07.txt"
		], { maxBytesPerFile: 12 });
		res;
	`)
	if err != nil {
		t.Fatalf("fs.readMany error: %v", err)
	}

	// Mutate sb.staged[stagedPath] in place after fs.readMany returns.
	// Because staged entries must use string(data) copy, the returned JS string must stay immutable.
	for i := range stagedBuf {
		stagedBuf[i] = 'X'
	}

	jsonVal, err := vm.RunString(`JSON.stringify(res)`)
	if err != nil {
		t.Fatalf("JSON.stringify error: %v", err)
	}
	var got []readManyResult
	if err := json.Unmarshal([]byte(jsonVal.String()), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 11 {
		t.Fatalf("len(got) = %d, want 11", len(got))
	}
	// Disk entries keep their own distinct 12-byte prefixes (not overwritten by other workers' reads).
	for _, tc := range []struct {
		idx  int
		want string
	}{
		{0, "disk-file-00"},
		{1, "disk-file-01"},
		{3, "disk-file-02"},
		{7, "disk-file-04"},
		{8, "disk-file-05"},
		{9, "disk-file-06"},
		{10, "disk-file-07"},
	} {
		if got[tc.idx].Text != tc.want || !got[tc.idx].Truncated {
			t.Fatalf("got[%d] = %+v, want Text=%q Truncated=true", tc.idx, got[tc.idx], tc.want)
		}
	}
	// Staged entry must still contain the original prefix despite in-place mutation of stagedBuf.
	if got[2].Text != "staged-initi" || !got[2].Truncated {
		t.Fatalf("staged entry mutated or wrong: got %+v", got[2])
	}
	// Truncated UTF-8 entry: "0123456789" (10 bytes) + '€' (3 bytes) -> 12-byte cap trims cleanly to "0123456789".
	if got[4].Text != "0123456789" || !got[4].Truncated {
		t.Fatalf("trunc entry: got %+v, want Text=%q Truncated=true", got[4], "0123456789")
	}
	// Binary entry detected cleanly.
	if !got[5].Exists || got[5].Error != "binary file" {
		t.Fatalf("binary entry: got %+v", got[5])
	}
	// Mixed numbered entry unaffected.
	if got[6].Text != "1:disk-file-03" || !got[6].Truncated {
		t.Fatalf("numbered entry: got %+v", got[6])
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

func TestFormatCompactNumberedFormatters(t *testing.T) {
	refFormatBytes := func(data []byte, startLine int) (string, int) {
		if len(data) == 0 {
			return "", 0
		}
		var b strings.Builder
		lineNo := startLine
		rem := data
		for len(rem) > 0 {
			if lineNo > startLine {
				b.WriteByte('\n')
			}
			idx := bytes.IndexByte(rem, '\n')
			var line []byte
			if idx >= 0 {
				line = rem[:idx]
				rem = rem[idx+1:]
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
			} else {
				line = rem
				rem = nil
			}
			b.WriteString(fmt.Sprintf("%d:", lineNo))
			b.Write(line)
			lineNo++
		}
		return b.String(), lineNo - startLine
	}

	refFormatLines := func(lines []string, startLine int) string {
		if len(lines) == 0 {
			return ""
		}
		var b strings.Builder
		for i, ln := range lines {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(fmt.Sprintf("%d:%s", startLine+i, ln))
		}
		return b.String()
	}

	t.Run("empty_inputs", func(t *testing.T) {
		if got, n := formatCompactNumberedBytes(nil, 1); got != "" || n != 0 {
			t.Fatalf("nil bytes: got (%q, %d), want (\"\", 0)", got, n)
		}
		if got, n := formatCompactNumberedBytes([]byte{}, 1); got != "" || n != 0 {
			t.Fatalf("empty bytes: got (%q, %d), want (\"\", 0)", got, n)
		}
		if got := formatCompactNumberedLines(nil, 1); got != "" {
			t.Fatalf("nil lines: got %q, want \"\"", got)
		}
		if got := formatCompactNumberedLines([]string{}, 1); got != "" {
			t.Fatalf("empty lines: got %q, want \"\"", got)
		}
	})

	t.Run("digit_carries", func(t *testing.T) {
		for _, start := range []int{1, 8, 9, 98, 99, 998, 999, 9998, 9999} {
			lines := []string{"a", "b", "c", "d", "e"}
			data := []byte(strings.Join(lines, "\n") + "\n")

			wantText, wantCount := refFormatBytes(data, start)
			gotText, gotCount := formatCompactNumberedBytes(data, start)
			if gotText != wantText || gotCount != wantCount {
				t.Fatalf("bytes start=%d: got (%q, %d), want (%q, %d)", start, gotText, gotCount, wantText, wantCount)
			}

			wantLines := refFormatLines(lines, start)
			gotLines := formatCompactNumberedLines(lines, start)
			if gotLines != wantLines {
				t.Fatalf("lines start=%d: got %q, want %q", start, gotLines, wantLines)
			}
		}

		// Continuous sweep across 1..1005 covering 9->10, 99->100, 999->1000.
		const nLines = 1005
		lines := make([]string, nLines)
		for i := range lines {
			lines[i] = "x"
		}
		data := []byte(strings.Join(lines, "\n") + "\n")
		wantText, wantCount := refFormatBytes(data, 1)
		gotText, gotCount := formatCompactNumberedBytes(data, 1)
		if gotText != wantText || gotCount != wantCount {
			t.Fatalf("bytes sweep 1..%d mismatch (count=%d want=%d)", nLines, gotCount, wantCount)
		}
		wantLines := refFormatLines(lines, 1)
		gotLines := formatCompactNumberedLines(lines, 1)
		if gotLines != wantLines {
			t.Fatalf("lines sweep 1..%d mismatch", nLines)
		}
	})

	t.Run("crlf_bare_cr_and_trailing_newlines", func(t *testing.T) {
		cases := []struct {
			name      string
			input     string
			wantText  string
			wantCount int
		}{
			{"lf_trailing", "alpha\nbeta\n", "1:alpha\n2:beta", 2},
			{"lf_no_trailing", "alpha\nbeta", "1:alpha\n2:beta", 2},
			{"crlf_trailing", "alpha\r\nbeta\r\n", "1:alpha\n2:beta", 2},
			{"crlf_no_trailing", "alpha\r\nbeta", "1:alpha\n2:beta", 2},
			{"bare_cr_eof", "alpha\r", "1:alpha\r", 1},
			{"bare_cr_midline", "a\rb\nc\rd\r\n", "1:a\rb\n2:c\rd", 2},
			{"bare_cr_then_eof_cr", "a\r\nb\r", "1:a\n2:b\r", 2},
			{"only_lf", "\n", "1:", 1},
			{"only_crlf", "\r\n", "1:", 1},
			{"multi_blank_lf", "\n\n\n", "1:\n2:\n3:", 3},
			{"multi_blank_crlf", "\r\n\r\n", "1:\n2:", 2},
		}
		for _, tc := range cases {
			gotText, gotCount := formatCompactNumberedBytes([]byte(tc.input), 1)
			if gotText != tc.wantText || gotCount != tc.wantCount {
				t.Fatalf("%s: got (%q, %d), want (%q, %d)", tc.name, gotText, gotCount, tc.wantText, tc.wantCount)
			}
		}
	})

	t.Run("short_lines_slice_growth", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data []byte
		}{
			{"one_byte_lines", bytes.Repeat([]byte("a\n"), 500)},
			{"empty_lines", bytes.Repeat([]byte("\n"), 250)},
		} {
			wantText, wantCount := refFormatBytes(tc.data, 1)
			gotText, gotCount := formatCompactNumberedBytes(tc.data, 1)
			if gotText != wantText || gotCount != wantCount {
				t.Fatalf("%s: got count=%d len=%d, want count=%d len=%d", tc.name, gotCount, len(gotText), wantCount, len(wantText))
			}
		}
	})

	t.Run("non_positive_start_line", func(t *testing.T) {
		for _, tc := range []struct {
			start int
			count int
		}{
			{0, 1},
			{0, 12},
			{-1, 1},
			{-1, 5},
			{-3, 15},
			{-12, 25},
		} {
			lines := make([]string, tc.count)
			for i := range lines {
				lines[i] = fmt.Sprintf("line%d", i)
			}
			data := []byte(strings.Join(lines, "\n") + "\n")

			wantText, wantCount := refFormatBytes(data, tc.start)
			gotText, gotCount := formatCompactNumberedBytes(data, tc.start)
			if gotText != wantText || gotCount != wantCount {
				t.Fatalf("bytes start=%d count=%d: got (%q, %d), want (%q, %d)", tc.start, tc.count, gotText, gotCount, wantText, wantCount)
			}

			wantLines := refFormatLines(lines, tc.start)
			gotLines := formatCompactNumberedLines(lines, tc.start)
			if gotLines != wantLines {
				t.Fatalf("lines start=%d count=%d: got %q, want %q", tc.start, tc.count, gotLines, wantLines)
			}
		}
	})
}

func TestReadManyLineRangeCapsBinaryAndEOF(t *testing.T) {
	dir := t.TempDir()

	longLine := strings.Repeat("x", 5000)
	multiLine := "alpha\nbeta\ngamma\ndelta\n"
	utf8Line := "line1\nab€c\nline3\n"
	onlyEuro := "€\nnext\n"
	shortFile := "one\ntwo\nthree\n"

	// Late-range file: > 12 KiB before line 201 so maxBytesPerFile=100 must NOT cap before seeking to startLine.
	var lateBuf strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&lateBuf, "prefix-line-%03d-%s\n", i, strings.Repeat("p", 50))
	}
	lateBuf.WriteString("target-line-201\ntarget-line-202\n")
	lateContent := lateBuf.String()

	// Binary file with NUL in sniff prefix (first 8 KiB) + many lines after.
	binSniff := "header\x00" + strings.Repeat("clean-line\n", 250)

	// Binary file with clean > 10 KiB prefix and NUL byte on line 201.
	var binLateBuf strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&binLateBuf, "clean-line-%03d-%s\n", i, strings.Repeat("a", 50))
	}
	binLateBuf.WriteString("late\x00binary\n")
	binLate := binLateBuf.String()

	diskFiles := map[string]string{
		"long.txt":      longLine,
		"multi.txt":     multiLine,
		"utf8.txt":      utf8Line,
		"only_euro.txt": onlyEuro,
		"short.txt":     shortFile,
		"late.txt":      lateContent,
		"bin_sniff.dat": binSniff,
		"bin_late.dat":  binLate,
	}
	for name, content := range diskFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}

	assertCases := func(t *testing.T, label string, staged bool) {
		t.Helper()
		prefix := ""
		if staged {
			prefix = `
fs.write("long.txt", vars.longLine);
fs.write("multi.txt", vars.multiLine);
fs.write("utf8.txt", vars.utf8Line);
fs.write("only_euro.txt", vars.onlyEuro);
fs.write("short.txt", vars.shortFile);
fs.write("late.txt", vars.lateContent);
fs.write("bin_sniff.dat", vars.binSniff);
fs.write("bin_late.dat", vars.binLate);
`
		}
		reqVars := map[string]any{
			"longLine":    longLine,
			"multiLine":   multiLine,
			"utf8Line":    utf8Line,
			"onlyEuro":    onlyEuro,
			"shortFile":   shortFile,
			"lateContent": lateContent,
			"binSniff":    binSniff,
			"binLate":     binLate,
		}

		// 1. Long single line capped by maxBytesPerFile (plain and numbered).
		resLong := runCodeExec(ExecRequest{
			ReadOnly: !staged,
			DryRun:   staged,
			Cwd:      dir,
			Vars:     reqVars,
			Code: prefix + `JSON.stringify(fs.readMany([
				{ path: "long.txt", startLine: 1, endLine: 1 },
				{ path: "long.txt", startLine: 1, endLine: 1, numbered: true }
			], { maxBytesPerFile: 100 }))`,
		})
		if resLong.Error != "" {
			t.Fatalf("%s long line error: %s", label, resLong.Error)
		}
		var gotLong []readManyResult
		if err := json.Unmarshal([]byte(resLong.Result.(string)), &gotLong); err != nil {
			t.Fatalf("%s unmarshal long: %v", label, err)
		}
		if len(gotLong) != 2 {
			t.Fatalf("%s long len=%d, want 2", label, len(gotLong))
		}
		if !gotLong[0].Exists || !gotLong[0].Truncated || gotLong[0].Size != int64(len(longLine)) || len(gotLong[0].Text) != 100 || gotLong[0].Lines != 1 || gotLong[0].StartLine != 1 || gotLong[0].EndLine != 1 {
			t.Fatalf("%s long plain: got %+v", label, gotLong[0])
		}
		if !gotLong[1].Exists || !gotLong[1].Truncated || gotLong[1].Size != int64(len(longLine)) || gotLong[1].Text != "1:"+strings.Repeat("x", 100) || gotLong[1].Lines != 1 || gotLong[1].EndLine != 1 {
			t.Fatalf("%s long numbered: got %+v", label, gotLong[1])
		}

		// 2. Multi-line cap mid-line, exact boundary, and newline boundary (plain + numbered).
		resMulti := runCodeExec(ExecRequest{
			ReadOnly: !staged,
			DryRun:   staged,
			Cwd:      dir,
			Vars:     reqVars,
			Code: prefix + `JSON.stringify({
				midPlain: fs.readMany([{ path: "multi.txt", startLine: 1, endLine: 4 }], { maxBytesPerFile: 8 })[0],
				midNum:   fs.readMany([{ path: "multi.txt", startLine: 1, endLine: 4, numbered: true }], { maxBytesPerFile: 8 })[0],
				nlNum:    fs.readMany([{ path: "multi.txt", startLine: 1, endLine: 4, numbered: true }], { maxBytesPerFile: 6 })[0],
				exact:    fs.readMany([{ path: "multi.txt", startLine: 1, endLine: 2 }], { maxBytesPerFile: 10 })[0],
				exactCut: fs.readMany([{ path: "multi.txt", startLine: 1, endLine: 3 }], { maxBytesPerFile: 10 })[0]
			})`,
		})
		if resMulti.Error != "" {
			t.Fatalf("%s multi error: %s", label, resMulti.Error)
		}
		var gotMulti map[string]readManyResult
		if err := json.Unmarshal([]byte(resMulti.Result.(string)), &gotMulti); err != nil {
			t.Fatalf("%s unmarshal multi: %v", label, err)
		}
		if !gotMulti["midPlain"].Truncated || gotMulti["midPlain"].Text != "alpha\nbe" || gotMulti["midPlain"].Lines != 2 || gotMulti["midPlain"].EndLine != 2 || gotMulti["midPlain"].Size != int64(len(multiLine)) {
			t.Fatalf("%s midPlain: got %+v", label, gotMulti["midPlain"])
		}
		if !gotMulti["midNum"].Truncated || gotMulti["midNum"].Text != "1:alpha\n2:be" || gotMulti["midNum"].Lines != 2 || gotMulti["midNum"].EndLine != 2 {
			t.Fatalf("%s midNum: got %+v", label, gotMulti["midNum"])
		}
		// maxBytesPerFile=6 on "alpha\nbeta\n..." cuts right after "\n" -> "alpha\n", so line 2 has 0 bytes and should not emit phantom "2:".
		if !gotMulti["nlNum"].Truncated || gotMulti["nlNum"].Text != "1:alpha" || gotMulti["nlNum"].Lines != 1 || gotMulti["nlNum"].EndLine != 1 {
			t.Fatalf("%s nlNum: got %+v", label, gotMulti["nlNum"])
		}
		// "alpha\nbeta" is 10 bytes: exact fit for lines 1..2, truncated when lines 1..3 requested.
		if gotMulti["exact"].Truncated || gotMulti["exact"].Text != "alpha\nbeta" || gotMulti["exact"].Lines != 2 || gotMulti["exact"].EndLine != 2 {
			t.Fatalf("%s exact: got %+v", label, gotMulti["exact"])
		}
		if !gotMulti["exactCut"].Truncated || gotMulti["exactCut"].Text != "alpha\nbeta" || gotMulti["exactCut"].Lines != 2 || gotMulti["exactCut"].EndLine != 2 {
			t.Fatalf("%s exactCut: got %+v", label, gotMulti["exactCut"])
		}

		// 3. Multi-byte UTF-8 truncation boundaries (including cut down to 0 bytes).
		for _, tc := range []struct {
			file      string
			startLine int
			endLine   int
			cap       int
			wantText  string
			wantLines int
			wantEnd   int
		}{
			{"utf8.txt", 2, 2, 3, "ab", 1, 2},
			{"utf8.txt", 2, 2, 4, "ab", 1, 2},
			{"utf8.txt", 2, 2, 5, "ab€", 1, 2},
			{"only_euro.txt", 1, 2, 2, "", 0, 0},
		} {
			resUTF8 := runCodeExec(ExecRequest{
				ReadOnly: !staged,
				DryRun:   staged,
				Cwd:      dir,
				Vars:     reqVars,
				Code:     prefix + fmt.Sprintf(`JSON.stringify(fs.readMany([{ path: %q, startLine: %d, endLine: %d }], { maxBytesPerFile: %d })[0])`, tc.file, tc.startLine, tc.endLine, tc.cap),
			})
			if resUTF8.Error != "" {
				t.Fatalf("%s utf8 %s cap=%d error: %s", label, tc.file, tc.cap, resUTF8.Error)
			}
			var item readManyResult
			if err := json.Unmarshal([]byte(resUTF8.Result.(string)), &item); err != nil {
				t.Fatalf("%s unmarshal utf8: %v", label, err)
			}
			if !item.Truncated || item.Text != tc.wantText || item.Lines != tc.wantLines || item.EndLine != tc.wantEnd || !utf8.ValidString(item.Text) {
				t.Fatalf("%s utf8 %s cap=%d: got %+v, want text=%q lines=%d endLine=%d", label, tc.file, tc.cap, item, tc.wantText, tc.wantLines, tc.wantEnd)
			}
		}

		// 4. Late line range in a large file is NOT capped before seeking to startLine.
		resLate := runCodeExec(ExecRequest{
			ReadOnly: !staged,
			DryRun:   staged,
			Cwd:      dir,
			Vars:     reqVars,
			Code:     prefix + `JSON.stringify(fs.readMany([{ path: "late.txt", startLine: 201, endLine: 202 }], { maxBytesPerFile: 100 })[0])`,
		})
		if resLate.Error != "" {
			t.Fatalf("%s late range error: %s", label, resLate.Error)
		}
		var gotLate readManyResult
		if err := json.Unmarshal([]byte(resLate.Result.(string)), &gotLate); err != nil {
			t.Fatalf("%s unmarshal late: %v", label, err)
		}
		if !gotLate.Exists || gotLate.Truncated || gotLate.Size != int64(len(lateContent)) || gotLate.StartLine != 201 || gotLate.EndLine != 202 || gotLate.Lines != 2 || gotLate.Text != "target-line-201\ntarget-line-202" {
			t.Fatalf("%s late range: got %+v", label, gotLate)
		}

		// 5. Binary NUL detection: both in sniff prefix (even for late lines) and inside collected range past 8 KiB.
		resBin := runCodeExec(ExecRequest{
			ReadOnly: !staged,
			DryRun:   staged,
			Cwd:      dir,
			Vars:     reqVars,
			Code: prefix + `JSON.stringify(fs.readMany([
				{ path: "bin_sniff.dat", startLine: 1, endLine: 5 },
				{ path: "bin_sniff.dat", startLine: 200, endLine: 210 },
				{ path: "bin_late.dat", startLine: 201, endLine: 202 }
			], { maxBytesPerFile: 1024 }))`,
		})
		if resBin.Error != "" {
			t.Fatalf("%s binary error: %s", label, resBin.Error)
		}
		var gotBin []readManyResult
		if err := json.Unmarshal([]byte(resBin.Result.(string)), &gotBin); err != nil {
			t.Fatalf("%s unmarshal binary: %v", label, err)
		}
		wantBinSizes := []int64{int64(len(binSniff)), int64(len(binSniff)), int64(len(binLate))}
		for i, item := range gotBin {
			if !item.Exists || item.Error != "binary file" || item.Size != wantBinSizes[i] || item.Text != "" {
				t.Fatalf("%s binary[%d]: got %+v, want exists=true error='binary file' size=%d", label, i, item, wantBinSizes[i])
			}
		}

		// 6. startLine past EOF: EndLine is 0 (omitted in JS/JSON), Size is populated, no inverted L500-499 header.
		resEOF := runCodeExec(ExecRequest{
			ReadOnly: !staged,
			DryRun:   staged,
			Cwd:      dir,
			Vars:     reqVars,
			Code: prefix + `
var arr = fs.readMany([
	{ path: "short.txt", startLine: 500, endLine: 510 }
]);
JSON.stringify({
	hasEndLine0: "endLine" in arr[0],
	raw0: JSON.stringify(arr[0]),
	items: arr
});`,
		})
		if resEOF.Error != "" {
			t.Fatalf("%s EOF error: %s", label, resEOF.Error)
		}
		var eofPayload struct {
			HasEndLine0 bool             `json:"hasEndLine0"`
			Raw0        string           `json:"raw0"`
			Items       []readManyResult `json:"items"`
		}
		if err := json.Unmarshal([]byte(resEOF.Result.(string)), &eofPayload); err != nil {
			t.Fatalf("%s unmarshal EOF: %v", label, err)
		}
		if eofPayload.HasEndLine0 {
			t.Fatalf("%s expected endLine omitted in JS view when lineCount==0, got has0=%v", label, eofPayload.HasEndLine0)
		}
		if strings.Contains(eofPayload.Raw0, `"endLine"`) {
			t.Fatalf("%s expected endLine omitted in JSON, got %s", label, eofPayload.Raw0)
		}
		if !eofPayload.Items[0].Exists || eofPayload.Items[0].Size != int64(len(shortFile)) || eofPayload.Items[0].Lines != 0 || eofPayload.Items[0].StartLine != 500 || eofPayload.Items[0].EndLine != 0 || eofPayload.Items[0].Text != "" {
			t.Fatalf("%s past-EOF item: got %+v", label, eofPayload.Items[0])
		}
		rendered := renderInlineResult(eofPayload.Items)
		if strings.Contains(rendered, "L500-499") {
			t.Fatalf("%s rendered inverted line range header:\n%s", label, rendered)
		}

		// Inverted line range is rejected with TypeError before reading.
		resInv := runCodeExec(ExecRequest{
			ReadOnly: !staged,
			DryRun:   staged,
			Cwd:      dir,
			Vars:     reqVars,
			Code:     prefix + `fs.readMany([{ path: "short.txt", startLine: 5, endLine: 2 }])`,
		})
		if !strings.Contains(resInv.Error, "TypeError") || !strings.Contains(resInv.Error, "cannot be greater than endLine") {
			t.Fatalf("%s inverted range expected TypeError, got err=%q result=%v", label, resInv.Error, resInv.Result)
		}
	}

	t.Run("disk", func(t *testing.T) { assertCases(t, "disk", false) })
	t.Run("staged", func(t *testing.T) { assertCases(t, "staged", true) })

	// 7. Directory rejection on valid line ranges; inverted range fails fast with TypeError.
	rDir := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `JSON.stringify(fs.readMany([{ path: "subdir", startLine: 1, endLine: 5 }])[0])`,
	})
	if rDir.Error != "" {
		t.Fatalf("dir range error: %s", rDir.Error)
	}
	var dirItem readManyResult
	if err := json.Unmarshal([]byte(rDir.Result.(string)), &dirItem); err != nil {
		t.Fatalf("unmarshal dir range: %v", err)
	}
	if dirItem.Exists || dirItem.Error == "" {
		t.Fatalf("expected error for directory on valid range, got %+v", dirItem)
	}
	rDirInv := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.readMany([{ path: "subdir", startLine: 5, endLine: 2 }])`,
	})
	if !strings.Contains(rDirInv.Error, "TypeError") || !strings.Contains(rDirInv.Error, "cannot be greater than endLine") {
		t.Fatalf("inverted dir range expected TypeError, got err=%q result=%v", rDirInv.Error, rDirInv.Result)
	}
}

func BenchmarkFormatCompactNumberedBytes(b *testing.B) {
	line := "const value = computeMetric(input, offset, threshold);\n" // 55 bytes
	data51KB := []byte(strings.Repeat(line, 954))                       // ~51.25 KB
	dataShort := bytes.Repeat([]byte("a\n"), 1000)

	b.Run("51KB_954lines", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(data51KB)))
		for range b.N {
			s, n := formatCompactNumberedBytes(data51KB, 1)
			if n != 954 || len(s) == 0 {
				b.Fatalf("unexpected output: n=%d len=%d", n, len(s))
			}
		}
	})

	b.Run("ShortLines_1000", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(dataShort)))
		for range b.N {
			s, n := formatCompactNumberedBytes(dataShort, 1)
			if n != 1000 || len(s) == 0 {
				b.Fatalf("unexpected output: n=%d len=%d", n, len(s))
			}
		}
	})
}

func BenchmarkFormatCompactNumberedLines(b *testing.B) {
	lines := make([]string, 954)
	var totalBytes int64
	for i := range lines {
		lines[i] = "const value = computeMetric(input, offset, threshold);"
		totalBytes += int64(len(lines[i]) + 1)
	}
	b.ReportAllocs()
	b.SetBytes(totalBytes)
	b.ResetTimer()
	for range b.N {
		s := formatCompactNumberedLines(lines, 1)
		if len(s) == 0 {
			b.Fatal("empty output")
		}
	}
}

