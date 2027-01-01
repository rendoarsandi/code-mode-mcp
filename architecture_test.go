package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestPersistentSessionStateAndIsolation(t *testing.T) {
	dir := t.TempDir()
	sid := "test-sess-" + t.Name()

	// 1. Store state in read-only session
	r1 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `var cachedCount = 41; function bump(x) { return x + 1; } "init";`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 error: %s", r1.Error)
	}
	if r1.SessionId != sid {
		t.Fatalf("expected SessionId=%q, got %q", sid, r1.SessionId)
	}

	// 2. Reuse state in read-only session; verify sh and $ remain unavailable
	r2 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `({ val: bump(cachedCount), hasSh: typeof sh, hasDollar: typeof $ })`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 error: %s", r2.Error)
	}
	res2, ok := r2.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected r2 result type: %T (%v)", r2.Result, r2.Result)
	}
	if res2["val"] != int64(42) || res2["hasSh"] != "undefined" || res2["hasDollar"] != "undefined" {
		t.Fatalf("unexpected r2 result: %+v", res2)
	}

	// 3. Same sessionId in code_exec (readOnly=false) MUST NOT share VM with readOnly=true
	r3 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  false,
		SessionId: sid,
		Code:      `({ hasCached: typeof cachedCount, hasSh: typeof sh, hasDollar: typeof $ })`,
	})
	if r3.Error != "" {
		t.Fatalf("r3 error: %s", r3.Error)
	}
	res3 := r3.Result.(map[string]any)
	if res3["hasCached"] != "undefined" || res3["hasSh"] != "object" || res3["hasDollar"] != "function" {
		t.Fatalf("expected ro/rw isolation, got: %+v", res3)
	}

	// 4. resetSession clears prior state
	r4 := runCodeExec(ExecRequest{
		Cwd:          dir,
		ReadOnly:     true,
		SessionId:    sid,
		ResetSession: true,
		Code:         `typeof cachedCount`,
	})
	if r4.Error != "" || r4.Result != "undefined" {
		t.Fatalf("expected resetSession to clear cachedCount, got err=%q res=%v", r4.Error, r4.Result)
	}

	// 5. Reused session recovers cleanly after a timeout interrupt (vm.ClearInterrupt)
	rTimeout := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		TimeoutMs: 40,
		Code:      `for (;;) {}`,
	})
	if rTimeout.Error == "" || !strings.Contains(rTimeout.Error, "timeout") {
		t.Fatalf("expected timeout error, got: %+v", rTimeout)
	}
	rRecover := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `1 + 2`,
	})
	if rRecover.Error != "" || rRecover.Result != int64(3) {
		t.Fatalf("expected clean recovery after timeout interrupt, got err=%q res=%v", rRecover.Error, rRecover.Result)
	}
}

func TestFailedCheckLedgerNeverSilent(t *testing.T) {
	dir := t.TempDir()
	res := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `var a = sh.check("echo FAIL: build broken >&2; exit 7"); var b = sh.check("true"); b;`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if len(res.FailedChecks) != 1 {
		t.Fatalf("expected 1 failed check in ledger, got %d: %+v", len(res.FailedChecks), res.FailedChecks)
	}
	if !strings.Contains(res.FailedChecks[0], "exit 7") || !strings.Contains(res.FailedChecks[0], "FAIL: build broken") {
		t.Fatalf("unexpected failed check summary: %q", res.FailedChecks[0])
	}
	rendered := formatExecResult(res)
	if !strings.Contains(rendered, "[FAILED CHECKS (1)") {
		t.Fatalf("expected formatted output to include [FAILED CHECKS (1), got:\n%s", rendered)
	}
}

func TestShParallelAndCheckAll(t *testing.T) {
	dir := t.TempDir()

	// Concurrent timing & exact ordering
	t0 := time.Now()
	resP := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `var rs = sh.parallel(["sleep 0.15 && echo a", "sleep 0.15 && echo b", "sleep 0.15 && echo c"]); rs.map(function(r) { return r.text().trim(); });`,
	})
	elapsed := time.Since(t0)
	if resP.Error != "" {
		t.Fatalf("sh.parallel error: %s", resP.Error)
	}
	if elapsed > 420*time.Millisecond {
		t.Fatalf("expected parallel execution (<420ms), took %v", elapsed)
	}
	arr, ok := resP.Result.([]any)
	if !ok || len(arr) != 3 || arr[0] != "a" || arr[1] != "b" || arr[2] != "c" {
		t.Fatalf("unexpected parallel results: %#v", resP.Result)
	}

	// checkAll failure aggregation + ledger recording
	resCA := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.checkAll(["true", "echo FAIL: boom >&2; exit 2"]);`,
	})
	if resCA.Error != "" {
		t.Fatalf("sh.checkAll error: %s", resCA.Error)
	}
	m := resCA.Result.(map[string]any)
	if m["ok"] != false || m["passedCount"] != 1 || m["failedCount"] != 1 {
		t.Fatalf("unexpected checkAll summary: %+v", m)
	}
	if len(resCA.FailedChecks) != 1 || !strings.Contains(resCA.FailedChecks[0], "exit 2") {
		t.Fatalf("expected checkAll failure in ledger, got: %+v", resCA.FailedChecks)
	}

	// Empty command arrays return empty results immediately without running commands
	resEmptyP := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.parallel([]);`,
	})
	if resEmptyP.Error != "" {
		t.Fatalf("sh.parallel([]) error: %s", resEmptyP.Error)
	}
	emptyArr, ok := resEmptyP.Result.([]any)
	if !ok || len(emptyArr) != 0 {
		t.Fatalf("expected empty slice from sh.parallel([]), got: %#v", resEmptyP.Result)
	}

	resEmptyCA := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.checkAll([]);`,
	})
	if resEmptyCA.Error != "" {
		t.Fatalf("sh.checkAll([]) error: %s", resEmptyCA.Error)
	}
	emptyMap, ok := resEmptyCA.Result.(map[string]any)
	if !ok || emptyMap["ok"] != true || emptyMap["total"] != 0 || emptyMap["passedCount"] != 0 || emptyMap["failedCount"] != 0 {
		t.Fatalf("unexpected sh.checkAll([]) summary: %#v", resEmptyCA.Result)
	}
	emptyResults, ok := emptyMap["results"].([]any)
	if !ok || len(emptyResults) != 0 {
		t.Fatalf("expected empty results slice from sh.checkAll([]), got: %#v", emptyMap["results"])
	}
}

func TestBackgroundJobsAndAutoDetach(t *testing.T) {
	dir := t.TempDir()

	// 1. spawn -> jobs -> wait -> kill
	rSpawn := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var j = sh.spawn("sleep 5");
			var list = sh.jobs();
			var found = list.some(function(x) { return x.id === j.jobId && x.running; });
			var k = sh.kill(j.jobId);
			({ jobId: j.jobId, found: found, killed: k.killed, wasRunning: k.wasRunning });
		`,
	})
	if rSpawn.Error != "" {
		t.Fatalf("spawn/kill error: %s", rSpawn.Error)
	}
	m1 := rSpawn.Result.(map[string]any)
	if m1["found"] != true || m1["killed"] != true || m1["wasRunning"] != true {
		t.Fatalf("unexpected spawn/kill result: %+v", m1)
	}

	// 2. detachAfterMs auto-detaches slow command instead of failing
	rDetach := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var r = sh.run("sleep 3; echo finished", { detachAfterMs: 100 });
			r;
		`,
	})
	if rDetach.Error != "" {
		t.Fatalf("detach error: %s", rDetach.Error)
	}
	m2 := rDetach.Result.(map[string]any)
	if m2["detached"] != true || m2["running"] != true || m2["ok"] != false {
		t.Fatalf("expected detached job with ok=false, got: %+v", m2)
	}
	if _, hasDur := m2["durationMs"]; !hasDur {
		t.Fatalf("expected durationMs on detached sh.run result, got: %+v", m2)
	}
	if m2["durationMs"] != m2["elapsedMs"] {
		t.Fatalf("expected durationMs == elapsedMs on detached sh.run result, got: %+v", m2)
	}
	for _, forbidden := range []string{"output", "out", "text", "lines", "json"} {
		if _, leaked := m2[forbidden]; leaked {
			t.Fatalf("detached sh.run result leaked key %q on export: %+v", forbidden, m2)
		}
	}
	jobID, ok := m2["jobId"].(int)
	if !ok {
		if j64, ok64 := m2["jobId"].(int64); ok64 {
			jobID = int(j64)
		} else {
			t.Fatalf("unexpected jobId type %T: %v", m2["jobId"], m2["jobId"])
		}
	}
	if len(rDetach.RunningJobs) == 0 {
		t.Fatalf("expected RunningJobs to list detached job #%d", jobID)
	}

	// Clean up detached job via sh.kill on next turn
	_, _ = globalJobs.Kill("", rDetach.resolvedCwd, jobID)
}

func TestShellTemplatePreviewScratchAndEditHint(t *testing.T) {
	dir := t.TempDir()
	sample := filepath.Join(dir, "sample.txt")
	mustWriteFile(t, sample, "alpha\nfunc calculateTotalScore(x int) int {\n\treturn x * 2\n}\n")

	// 1. sh.$ quoting + .text() + .lines() + console.debug scratch + preview()
	r := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			console.debug("secret scratch line");
			var s = sh.$` + "`printf '%s|%s' ${\"a b'c\"} ${{raw: \"ok\"}}`" + `;
			var p = preview("abcdefghij".repeat(50), 30);
			log("visible");
			({ ok: s.ok, txt: s.text(), lines: s.lines(), tail: console.tail(5), prev: p });
		`,
	})
	if r.Error != "" {
		t.Fatalf("template/scratch/preview error: %s", r.Error)
	}
	if strings.Contains(r.Stdout, "secret scratch line") || !strings.Contains(r.Stdout, "visible") {
		t.Fatalf("console.debug should stay in scratch only, stdout=%q", r.Stdout)
	}
	m := r.Result.(map[string]any)
	if m["ok"] != true || m["txt"] != "a b'c|ok" {
		t.Fatalf("unexpected $ template output: %+v", m)
	}
	if !strings.Contains(m["tail"].(string), "secret scratch line") {
		t.Fatalf("expected scratch tail to contain debug log, got %q", m["tail"])
	}
	if !strings.Contains(m["prev"].(string), "[+470 chars]") {
		t.Fatalf("expected truncated preview marker, got %q", m["prev"])
	}

	// 2. fs.edit closest-match hint on miss
	rEdit := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.edit("sample.txt", "func calculateTotalScor(x int) int {", "func f() {}");`,
	})
	if rEdit.Error == "" {
		t.Fatalf("expected edit error on miss")
	}
	if !strings.Contains(rEdit.Error, "closest match at line 2") {
		t.Fatalf("expected closest-match line hint in error, got: %s", rEdit.Error)
	}
}

func TestShellCallQuotaGuardrail(t *testing.T) {
	dir := t.TempDir()
	res := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `for (var i = 0; i < 45; i++) { sh.run("true"); }`,
	})
	if res.Error == "" || !strings.Contains(res.Error, "shell call quota exceeded") {
		t.Fatalf("expected shell quota guardrail error, got: %+v", res)
	}
}

func TestSyntaxErrorHintAndNodeTestFailMatch(t *testing.T) {
	dir := t.TempDir()

	// 1. Goja SyntaxError includes ES6 synchronous hint
	resSyn := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `await foo();`,
	})
	if resSyn.Error == "" || !strings.Contains(resSyn.Error, "[hint: Goja runs synchronous ES6") {
		t.Fatalf("expected Goja ES6 syntax hint, got: %q", resSyn.Error)
	}

	// 2. sh.check matches Node TAP / ERR_ASSERTION failure markers and records in ledger
	resChk := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `var r = sh.check("printf 'ok 1 - good\\nnot ok 2 - broken\\nERR_ASSERTION: expected 1\\n'; exit 1"); r;`,
	})
	if resChk.Error != "" {
		t.Fatalf("unexpected error: %s", resChk.Error)
	}
	m := resChk.Result.(map[string]any)
	mc, okMC := asInt(m["matchCount"])
	if m["ok"] != false || !okMC || mc != 2 {
		t.Fatalf("expected 2 matched failure lines, got: %+v", m)
	}
	if len(resChk.FailedChecks) != 1 || !strings.Contains(resChk.FailedChecks[0], "not ok 2 - broken") {
		t.Fatalf("expected ledger to capture TAP failure line, got: %+v", resChk.FailedChecks)
	}
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func TestSoftEditAndEditLines(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	bPath := filepath.Join(dir, "b.txt")
	cPath := filepath.Join(dir, "c.txt")
	mustWriteFile(t, aPath, "alpha\nfunc calculateTotalScore(x int) int {\n\treturn x * 2\n}\n")
	mustWriteFile(t, bPath, "const value = 1;\n")
	mustWriteFile(t, cPath, "dup\ndup\nline3\nline4\n")

	// 1. fs.edit { soft: true } on miss returns { ok: false, error } with closest-match hint and does not abort later edit
	r := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var miss = fs.edit("a.txt", "func calculateTotalScor(x int) int {", "func f() {}", { soft: true });
			var next = fs.edit("b.txt", "const value = 1;", "const value = 2;");
			var ambig = fs.edit("c.txt", "dup", "x", { soft: true });
			var expFail = fs.edit("c.txt", "dup", "x", { soft: true, expectCount: 3 });
			var maxFail = fs.edit("c.txt", "dup", "x", { soft: true, replaceAll: true, maxReplacements: 1 });
			var multiFail = fs.edit("c.txt", [
				{ target: "line3", replacement: "LINE3" },
				{ target: "NO_SUCH_LINE", replacement: "X" }
			], { soft: true });
			({ miss: miss, next: next, ambig: ambig, expFail: expFail, maxFail: maxFail, multiFail: multiFail });
		`,
	})
	if r.Error != "" {
		t.Fatalf("soft fs.edit should not throw, got error: %s", r.Error)
	}
	res := r.Result.(map[string]any)
	miss := res["miss"].(map[string]any)
	if miss["ok"] != false || miss["changed"] != false || miss["file"] != "a.txt" {
		t.Fatalf("unexpected miss result: %+v", miss)
	}
	if errStr, _ := miss["error"].(string); !strings.Contains(errStr, "closest match at line 2") {
		t.Fatalf("expected closest-match line hint in soft error, got: %q", errStr)
	}
	next := res["next"].(map[string]any)
	if next["ok"] != true || next["changed"] != true {
		t.Fatalf("expected subsequent edit to succeed with ok:true, got: %+v", next)
	}
	ambig := res["ambig"].(map[string]any)
	if occ, ok := asInt(ambig["occurrences"]); !ok || ambig["ok"] != false || ambig["changed"] != false || occ != 2 {
		t.Fatalf("expected ambiguity soft failure with occurrences=2, got: %+v", ambig)
	}
	expFail := res["expFail"].(map[string]any)
	if occ, ok := asInt(expFail["occurrences"]); !ok || expFail["ok"] != false || occ != 2 {
		t.Fatalf("expected expectCount soft failure, got: %+v", expFail)
	}
	maxFail := res["maxFail"].(map[string]any)
	if occ, ok := asInt(maxFail["occurrences"]); !ok || maxFail["ok"] != false || occ != 2 {
		t.Fatalf("expected maxReplacements soft failure, got: %+v", maxFail)
	}
	multiFail := res["multiFail"].(map[string]any)
	if ea, ok := asInt(multiFail["editsApplied"]); !ok || multiFail["ok"] != false || multiFail["changed"] != false || ea != 0 {
		t.Fatalf("expected multi-edit soft failure to apply 0 edits, got: %+v", multiFail)
	}
	// Verify a.txt and c.txt remained untouched, while b.txt was updated
	if rawA, _ := os.ReadFile(aPath); !strings.Contains(string(rawA), "calculateTotalScore") {
		t.Fatalf("a.txt should be untouched: %s", string(rawA))
	}
	if rawB, _ := os.ReadFile(bPath); string(rawB) != "const value = 2;\n" {
		t.Fatalf("b.txt should be updated, got: %q", string(rawB))
	}
	if rawC, _ := os.ReadFile(cPath); !strings.Contains(string(rawC), "line3") {
		t.Fatalf("c.txt should be untouched after multi-edit soft failure: %s", string(rawC))
	}

	// 2. fs.editLines { soft: true } on out-of-range and expectStart/expectEnd mismatch
	rLines := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var oor = fs.editLines("c.txt", 1, 99, "nope", { soft: true });
			var badStart = fs.editLines("c.txt", 1, 2, "nope", { soft: true, expectStart: "NOPE" });
			var badEnd = fs.editLines("c.txt", 1, 3, "nope", { soft: true, expectEnd: "NOPE" });
			var okEdit = fs.editLines("c.txt", 3, 3, "LINE3", { expectStart: "line3" });
			({ oor: oor, badStart: badStart, badEnd: badEnd, okEdit: okEdit });
		`,
	})
	if rLines.Error != "" {
		t.Fatalf("soft fs.editLines should not throw, got error: %s", rLines.Error)
	}
	rl := rLines.Result.(map[string]any)
	for _, k := range []string{"oor", "badStart", "badEnd"} {
		m := rl[k].(map[string]any)
		if m["ok"] != false || m["changed"] != false || m["file"] != "c.txt" || m["error"] == "" {
			t.Fatalf("expected soft failure for %s, got: %+v", k, m)
		}
	}
	okEdit := rl["okEdit"].(map[string]any)
	if okEdit["ok"] != true || okEdit["changed"] != true {
		t.Fatalf("expected valid editLines ok=true, got: %+v", okEdit)
	}
	if rawC, _ := os.ReadFile(cPath); !strings.Contains(string(rawC), "LINE3") {
		t.Fatalf("expected c.txt line 3 to be updated, got: %s", string(rawC))
	}
}

func TestCheckOutputIdCachingAndLedger(t *testing.T) {
	dir := t.TempDir()

	// 1. Failing sh.check caches raw output under outputId and surfaces it in FailedChecks
	rFail := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.check("printf 'line1\\nFAIL: assertion x\\nline3_detail\\n'; exit 3");`,
	})
	if rFail.Error != "" {
		t.Fatalf("unexpected error: %s", rFail.Error)
	}
	mFail := rFail.Result.(map[string]any)
	outID, _ := mFail["outputId"].(string)
	if outID == "" {
		t.Fatalf("expected non-empty outputId on failed sh.check, got: %+v", mFail)
	}
	if bytesVal, ok := mFail["bytes"].(int); !ok || bytesVal <= 0 {
		if b64, ok64 := mFail["bytes"].(int64); !ok64 || b64 <= 0 {
			t.Fatalf("expected positive bytes on failed sh.check, got: %+v", mFail)
		}
	}
	if len(rFail.FailedChecks) != 1 || !strings.Contains(rFail.FailedChecks[0], "outputId="+outID) {
		t.Fatalf("expected FailedChecks to include outputId=%s, got: %+v", outID, rFail.FailedChecks)
	}

	// Follow-up code_read({ outputId }) retrieves full raw output
	rRead := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		OutputId: outID,
	})
	if rRead.Error != "" {
		t.Fatalf("code_read({ outputId }) error: %s", rRead.Error)
	}
	if !strings.Contains(rRead.Stdout, "line1") || !strings.Contains(rRead.Stdout, "FAIL: assertion x") || !strings.Contains(rRead.Stdout, "line3_detail") {
		t.Fatalf("expected cached output to contain full raw text, got: %q", rRead.Stdout)
	}

	// 2. Passing sh.check: small output omits outputId, >2048B output caches outputId
	rPass := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var small = sh.check("echo ok");
			var big = sh.check("python3 -c \"print('x'*2500)\" 2>/dev/null || printf '%02500d\\n' 0");
			({ small: small, big: big });
		`,
	})
	if rPass.Error != "" {
		t.Fatalf("passing sh.check error: %s", rPass.Error)
	}
	mp := rPass.Result.(map[string]any)
	small := mp["small"].(map[string]any)
	if _, exists := small["outputId"]; exists {
		t.Fatalf("expected small passing sh.check to omit outputId, got: %+v", small)
	}
	big := mp["big"].(map[string]any)
	bigID, _ := big["outputId"].(string)
	if bigID == "" {
		t.Fatalf("expected >2048B passing sh.check to cache outputId, got: %+v", big)
	}
	rReadBig := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, OutputId: bigID})
	if rReadBig.Error != "" || len(rReadBig.Stdout) <= 2048 {
		t.Fatalf("expected >2048B cached output from passing check, err=%q len=%d", rReadBig.Error, len(rReadBig.Stdout))
	}

	// 3. sh.checkAll failure also caches outputId and records it in FailedChecks
	rCA := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.checkAll(["true", "echo FAIL: suite2 >&2; exit 4"]);`,
	})
	if rCA.Error != "" {
		t.Fatalf("sh.checkAll error: %s", rCA.Error)
	}
	caMap := rCA.Result.(map[string]any)
	var caFail map[string]any
	switch rs := caMap["results"].(type) {
	case []map[string]any:
		caFail = rs[1]
	case []any:
		caFail = rs[1].(map[string]any)
	default:
		t.Fatalf("unexpected checkAll results type %T", caMap["results"])
	}
	caID, _ := caFail["outputId"].(string)
	if caID == "" || len(rCA.FailedChecks) != 1 || !strings.Contains(rCA.FailedChecks[0], "outputId="+caID) {
		t.Fatalf("expected checkAll failure outputId in result & ledger, fail=%+v ledger=%+v", caFail, rCA.FailedChecks)
	}
}

func TestPartialProgressCompletedBeforeError(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "a.js"), "const a = 1;\n")
	mustWriteFile(t, filepath.Join(dir, "missing.js"), "const m = 1;\n")

	atomicFalse := false
	res := runCodeExec(ExecRequest{
		Cwd:    dir,
		Atomic: &atomicFalse,
		Code: `
			fs.edit("a.js", "const a = 1;", "const a = 2;");
			fs.write("b.js", "const b = 3;\n");
			sh.run("echo step3");
			fs.edit("missing.js", "DOES_NOT_EXIST", "nope");
		`,
	})
	if res.Error == "" {
		t.Fatalf("expected error on missing target")
	}
	wantSteps := []string{`fs.edit("a.js")`, `fs.write("b.js")`, `sh.run("echo step3")`}
	if len(res.CompletedBeforeError) != len(wantSteps) {
		t.Fatalf("expected %d CompletedBeforeError steps, got %d: %+v", len(wantSteps), len(res.CompletedBeforeError), res.CompletedBeforeError)
	}
	for i, w := range wantSteps {
		if res.CompletedBeforeError[i] != w {
			t.Fatalf("step %d: expected %q, got %q", i, w, res.CompletedBeforeError[i])
		}
	}
	rendered := formatExecResult(res)
	if !strings.Contains(rendered, `[completed before error: fs.edit("a.js"), fs.write("b.js"), sh.run("echo step3")]`) {
		t.Fatalf("expected formatted result to render completed-before-error line, got:\n%s", rendered)
	}

	// Also verify atomic: true after sh.run auto-commit populates CompletedBeforeError
	resAuto := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			fs.edit("a.js", "const a = 2;", "const a = 3;");
			sh.run("echo committed");
			throw new Error("boom");
		`,
	})
	if resAuto.Error == "" || len(resAuto.CompletedBeforeError) != 2 {
		t.Fatalf("expected error + 2 completed steps after sh.run auto-commit, got err=%q steps=%+v", resAuto.Error, resAuto.CompletedBeforeError)
	}
	if !strings.Contains(formatExecResult(resAuto), `[completed before error: fs.edit("a.js"), sh.run("echo committed")]`) {
		t.Fatalf("expected completed-before-error summary for atomic+sh.run, got:\n%s", formatExecResult(resAuto))
	}
}

func TestFsJsonReadAndError(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "cfg.json"), `{"name":"demo","count":3,"items":["x","y"],"nilVal":null}`)
	mustWriteFile(t, filepath.Join(dir, "bad.json"), `{"broken": `)
	mustWriteFile(t, filepath.Join(dir, "null.json"), `null`)

	// 1. Works in strictly read-only code_read and code_exec
	for _, ro := range []bool{true, false} {
		r := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: ro,
			Code:     `var c = fs.json("cfg.json"); var n = fs.json("null.json"); ({ name: c.name, count: c.count, second: c.items[1], isNull: c.nilVal === null, topNull: n === null });`,
		})
		if r.Error != "" {
			t.Fatalf("fs.json (readOnly=%v) error: %s", ro, r.Error)
		}
		m := r.Result.(map[string]any)
		if m["name"] != "demo" || m["second"] != "y" || m["isNull"] != true || m["topNull"] != true {
			t.Fatalf("unexpected fs.json parsed result (readOnly=%v): %+v", ro, m)
		}
	}

	// 2. Invalid JSON throws clear parse error including file path
	rBad := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.json("bad.json");`,
	})
	if rBad.Error == "" || !strings.Contains(rBad.Error, "bad.json") || !strings.Contains(rBad.Error, "invalid JSON") {
		t.Fatalf("expected invalid JSON error mentioning bad.json, got: %q", rBad.Error)
	}
}

func TestStickySessionCwdAndReset(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	mustWriteFile(t, filepath.Join(dir1, "marker.txt"), "one")
	mustWriteFile(t, filepath.Join(dir2, "marker.txt"), "two")
	sid := "sticky-cwd-" + t.Name()

	// 1. First call sets session cwd to dir1
	r1 := runCodeExec(ExecRequest{
		Cwd:       dir1,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("marker.txt")`,
	})
	if r1.Error != "" || r1.Result != "one" {
		t.Fatalf("r1 failed: err=%q res=%v", r1.Error, r1.Result)
	}

	// 2. Omitting cwd in the same session reuses dir1
	r2 := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("marker.txt")`,
	})
	if r2.Error != "" || r2.Result != "one" {
		t.Fatalf("r2 failed to reuse session cwd: err=%q res=%v", r2.Error, r2.Result)
	}

	// 3. Explicit new cwd updates session sticky cwd to dir2
	r3 := runCodeExec(ExecRequest{
		Cwd:       dir2,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("marker.txt")`,
	})
	if r3.Error != "" || r3.Result != "two" {
		t.Fatalf("r3 failed to switch session cwd: err=%q res=%v", r3.Error, r3.Result)
	}

	r4 := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("marker.txt")`,
	})
	if r4.Error != "" || r4.Result != "two" {
		t.Fatalf("r4 failed to retain updated session cwd: err=%q res=%v", r4.Error, r4.Result)
	}

	// 4. ResetSession clears session cwd (falls back to FallbackCwd / process cwd)
	r5 := runCodeExec(ExecRequest{
		FallbackCwd:  dir1,
		ReadOnly:     true,
		SessionId:    sid,
		ResetSession: true,
		Code:         `fs.read("marker.txt")`,
	})
	if r5.Error != "" || r5.Result != "one" {
		t.Fatalf("r5 failed after ResetSession: err=%q res=%v", r5.Error, r5.Result)
	}
}

func TestShellOptionAndStreamHelpers(t *testing.T) {
	dir := t.TempDir()

	// 1. sh.run non-detached completion filtering, stderr preservation, autoPrint, and strict TypeError
	resRun := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var ok = sh.run("cat", { stdin: "a\nERR 1\nb\nERR 2\n", grep: /ERR/, head: 1, detachAfterMs: 2000, print: true });
			var fail = sh.run("echo 'boom err' >&2; exit 3", { grep: /NOMATCH/, detachAfterMs: 2000, print: true });
			({ okStdout: ok.stdout, failCode: fail.code, failStderr: fail.stderr });
		`,
	})
	if resRun.Error != "" {
		t.Fatalf("sh.run non-detached failed: %s", resRun.Error)
	}
	mRun := resRun.Result.(map[string]any)
	if !strings.Contains(mRun["okStdout"].(string), "ERR 1") || strings.Contains(mRun["okStdout"].(string), "ERR 2") {
		t.Fatalf("unexpected non-detached filtered stdout: %+v", mRun)
	}
	if !strings.Contains(mRun["failStderr"].(string), "boom err") || !strings.Contains(resRun.Stdout, "[exit code 3]") {
		t.Fatalf("expected stderr preservation on non-detached non-zero exit, got res=%+v stdout=%q", mRun, resRun.Stdout)
	}
	resTypeErr := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.run("echo hi", /not-opts/)`,
	})
	if resTypeErr.Error == "" || !strings.Contains(resTypeErr.Error, "second argument must be an options object") {
		t.Fatalf("expected TypeError for non-object sh.run opts, got: %+v", resTypeErr)
	}

	// 2. sh.check & sh.checkAll option object + RegExp argument parsing
	resCheck := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var cObj = sh.check("cat; exit 1", { stdin: "ok\nCUSTOM_ERR 1\nCUSTOM_ERR 2\n", filter: /CUSTOM_ERR/, maxMatches: 1, tailLines: 1, contextLines: 0, detachAfterMs: 2000 });
			var cRe = sh.check("echo 'MY_BAD_LINE'; exit 1", /MY_BAD/);
			var caObj = sh.checkAll(["cat; exit 1"], { stdin: "x\nALL_ERR\n", filter: /ALL_ERR/, maxMatches: 5, tailLines: 1, contextLines: 0 });
			var caRe = sh.checkAll(["echo 'RE_HIT'; exit 1"], /RE_HIT/);
			({ cObjLen: cObj.matches.length, cObjTotal: cObj.matchCount, cReMatches: cRe.matchCount, caObjMatches: caObj.results[0].matchCount, caReMatches: caRe.results[0].matchCount });
		`,
	})
	if resCheck.Error != "" {
		t.Fatalf("sh.check/checkAll options failed: %s", resCheck.Error)
	}
	mChk := resCheck.Result.(map[string]any)
	if mChk["cObjLen"] != int64(1) || mChk["cObjTotal"] != int64(2) || mChk["cReMatches"] != int64(1) || mChk["caObjMatches"] != int64(1) || mChk["caReMatches"] != int64(1) {
		t.Fatalf("unexpected check/checkAll match counts: %#v", mChk)
	}

	// 3. sh.parallel options (stdin, grep, head, print header), strict non-object opts rejection, and stderr filtering
	resPar := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var p1 = sh.parallel(["cat", "echo 'only stderr' >&2; exit 2"], { stdin: "ok\nHIT 1\nHIT 2\n", grep: /HIT/, head: 1, print: true });
			({ p1Out: p1[0].stdout, p1Err: p1[1].stderr });
		`,
	})
	if resPar.Error != "" {
		t.Fatalf("sh.parallel options failed: %s", resPar.Error)
	}
	mPar := resPar.Result.(map[string]any)
	if !strings.Contains(mPar["p1Out"].(string), "HIT 1") || strings.Contains(mPar["p1Out"].(string), "HIT 2") {
		t.Fatalf("unexpected sh.parallel filtered stdout: %+v", mPar)
	}
	if mPar["p1Err"].(string) != "" {
		t.Fatalf("expected sh.parallel stderr to remain filtered (empty on grep miss), got: %q", mPar["p1Err"])
	}
	if !strings.Contains(resPar.Stdout, "[0: cat -> code=0]\n") {
		t.Fatalf("expected sh.parallel autoPrint header format, got: %q", resPar.Stdout)
	}

	resParBadOpts := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `sh.parallel(["echo strict"], "ignored-non-object");`,
	})
	if !strings.Contains(resParBadOpts.Error, "TypeError") || !strings.Contains(resParBadOpts.Error, "second argument must be an options object") {
		t.Fatalf("expected sh.parallel TypeError for non-object opts, got: %+v", resParBadOpts)
	}
}

func TestShellCommitStagedOrderingAndGuards(t *testing.T) {
	dir := t.TempDir()

	// 1. Option parsing failure in sh.run must not commit staged writes
	resRunOptErr := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			fs.write("staged_run_opt_err.txt", "should not commit");
			sh.run("echo hi", /not-opts/);
		`,
	})
	if !strings.Contains(resRunOptErr.Error, "second argument must be an options object") {
		t.Fatalf("expected sh.run option TypeError, got: %+v", resRunOptErr)
	}
	if _, err := os.Stat(filepath.Join(dir, "staged_run_opt_err.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged_run_opt_err.txt not to be committed on option error, stat err=%v", err)
	}
	if len(resRunOptErr.EditedFiles) != 0 {
		t.Fatalf("expected no committed EditedFiles on sh.run option error, got: %v", resRunOptErr.EditedFiles)
	}

	// 2. Option parsing failure in sh.check must not commit staged writes
	resCheckOptErr := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			fs.write("staged_check_opt_err.txt", "should not commit");
			sh.check("echo hi", { filter: "[" });
		`,
	})
	if resCheckOptErr.Error == "" {
		t.Fatalf("expected sh.check invalid filter error, got none")
	}
	if _, err := os.Stat(filepath.Join(dir, "staged_check_opt_err.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged_check_opt_err.txt not to be committed on option error, stat err=%v", err)
	}
	if len(resCheckOptErr.EditedFiles) != 0 {
		t.Fatalf("expected no committed EditedFiles on sh.check option error, got: %v", resCheckOptErr.EditedFiles)
	}

	// 2b. Empty command arrays in sh.parallel and sh.checkAll validate options,
	// return early before quota checks, and do not commit staged writes.
	resParallelEmpty := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: fmt.Sprintf(`
			var cmds = [];
			for (var i = 0; i < %d; i++) cmds.push("true");
			sh.parallel(cmds);
			fs.write("staged_parallel_empty.txt", "should not commit");
			sh.parallel([], { tail: 5 });
			sh.checkAll([], { tail: 5 });
			var pErr = "", cErr = "";
			try { sh.parallel([], { grep: "[" }); } catch (e) { pErr = String(e); }
			try { sh.checkAll([], { filter: "[" }); } catch (e) { cErr = String(e); }
			if (!pErr || !cErr) throw new Error("expected invalid option errors on empty arrays: " + pErr + " / " + cErr);
			throw new Error("abort after empty parallel");
		`, maxShellCallsPerExec),
	})
	if !strings.Contains(resParallelEmpty.Error, "abort after empty parallel") {
		t.Fatalf("expected empty sh.parallel/sh.checkAll to validate options and return early without quota errors, got: %+v", resParallelEmpty)
	}
	if _, err := os.Stat(filepath.Join(dir, "staged_parallel_empty.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged_parallel_empty.txt not to be committed on empty parallel calls, stat err=%v", err)
	}
	if len(resParallelEmpty.EditedFiles) != 0 {
		t.Fatalf("expected no committed EditedFiles on empty parallel calls, got: %v", resParallelEmpty.EditedFiles)
	}

	// 2c. Option parsing failure in sh.checkAll and sh.parallel must not commit staged writes
	for _, tc := range []struct {
		name     string
		filename string
		callCode string
	}{
		{"sh.checkAll_invalid_filter", "staged_checkall_opt_err.txt", `sh.checkAll(["echo hi"], { filter: "[" });`},
		{"sh.parallel_invalid_grep", "staged_parallel_opt_err.txt", `sh.parallel(["echo hi"], { grep: "[" });`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd: dir,
				Code: fmt.Sprintf(`
					fs.write(%q, "should not commit");
					%s
				`, tc.filename, tc.callCode),
			})
			if res.Error == "" {
				t.Fatalf("expected option parsing error for %s, got none", tc.name)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.filename)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s not to be committed on option error, stat err=%v", tc.filename, err)
			}
			if len(res.EditedFiles) != 0 {
				t.Fatalf("expected no committed EditedFiles on %s option error, got: %v", tc.name, res.EditedFiles)
			}
		})
	}

	// 3. Quota exhaustion in sh.run, sh.check (with detachAfterMs > 0), sh.parallel, and sh.checkAll must not commit staged writes
	for _, tc := range []struct {
		name     string
		filename string
		callCode string
	}{
		{"sh.run_quota", "staged_run_quota.txt", `sh.run("echo hi", { detachAfterMs: 1000 });`},
		{"sh.check_quota", "staged_check_quota.txt", `sh.check("echo hi", { detachAfterMs: 1000 });`},
		{"sh.parallel_quota", "staged_parallel_quota.txt", `sh.parallel(["echo hi"]);`},
		{"sh.checkAll_quota", "staged_checkall_quota.txt", `sh.checkAll(["echo hi"]);`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd: dir,
				Code: fmt.Sprintf(`
					var cmds = [];
					for (var i = 0; i < %d; i++) cmds.push("true");
					sh.parallel(cmds);
					fs.write(%q, "should not commit on quota");
					%s
				`, maxShellCallsPerExec, tc.filename, tc.callCode),
			})
			if !strings.Contains(res.Error, "shell call quota exceeded") {
				t.Fatalf("expected shell call quota exceeded error, got: %+v", res)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.filename)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s not to be committed on quota error, stat err=%v", tc.filename, err)
			}
			if len(res.EditedFiles) != 0 {
				t.Fatalf("expected no committed EditedFiles on quota error, got: %v", res.EditedFiles)
			}
		})
	}

	// 4. allowShell=false enforces exact error messages for all 11 guarded sh.* methods while keeping sh.quote unguarded
	resGuard := execNoShell(dir, `
			var errs = {};
			var calls = {
				"sh.$": function() { return sh.$(["echo hi"]); },
				"sh.tmpDir": function() { return sh.tmpDir(); },
				"sh.tmpFile": function() { return sh.tmpFile("a.txt", "x"); },
				"sh.run": function() { return sh.run("echo hi"); },
				"sh.check": function() { return sh.check("echo hi"); },
				"sh.parallel": function() { return sh.parallel(["echo hi"]); },
				"sh.checkAll": function() { return sh.checkAll(["echo hi"]); },
				"sh.spawn": function() { return sh.spawn("echo hi"); },
				"sh.jobs": function() { return sh.jobs(); },
				"sh.wait": function() { return sh.wait(1); },
				"sh.kill": function() { return sh.kill(1); }
			};
			for (var k in calls) {
				try { calls[k](); errs[k] = "NO_ERROR"; } catch (e) { errs[k] = String(e); }
			}
			({ errs: errs, quoted: sh.quote("hello world") });
		`)
	if resGuard.Error != "" {
		t.Fatalf("unexpected error in allowShell=false guard test: %s", resGuard.Error)
	}
	mGuard := resGuard.Result.(map[string]any)
	if mGuard["quoted"] != "'hello world'" {
		t.Fatalf("expected sh.quote to remain unguarded, got: %v", mGuard["quoted"])
	}
	errsMap := mGuard["errs"].(map[string]any)
	for _, name := range []string{"sh.$", "sh.tmpDir", "sh.tmpFile", "sh.run", "sh.check", "sh.parallel", "sh.checkAll", "sh.spawn", "sh.jobs", "sh.wait", "sh.kill"} {
		want := name + " is disabled (allowShell=false)"
		got, _ := errsMap[name].(string)
		if !strings.Contains(got, want) {
			t.Errorf("for %s: expected error containing %q, got %q", name, want, got)
		}
	}
}

func TestDryRunDisablesShellExecution(t *testing.T) {
	allowTrue := true
	cases := []struct {
		name       string
		allowShell *bool
	}{
		{name: "allowShell_omitted", allowShell: nil},
		{name: "allowShell_true", allowShell: &allowTrue},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			markerPath := filepath.Join(dir, "dryrun_marker.txt")
			res := runCodeExec(ExecRequest{
				Cwd:        dir,
				DryRun:     true,
				AllowShell: tc.allowShell,
				Code: `
					var marker = ` + strconv.Quote(markerPath) + `;
					var errs = {};
					var calls = {
						"sh.$": function() { return sh.$(["printf bad > " + marker]); },
						"sh.tmpDir": function() { return sh.tmpDir(); },
						"sh.tmpFile": function() { return sh.tmpFile("a.txt", "x"); },
						"sh.run": function() { return sh.run("printf bad > " + marker); },
						"sh.check": function() { return sh.check("printf bad > " + marker); },
						"sh.parallel": function() { return sh.parallel(["printf bad > " + marker]); },
						"sh.checkAll": function() { return sh.checkAll(["printf bad > " + marker]); },
						"sh.spawn": function() { return sh.spawn("printf bad > " + marker); },
						"sh.jobs": function() { return sh.jobs(); },
						"sh.wait": function() { return sh.wait(1); },
						"sh.kill": function() { return sh.kill(1); }
					};
					for (var k in calls) {
						try { calls[k](); errs[k] = "NO_ERROR"; } catch (e) { errs[k] = String(e); }
					}
					({ errs: errs, dollarType: typeof $, quoted: sh.quote("hello world") });
				`,
			})
			if res.Error != "" {
				t.Fatalf("unexpected error in dryRun shell guard test: %s", res.Error)
			}
			if !res.DryRun {
				t.Fatalf("expected DryRun=true in result")
			}
			m := res.Result.(map[string]any)
			if m["dollarType"] != "undefined" {
				t.Fatalf("expected global $ to be undefined in dryRun mode, got typeof $ = %v", m["dollarType"])
			}
			if m["quoted"] != "'hello world'" {
				t.Fatalf("expected sh.quote to remain callable in dryRun mode, got: %v", m["quoted"])
			}
			errsMap := m["errs"].(map[string]any)
			for _, name := range []string{"sh.$", "sh.tmpDir", "sh.tmpFile", "sh.run", "sh.check", "sh.parallel", "sh.checkAll", "sh.spawn", "sh.jobs", "sh.wait", "sh.kill"} {
				want := name + " is disabled in dry-run mode (dryRun=true)"
				got, _ := errsMap[name].(string)
				if !strings.Contains(got, want) {
					t.Errorf("for %s: expected error containing %q, got %q", name, want, got)
				}
			}
			if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("marker file %s must not be created in dryRun mode, stat err=%v", markerPath, err)
			}
		})
	}
}
func TestCheckFailureSummaryPrioritizesTestFailureAnchors(t *testing.T) {
	dir := t.TempDir()
	// Earlier passing test logs PANIC:/ERROR, while the real failure is --- FAIL: later.
	res := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `sh.check("printf 'PANIC: runtime worker failed\\nERROR benign log\\n--- FAIL: TestRealFailure (0.01s)\\n    file_test.go:42: boom\\nFAIL\\nFAIL\\tpkg/cmd\\t1.2s\\n'; exit 1");`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if len(res.FailedChecks) != 1 {
		t.Fatalf("expected 1 failed check, got: %+v", res.FailedChecks)
	}
	if !strings.Contains(res.FailedChecks[0], "--- FAIL: TestRealFailure (0.01s)") {
		t.Fatalf("expected failed check summary to prioritize '--- FAIL:', got: %q", res.FailedChecks[0])
	}
	if !strings.Contains(res.FailedChecks[0], "file_test.go:42: boom") {
		t.Fatalf("expected failed check summary to inline assertion detail line, got: %q", res.FailedChecks[0])
	}

	// When Matches is filled before the failure line, Tail package-level FAIL still beats incidental PANIC.
	c := checkResult{
		Matches: []string{"PANIC: expected panic recovery test", "ERROR benign"},
		Tail:    []string{"FAIL", "FAIL\tMarket-bot/cmd/realbot\t22.5s"},
	}
	if got := c.failureSummary(); got != "FAIL\tMarket-bot/cmd/realbot\t22.5s" {
		t.Fatalf("expected tail package FAIL summary, got: %q", got)
	}

	// Nested subtest header and assertion line are included; sibling top-level test and FAIL stop collection.
	sub := checkResult{
		Matches: []string{"--- FAIL: TestOuter (0.00s)", "    --- FAIL: TestOuter/sub (0.00s)", "--- FAIL: TestOther (0.00s)"},
		Tail: []string{
			"--- FAIL: TestOuter (0.00s)",
			"    --- FAIL: TestOuter/sub (0.00s)",
			"        fees_test.go:222: got +Inf, want 0",
			"--- FAIL: TestOther (0.00s)",
			"        other_test.go:10: unrelated",
			"FAIL",
		},
	}
	wantSub := "--- FAIL: TestOuter (0.00s) | --- FAIL: TestOuter/sub (0.00s) | fees_test.go:222: got +Inf, want 0"
	if got := sub.failureSummary(); got != wantSub {
		t.Fatalf("unexpected subtest failure summary:\ngot:  %q\nwant: %q", got, wantSub)
	}

	// Oversized detail line is UTF-8 truncated to maxFailureSummaryBytes.
	longUTF8 := checkResult{
		Matches: []string{"FAIL: boom"},
		Tail:    []string{"FAIL: boom", strings.Repeat("🔥", 200)},
	}
	gotLong := longUTF8.failureSummary()
	if len(gotLong) > maxFailureSummaryBytes || !strings.HasSuffix(gotLong, "...") {
		t.Fatalf("expected bounded UTF-8 truncated summary (<=%d bytes with ...), got len=%d: %q", maxFailureSummaryBytes, len(gotLong), gotLong)
	}
	if !utf8.ValidString(gotLong) {
		t.Fatalf("expected valid UTF-8 summary, got: %q", gotLong)
	}
}

func TestShellResultOutAliasIsNonEnumerable(t *testing.T) {
	dir := t.TempDir()
	res := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var c = sh.check("printf 'hello-out\\n'; printf 'hello-err\\n' >&2");
			var r = sh.run("printf 'run-out\\n'; printf 'run-err\\n' >&2");
			var p = sh.parallel(["printf 'par-out\\n'; printf 'par-err\\n' >&2"])[0];
			var j = sh.spawn("printf 'wait-out\\n'; printf 'wait-err\\n' >&2");
			var w = sh.wait(j.jobId, 3000);
			({
				checkOutEq: c.out === c.output,
				checkOut: c.out,
				checkKeys: Object.keys(c),
				checkHasOutInJSON: JSON.stringify(c).indexOf('"out"') >= 0,
				checkHasOutputInJSON: JSON.stringify(c).indexOf('"output"') >= 0,
				runOutEq: r.out === r.output,
				runOut: r.out,
				runKeys: Object.keys(r),
				runHasOutInJSON: JSON.stringify(r).indexOf('"out"') >= 0,
				runHasOutputInJSON: JSON.stringify(r).indexOf('"output"') >= 0,
				parOutEq: p.out === p.output,
				parOut: p.out,
				parHasOutInJSON: JSON.stringify(p).indexOf('"out"') >= 0,
				parHasOutputInJSON: JSON.stringify(p).indexOf('"output"') >= 0,
				waitOutEq: w.out === w.output,
				waitOut: w.out,
				waitHasOutInJSON: JSON.stringify(w).indexOf('"out"') >= 0,
				waitHasOutputInJSON: JSON.stringify(w).indexOf('"output"') >= 0,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["checkOutEq"] != true || !strings.Contains(m["checkOut"].(string), "hello-out") || !strings.Contains(m["checkOut"].(string), "hello-err") {
		t.Fatalf("unexpected sh.check .out behavior: %+v", m)
	}
	if m["checkHasOutInJSON"] != false || m["checkHasOutputInJSON"] != false {
		t.Fatalf("sh.check .out/.output must stay non-enumerable in JSON.stringify: %+v", m)
	}
	if ck, ok := m["checkKeys"].([]any); !ok || slices.Contains(ck, any("out")) || slices.Contains(ck, any("output")) {
		t.Fatalf("sh.check Object.keys must omit .out/.output: %+v", m["checkKeys"])
	}
	if m["runOutEq"] != true || !strings.Contains(m["runOut"].(string), "run-out") || !strings.Contains(m["runOut"].(string), "run-err") {
		t.Fatalf("unexpected sh.run .out behavior: %+v", m)
	}
	if m["runHasOutInJSON"] != false || m["runHasOutputInJSON"] != false {
		t.Fatalf("sh.run .out/.output must stay non-enumerable in JSON.stringify: %+v", m)
	}
	if rk, ok := m["runKeys"].([]any); !ok || slices.Contains(rk, any("out")) || slices.Contains(rk, any("output")) {
		t.Fatalf("sh.run Object.keys must omit .out/.output: %+v", m["runKeys"])
	}
	if m["parOutEq"] != true || !strings.Contains(m["parOut"].(string), "par-out") || !strings.Contains(m["parOut"].(string), "par-err") {
		t.Fatalf("unexpected sh.parallel .out behavior: %+v", m)
	}
	if m["parHasOutInJSON"] != false || m["parHasOutputInJSON"] != false {
		t.Fatalf("sh.parallel .out/.output must stay non-enumerable in JSON.stringify: %+v", m)
	}
	if m["waitOutEq"] != true || !strings.Contains(m["waitOut"].(string), "wait-out") || !strings.Contains(m["waitOut"].(string), "wait-err") {
		t.Fatalf("unexpected sh.wait .out behavior: %+v", m)
	}
	if m["waitHasOutInJSON"] != false || m["waitHasOutputInJSON"] != false {
		t.Fatalf("sh.wait .out/.output must stay non-enumerable in JSON.stringify: %+v", m)
	}
}


