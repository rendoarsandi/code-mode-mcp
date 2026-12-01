package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if m2["detached"] != true || m2["running"] != true {
		t.Fatalf("expected detached job, got: %+v", m2)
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
	_, _ = globalJobs.Kill(jobID)
}

func TestShellTemplatePreviewScratchAndEditHint(t *testing.T) {
	dir := t.TempDir()
	sample := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sample, []byte("alpha\nfunc calculateTotalScore(x int) int {\n\treturn x * 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}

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
	if m["ok"] != false || m["matchCount"] != 2 {
		t.Fatalf("expected 2 matched failure lines, got: %+v", m)
	}
	if len(resChk.FailedChecks) != 1 || !strings.Contains(resChk.FailedChecks[0], "not ok 2 - broken") {
		t.Fatalf("expected ledger to capture TAP failure line, got: %+v", resChk.FailedChecks)
	}
}
