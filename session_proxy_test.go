package main

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func createTestZip(t *testing.T, zipPath string, files map[string]string) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip %s: %v", zipPath, err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip %s: %v", zipPath, err)
	}
}

func initTestGitRepo(t *testing.T, dir, filename, content, commitMsg string) {
	t.Helper()
	mustWriteFile(t, filepath.Join(dir, filename), content)
	run := func(args ...string) { t.Helper(); runGitHelper(t, dir, args...) }
	run("init")
	run("add", filename)
	run("commit", "-m", commitMsg)
}

func TestStaleShellClosuresRespectAllowShellFalse(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	sid := "stale-sh-" + t.Name()
	allowTrue := true
	allowFalse := false

	// Turn 1: allowShell=true; save all shell closures on globalThis.
	r1 := runCodeExec(ExecRequest{
		Cwd:        dirA,
		SessionId:  sid,
		AllowShell: &allowTrue,
		Code: `
			globalThis._savedSpawn = sh.spawn;
			globalThis._savedRun = sh.run;
			globalThis._savedCheck = sh.check;
			globalThis._savedParallel = sh.parallel;
			globalThis._savedCheckAll = sh.checkAll;
			globalThis._savedTmpFile = sh.tmpFile;
			globalThis._savedTmpDir = sh.tmpDir;
			globalThis._savedJobs = sh.jobs;
			globalThis._savedWait = sh.wait;
			globalThis._savedKill = sh.kill;
			globalThis._savedDollar = $;
			globalThis._savedPrint = print;
			globalThis._jsState = "persisted-ok";
			"saved";
		`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}

	canaryPath := filepath.Join(dirA, "shell_canary.txt")

	// Turn 2: allowShell=false in dirB; every saved shell closure must throw allowShell=false.
	r2 := runCodeExec(ExecRequest{
		Cwd:        dirB,
		SessionId:  sid,
		AllowShell: &allowFalse,
		Code: `
			globalThis._savedPrint("turn2-stdout-marker");
			var canary = ` + strconv.Quote(canaryPath) + `;
			var checks = [
				["spawn",    function() { return globalThis._savedSpawn("printf SHELL_CANARY_OK > " + canary); }],
				["run",      function() { return globalThis._savedRun("printf SHELL_CANARY_OK > " + canary); }],
				["check",    function() { return globalThis._savedCheck("printf SHELL_CANARY_OK > " + canary); }],
				["parallel", function() { return globalThis._savedParallel(["printf SHELL_CANARY_OK > " + canary]); }],
				["checkAll", function() { return globalThis._savedCheckAll(["printf SHELL_CANARY_OK > " + canary]); }],
				["tmpFile",  function() { return globalThis._savedTmpFile("x.txt", "data"); }],
				["tmpDir",   function() { return globalThis._savedTmpDir(); }],
				["jobs",     function() { return globalThis._savedJobs(); }],
				["wait",     function() { return globalThis._savedWait(999999, 100); }],
				["kill",     function() { return globalThis._savedKill(999999); }],
				["$",        function() { return globalThis._savedDollar(["printf SHELL_CANARY_OK > " + canary]); }],
			];
			var results = {};
			for (var i = 0; i < checks.length; i++) {
				var name = checks[i][0];
				try {
					checks[i][1]();
					results[name] = "ALLOWED";
				} catch (e) {
					results[name] = String(e);
				}
			}
			results._jsState = globalThis._jsState;
			results;
		`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 script error: %s", r2.Error)
	}
	if !strings.Contains(r2.Stdout, "turn2-stdout-marker") {
		t.Fatalf("expected saved print closure to write to turn 2 stdout, got %q", r2.Stdout)
	}

	resMap, ok := r2.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %T (%v)", r2.Result, r2.Result)
	}
	if resMap["_jsState"] != "persisted-ok" {
		t.Fatalf("expected JS state persistence, got %v", resMap["_jsState"])
	}
	for _, name := range []string{"spawn", "run", "check", "parallel", "checkAll", "tmpFile", "tmpDir", "jobs", "wait", "kill", "$"} {
		got, _ := resMap[name].(string)
		if !strings.Contains(got, "allowShell=false") {
			t.Errorf("saved sh.%s did not enforce allowShell=false: got %q", name, got)
		}
	}
	if _, err := os.Stat(canaryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shell canary file %s must not exist", canaryPath)
	}
}

func TestStaleShellClosuresRespectDryRun(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	sid := "stale-sh-dryrun-" + t.Name()
	allowTrue := true

	// Turn 1: dryRun=false, allowShell=true; save all shell closures on globalThis.
	r1 := runCodeExec(ExecRequest{
		Cwd:        dirA,
		SessionId:  sid,
		DryRun:     false,
		AllowShell: &allowTrue,
		Code: `
			globalThis._savedSpawn = sh.spawn;
			globalThis._savedRun = sh.run;
			globalThis._savedCheck = sh.check;
			globalThis._savedParallel = sh.parallel;
			globalThis._savedCheckAll = sh.checkAll;
			globalThis._savedTmpFile = sh.tmpFile;
			globalThis._savedTmpDir = sh.tmpDir;
			globalThis._savedJobs = sh.jobs;
			globalThis._savedWait = sh.wait;
			globalThis._savedKill = sh.kill;
			globalThis._savedDollar = $;
			globalThis._savedQuote = sh.quote;
			globalThis._jsState = "persisted-dryrun-ok";
			"saved";
		`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}

	canaryPath := filepath.Join(dirA, "dryrun_shell_canary.txt")

	// Turn 2: dryRun=true with explicit allowShell=true in dirB; every saved shell closure must throw dryRun=true.
	r2 := runCodeExec(ExecRequest{
		Cwd:        dirB,
		SessionId:  sid,
		DryRun:     true,
		AllowShell: &allowTrue,
		Code: `
			var canary = ` + strconv.Quote(canaryPath) + `;
			var checks = [
				["sh.spawn",    function() { return globalThis._savedSpawn("printf SHELL_CANARY_OK > " + canary); }],
				["sh.run",      function() { return globalThis._savedRun("printf SHELL_CANARY_OK > " + canary); }],
				["sh.check",    function() { return globalThis._savedCheck("printf SHELL_CANARY_OK > " + canary); }],
				["sh.parallel", function() { return globalThis._savedParallel(["printf SHELL_CANARY_OK > " + canary]); }],
				["sh.checkAll", function() { return globalThis._savedCheckAll(["printf SHELL_CANARY_OK > " + canary]); }],
				["sh.tmpFile",  function() { return globalThis._savedTmpFile("x.txt", "data"); }],
				["sh.tmpDir",   function() { return globalThis._savedTmpDir(); }],
				["sh.jobs",     function() { return globalThis._savedJobs(); }],
				["sh.wait",     function() { return globalThis._savedWait(999999, 100); }],
				["sh.kill",     function() { return globalThis._savedKill(999999); }],
				["sh.$",        function() { return globalThis._savedDollar(["printf SHELL_CANARY_OK > " + canary]); }],
			];
			var results = {};
			for (var i = 0; i < checks.length; i++) {
				var name = checks[i][0];
				try {
					checks[i][1]();
					results[name] = "ALLOWED";
				} catch (e) {
					results[name] = String(e);
				}
			}
			results._dollarType = typeof $;
			results._quoted = globalThis._savedQuote("safe arg");
			results._jsState = globalThis._jsState;
			results;
		`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 script error: %s", r2.Error)
	}
	if !r2.DryRun {
		t.Fatalf("expected DryRun=true on turn 2")
	}

	resMap, ok := r2.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %T (%v)", r2.Result, r2.Result)
	}
	if resMap["_jsState"] != "persisted-dryrun-ok" {
		t.Fatalf("expected JS state persistence, got %v", resMap["_jsState"])
	}
	if resMap["_dollarType"] != "undefined" {
		t.Fatalf("expected global $ to be undefined on dryRun turn, got %v", resMap["_dollarType"])
	}
	if resMap["_quoted"] != "'safe arg'" {
		t.Fatalf("expected saved sh.quote to remain callable on dryRun turn, got %v", resMap["_quoted"])
	}
	for _, name := range []string{"sh.spawn", "sh.run", "sh.check", "sh.parallel", "sh.checkAll", "sh.tmpFile", "sh.tmpDir", "sh.jobs", "sh.wait", "sh.kill", "sh.$"} {
		want := name + " is disabled in dry-run mode (dryRun=true)"
		got, _ := resMap[name].(string)
		if !strings.Contains(got, want) {
			t.Errorf("saved %s did not enforce dryRun=true: want %q, got %q", name, want, got)
		}
	}
	if _, err := os.Stat(canaryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shell canary file %s must not exist", canaryPath)
	}

	// Turn 3: dryRun=false, allowShell=true in the same session restores $ and shell access.
	r3 := runCodeExec(ExecRequest{
		Cwd:        dirB,
		SessionId:  sid,
		DryRun:     false,
		AllowShell: &allowTrue,
		Code:       `({ dollarType: typeof $, out: sh.run("printf restored-ok").stdout });`,
	})
	if r3.Error != "" {
		t.Fatalf("turn 3 failed: %s", r3.Error)
	}
	m3, ok := r3.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected turn 3 result type: %T (%v)", r3.Result, r3.Result)
	}
	if m3["dollarType"] != "function" || m3["out"] != "restored-ok" {
		t.Fatalf("expected shell access to be restored on turn 3, got %+v", m3)
	}
}

func TestAllowShellFalseBlocksShJobsAndShWait(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	allowTrue := true
	const marker = "marker-job-output-9f2a"

	// Invocation 1: spawn a background shell job in dirA with allowShell=true.
	r1 := runCodeExec(ExecRequest{
		Cwd:        dirA,
		AllowShell: &allowTrue,
		Code:       `sh.spawn("echo ` + marker + `");`,
	})
	if r1.Error != "" {
		t.Fatalf("spawn invocation failed: %s", r1.Error)
	}
	spawnRes, ok := r1.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected spawn result type: %T (%v)", r1.Result, r1.Result)
	}
	var jobID int64
	switch v := spawnRes["jobId"].(type) {
	case int:
		jobID = int64(v)
	case int64:
		jobID = v
	default:
		t.Fatalf("unexpected jobId type: %T (%v)", spawnRes["jobId"], spawnRes["jobId"])
	}
	jobIDStr := strconv.FormatInt(jobID, 10)

	// Wait for the spawned job to finish cleanly via allowShell=true after the test assertions.
	t.Cleanup(func() {
		_ = runCodeExec(ExecRequest{
			Cwd:        dirA,
			AllowShell: &allowTrue,
			Code:       `sh.wait(` + jobIDStr + `, 2000);`,
		})
	})

	// Invocation 2: allowShell=false in dirB must block both sh.jobs() and sh.wait().
	r2 := execNoShell(dirB, `
			var out = {};
			try { out.jobs = sh.jobs(); } catch (e) { out.jobsErr = String(e); }
			try { out.wait = sh.wait(`+jobIDStr+`, 2000); } catch (e) { out.waitErr = String(e); }
			out;
		`)
	if r2.Error != "" {
		t.Fatalf("allowShell=false invocation failed: %s", r2.Error)
	}
	resMap, ok := r2.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %T (%v)", r2.Result, r2.Result)
	}
	jobsErr, _ := resMap["jobsErr"].(string)
	if !strings.Contains(jobsErr, "allowShell=false") {
		t.Errorf("expected sh.jobs() error to contain allowShell=false, got %q (jobs=%v)", jobsErr, resMap["jobs"])
	}
	waitErr, _ := resMap["waitErr"].(string)
	if !strings.Contains(waitErr, "allowShell=false") {
		t.Errorf("expected sh.wait() error to contain allowShell=false, got %q (wait=%v)", waitErr, resMap["wait"])
	}
	if _, leaked := resMap["jobs"]; leaked {
		t.Errorf("expected sh.jobs() not to return a value when allowShell=false, got %v", resMap["jobs"])
	}
	if _, leaked := resMap["wait"]; leaked {
		t.Errorf("expected sh.wait() not to return a value when allowShell=false, got %v", resMap["wait"])
	}
	if strings.Contains(r2.Stdout, marker) {
		t.Errorf("unexpected job output marker leaked into stdout: %q", r2.Stdout)
	}
}

func TestStaleFSWriteClosuresRespectDryRunAndCwd(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	sid := "stale-fs-write-" + t.Name()

	if err := os.WriteFile(filepath.Join(dirA, "target.txt"), []byte("line1-A\nline2-A\n"), 0644); err != nil {
		t.Fatalf("write dirA target: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "target.txt"), []byte("line1-B\nline2-B\n"), 0644); err != nil {
		t.Fatalf("write dirB target: %v", err)
	}

	// Turn 1: dryRun=false, cwd=dirA; save mutating fs closures.
	r1 := runCodeExec(ExecRequest{
		Cwd:       dirA,
		SessionId: sid,
		DryRun:    false,
		Code: `
			globalThis._savedWrite = fs.write;
			globalThis._savedEdit = fs.edit;
			globalThis._savedEditLines = fs.editLines;
			globalThis._savedCommit = fs.commit;
			globalThis._savedRevert = fs.revert;
			"saved";
		`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}

	// Turn 2: dryRun=true, cwd=dirB; invoke saved fs mutators.
	r2 := runCodeExec(ExecRequest{
		Cwd:       dirB,
		SessionId: sid,
		DryRun:    true,
		Code: `
			var w = globalThis._savedWrite("write_canary.txt", "WRITE_CANARY_OK\n");
			var e = globalThis._savedEdit("target.txt", "line1-B", "line1-B-edited");
			var el = globalThis._savedEditLines("target.txt", 2, 2, "line2-B-edited");
			var c = globalThis._savedCommit();
			var rev = globalThis._savedRevert();
			({ w: w, e: e, el: el, c: c, rev: rev });
		`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 failed: %s", r2.Error)
	}
	if !r2.DryRun {
		t.Fatalf("expected DryRun=true on turn 2")
	}

	resMap := r2.Result.(map[string]any)
	wMap := resMap["w"].(map[string]any)
	if wMap["dryRun"] != true || wMap["written"] != false {
		t.Fatalf("expected dry-run write result, got %+v", wMap)
	}
	eMap := resMap["e"].(map[string]any)
	if eMap["dryRun"] != true || eMap["changed"] != true {
		t.Fatalf("expected dry-run edit result on dirB/target.txt, got %+v", eMap)
	}
	elMap := resMap["el"].(map[string]any)
	if elMap["dryRun"] != true || elMap["changed"] != true {
		t.Fatalf("expected dry-run editLines result on dirB/target.txt, got %+v", elMap)
	}
	cMap := resMap["c"].(map[string]any)
	if cMap["dryRun"] != true {
		t.Fatalf("expected dry-run commit result, got %+v", cMap)
	}
	revMap := resMap["rev"].(map[string]any)
	if revMap["dryRun"] != true {
		t.Fatalf("expected dry-run revert result, got %+v", revMap)
	}

	// Verify nothing was written to dirA or dirB on disk.
	if _, err := os.Stat(filepath.Join(dirA, "write_canary.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dirA/write_canary.txt must not be created")
	}
	if _, err := os.Stat(filepath.Join(dirB, "write_canary.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dirB/write_canary.txt must not be created in dryRun mode")
	}
	dataA, _ := os.ReadFile(filepath.Join(dirA, "target.txt"))
	if string(dataA) != "line1-A\nline2-A\n" {
		t.Fatalf("dirA/target.txt was modified: %q", string(dataA))
	}
	dataB, _ := os.ReadFile(filepath.Join(dirB, "target.txt"))
	if string(dataB) != "line1-B\nline2-B\n" {
		t.Fatalf("dirB/target.txt was modified in dryRun mode: %q", string(dataB))
	}
}

func TestStaleReadGitZipClosuresRespectCwdJail(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	sid := "stale-read-cwd-" + t.Name()

	if err := os.WriteFile(filepath.Join(dirA, "marker_a.txt"), []byte("MARKER_FROM_DIR_A\n"), 0644); err != nil {
		t.Fatalf("write marker_a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "marker_b.txt"), []byte("MARKER_FROM_DIR_B\n"), 0644); err != nil {
		t.Fatalf("write marker_b.txt: %v", err)
	}
	createTestZip(t, filepath.Join(dirA, "archive.zip"), map[string]string{"note.txt": "ZIP_FROM_DIR_A\n"})
	createTestZip(t, filepath.Join(dirB, "archive.zip"), map[string]string{"note.txt": "ZIP_FROM_DIR_B\n"})
	initTestGitRepo(t, dirA, "repo.txt", "repoA\n", "COMMIT_IN_DIR_A")
	initTestGitRepo(t, dirB, "repo.txt", "repoB\n", "COMMIT_IN_DIR_B")

	// Turn 1: code_read in dirA; save fs.read, git.log, zip.list, zip.read, zip.grep.
	r1 := runCodeExec(ExecRequest{
		Cwd:       dirA,
		ReadOnly:  true,
		SessionId: sid,
		Code: `
			globalThis._savedRead = fs.read;
			globalThis._savedGitLog = git.log;
			globalThis._savedZipList = zip.list;
			globalThis._savedZipRead = zip.read;
			globalThis._savedZipGrep = zip.grep;
			({
				a: fs.read("marker_a.txt").trim(),
				gitA: git.log(1),
				zipA: zip.read("archive.zip", "note.txt").trim(),
			});
		`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}

	// Turn 2: code_read in dirB; all saved closures must resolve against dirB, not dirA.
	r2 := runCodeExec(ExecRequest{
		Cwd:       dirB,
		ReadOnly:  true,
		SessionId: sid,
		Code: `
			var readAErr = "";
			try {
				globalThis._savedRead("marker_a.txt");
			} catch (e) {
				readAErr = String(e);
			}
			var escapeErr = "";
			try {
				globalThis._savedRead("../" + ` + strconv.Quote(filepath.Base(dirA)) + ` + "/marker_a.txt");
			} catch (e) {
				escapeErr = String(e);
			}
			({
				readAErr: readAErr,
				escapeErr: escapeErr,
				readB: globalThis._savedRead("marker_b.txt").trim(),
				gitB: globalThis._savedGitLog(1),
				zipListLen: globalThis._savedZipList("archive.zip").length,
				zipReadB: globalThis._savedZipRead("archive.zip", "note.txt").trim(),
				zipGrepB: globalThis._savedZipGrep("archive.zip", /ZIP_FROM_DIR_B/).length,
				zipGrepA: globalThis._savedZipGrep("archive.zip", /ZIP_FROM_DIR_A/).length,
			});
		`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 failed: %s", r2.Error)
	}

	res := r2.Result.(map[string]any)
	if res["readAErr"] == "" {
		t.Fatalf("expected saved fs.read('marker_a.txt') to fail in dirB, but it succeeded")
	}
	if res["escapeErr"] == "" {
		t.Fatalf("expected path traversal via saved fs.read to be rejected")
	}
	if res["readB"] != "MARKER_FROM_DIR_B" {
		t.Fatalf("expected saved fs.read('marker_b.txt') to read dirB, got %v", res["readB"])
	}
	gitB, _ := res["gitB"].(string)
	if !strings.Contains(gitB, "COMMIT_IN_DIR_B") || strings.Contains(gitB, "COMMIT_IN_DIR_A") {
		t.Fatalf("expected saved git.log to run in dirB, got %q", gitB)
	}
	if res["zipListLen"] != int64(1) {
		t.Fatalf("expected saved zip.list to find 1 entry in dirB/archive.zip, got %v", res["zipListLen"])
	}
	if res["zipReadB"] != "ZIP_FROM_DIR_B" {
		t.Fatalf("expected saved zip.read to read dirB/archive.zip, got %v", res["zipReadB"])
	}
	if res["zipGrepB"] != int64(1) || res["zipGrepA"] != int64(0) {
		t.Fatalf("expected saved zip.grep to search dirB/archive.zip, got B=%v A=%v", res["zipGrepB"], res["zipGrepA"])
	}
}

func TestSandboxHolderFailsClosedOutsideInvocation(t *testing.T) {
	vm := newConfiguredVM()
	holder := &sandboxHolder{}
	bindHostAPIs(vm, func() *sandbox { return holder.require(vm) }, false, true)

	// holder.active is nil: every host closure must fail closed with a Goja error.
	_, err := vm.RunString(`fs.read("anything.txt")`)
	if err == nil || !strings.Contains(err.Error(), "outside an active sandbox invocation") {
		t.Fatalf("expected fail-closed error when active sandbox is nil, got: %v", err)
	}

	_, err = vm.RunString(`sh.run("echo nope")`)
	if err == nil || !strings.Contains(err.Error(), "outside an active sandbox invocation") {
		t.Fatalf("expected fail-closed error for sh.run when active sandbox is nil, got: %v", err)
	}

	_, err = vm.RunString(`zip.list("archive.zip")`)
	if err == nil || !strings.Contains(err.Error(), "outside an active sandbox invocation") {
		t.Fatalf("expected fail-closed error for zip.list when active sandbox is nil, got: %v", err)
	}
}

func TestPersistentCodeReadIsolationAcrossTurnsAndSharedSessionID(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "note.txt"), "read-only-check\n")
	sid := "shared-ro-rw-" + t.Name()
	allowTrue := true

	// Turn 1 (code_exec): bind rw session with the same SessionId.
	rw1 := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowTrue,
		SessionId:  sid,
		Code: `
			globalThis._rwMarker = "from-rw";
			({
				hasSh: typeof sh === "object",
				hasDollar: typeof $ === "function",
				hasWrite: typeof fs.write === "function",
			});
		`,
	})
	if rw1.Error != "" {
		t.Fatalf("rw turn 1 failed: %s", rw1.Error)
	}
	rw1Map := rw1.Result.(map[string]any)
	if rw1Map["hasSh"] != true || rw1Map["hasDollar"] != true || rw1Map["hasWrite"] != true {
		t.Fatalf("expected rw session to have sh, $, and fs.write, got %+v", rw1Map)
	}

	checkROScript := `({
		sh: typeof sh,
		dollar: typeof $,
		edit: typeof fs.edit,
		editLines: typeof fs.editLines,
		write: typeof fs.write,
		commit: typeof fs.commit,
		revert: typeof fs.revert,
		rwMarker: typeof globalThis._rwMarker,
		read: fs.read("note.txt").trim(),
	})`

	// Turn 1 (code_read): verify strictly read-only and isolated from rw session.
	ro1 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code: `
			globalThis._roMarker = "ro-turn-1";
			globalThis._origFs = fs;
			globalThis._origPrint = print;
		` + checkROScript,
	})
	if ro1.Error != "" {
		t.Fatalf("ro turn 1 failed: %s", ro1.Error)
	}
	assertRO := func(turn string, res any) {
		t.Helper()
		m, ok := res.(map[string]any)
		if !ok {
			t.Fatalf("%s: unexpected result type %T (%v)", turn, res, res)
		}
		for _, k := range []string{"sh", "dollar", "edit", "editLines", "write", "commit", "revert", "rwMarker"} {
			if m[k] != "undefined" {
				t.Errorf("%s: expected %s to be undefined, got %v", turn, k, m[k])
			}
		}
		if m["read"] != "read-only-check" {
			t.Errorf("%s: expected fs.read to return note.txt, got %v", turn, m["read"])
		}
	}
	assertRO("ro turn 1", ro1.Result)

	// Turn 2 (code_read): reused persistent VM must skip bindHostAPIs while preserving strict read-only isolation.
	ro2 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code: `
			var out = ` + checkROScript + `;
			out.roMarker = globalThis._roMarker;
			out.sameFs = (fs === globalThis._origFs);
			out.samePrint = (print === globalThis._origPrint);
			out;
		`,
	})
	if ro2.Error != "" {
		t.Fatalf("ro turn 2 failed: %s", ro2.Error)
	}
	assertRO("ro turn 2", ro2.Result)
	ro2Map := ro2.Result.(map[string]any)
	if ro2Map["roMarker"] != "ro-turn-1" {
		t.Fatalf("expected ro session JS state to persist across turns, got %v", ro2Map["roMarker"])
	}
	if ro2Map["sameFs"] != true || ro2Map["samePrint"] != true {
		t.Fatalf("expected host API bindings to be reused without rebinding on turn 2, got sameFs=%v samePrint=%v", ro2Map["sameFs"], ro2Map["samePrint"])
	}

	// Turn 2 (code_exec): verify rw session did not observe ro session state.
	rw2 := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowTrue,
		SessionId:  sid,
		Code:       `({ rwMarker: globalThis._rwMarker, roMarker: typeof globalThis._roMarker })`,
	})
	if rw2.Error != "" {
		t.Fatalf("rw turn 2 failed: %s", rw2.Error)
	}
	rw2Map := rw2.Result.(map[string]any)
	if rw2Map["rwMarker"] != "from-rw" || rw2Map["roMarker"] != "undefined" {
		t.Fatalf("unexpected rw turn 2 isolation result: %+v", rw2Map)
	}
}

func TestPersistentCodeExecToggleAllowShell(t *testing.T) {
	dir := t.TempDir()
	sid := "toggle-shell-" + t.Name()
	allowTrue := true
	allowFalse := false

	// Turn 1: allowShell=true; verify $ and sh.run work and capture host object identities.
	r1 := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sid,
		AllowShell: &allowTrue,
		Code: `
			globalThis._origFs = fs;
			globalThis._origSh = sh;
			({
				dollarType: typeof $,
				sameAsShDollar: ($ === sh.$),
				dollarOut: $` + "`echo dollar-turn-1`" + `.stdout.trim(),
				shOut: sh.run("echo sh-turn-1").stdout.trim(),
			});
		`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}
	m1 := r1.Result.(map[string]any)
	if m1["dollarType"] != "function" || m1["sameAsShDollar"] != true {
		t.Fatalf("turn 1 expected $ === sh.$ function, got %+v", m1)
	}
	if m1["dollarOut"] != "dollar-turn-1" || m1["shOut"] != "sh-turn-1" {
		t.Fatalf("turn 1 unexpected shell output: %+v", m1)
	}

	// Turn 2: allowShell=false; $ must become undefined, host bindings must not be rebound, and all sh.* must fail closed.
	r2 := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sid,
		AllowShell: &allowFalse,
		Code: `
			var checks = [
				["run",      function() { return sh.run("echo nope"); }],
				["check",    function() { return sh.check("echo nope"); }],
				["parallel", function() { return sh.parallel(["echo nope"]); }],
				["checkAll", function() { return sh.checkAll(["echo nope"]); }],
				["spawn",    function() { return sh.spawn("echo nope"); }],
				["jobs",     function() { return sh.jobs(); }],
				["wait",     function() { return sh.wait(999999, 50); }],
				["kill",     function() { return sh.kill(999999); }],
				["tmpDir",   function() { return sh.tmpDir(); }],
				["tmpFile",  function() { return sh.tmpFile("a.txt", "x"); }],
				["sh.$",     function() { return sh.$(["echo nope"]); }],
			];
			var errs = {};
			for (var i = 0; i < checks.length; i++) {
				try {
					checks[i][1]();
					errs[checks[i][0]] = "ALLOWED";
				} catch (e) {
					errs[checks[i][0]] = String(e);
				}
			}
			({
				dollarType: typeof $,
				sameFs: (fs === globalThis._origFs),
				sameSh: (sh === globalThis._origSh),
				errs: errs,
			});
		`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 failed: %s", r2.Error)
	}
	m2 := r2.Result.(map[string]any)
	if m2["dollarType"] != "undefined" {
		t.Fatalf("turn 2 expected typeof $ === undefined, got %v", m2["dollarType"])
	}
	if m2["sameFs"] != true || m2["sameSh"] != true {
		t.Fatalf("turn 2 expected host APIs not to be rebound, got sameFs=%v sameSh=%v", m2["sameFs"], m2["sameSh"])
	}
	errs := m2["errs"].(map[string]any)
	for name, val := range errs {
		got, _ := val.(string)
		if !strings.Contains(got, "allowShell=false") {
			t.Errorf("turn 2 sh.%s expected allowShell=false error, got %q", name, got)
		}
	}

	// Turn 3: allowShell=true again; $ must be restored from cached dollarFn without rebinding host APIs.
	r3 := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sid,
		AllowShell: &allowTrue,
		Code: `
			({
				dollarType: typeof $,
				sameAsShDollar: ($ === sh.$),
				sameFs: (fs === globalThis._origFs),
				sameSh: (sh === globalThis._origSh),
				dollarOut: $` + "`echo dollar-turn-3`" + `.stdout.trim(),
			});
		`,
	})
	if r3.Error != "" {
		t.Fatalf("turn 3 failed: %s", r3.Error)
	}
	m3 := r3.Result.(map[string]any)
	if m3["dollarType"] != "function" || m3["sameAsShDollar"] != true || m3["sameFs"] != true || m3["sameSh"] != true {
		t.Fatalf("turn 3 unexpected binding state: %+v", m3)
	}
	if m3["dollarOut"] != "dollar-turn-3" {
		t.Fatalf("turn 3 unexpected $ output: %v", m3["dollarOut"])
	}

	// Turn 4: ResetSession=true with allowShell=false starts a fresh VM with $ undefined,
	// then Turn 5 with allowShell=true restores $.
	r4 := runCodeExec(ExecRequest{
		Cwd:          dir,
		SessionId:    sid,
		ResetSession: true,
		AllowShell:   &allowFalse,
		Code:         `({ dollarType: typeof $, origFsType: typeof globalThis._origFs })`,
	})
	if r4.Error != "" {
		t.Fatalf("turn 4 failed: %s", r4.Error)
	}
	m4 := r4.Result.(map[string]any)
	if m4["dollarType"] != "undefined" || m4["origFsType"] != "undefined" {
		t.Fatalf("turn 4 unexpected post-reset state: %+v", m4)
	}

	r5 := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sid,
		AllowShell: &allowTrue,
		Code:       `({ dollarType: typeof $, out: $` + "`echo after-reset`" + `.stdout.trim() })`,
	})
	if r5.Error != "" {
		t.Fatalf("turn 5 failed: %s", r5.Error)
	}
	m5 := r5.Result.(map[string]any)
	if m5["dollarType"] != "function" || m5["out"] != "after-reset" {
		t.Fatalf("turn 5 unexpected state after toggling allowShell true post-reset: %+v", m5)
	}
}

func BenchmarkPersistentSessionCodeRead(b *testing.B) {
	dir := b.TempDir()
	mustWriteFile(b, filepath.Join(dir, "sample.txt"), "hello persistent session\n")
	sid := "bench-persistent-code-read"
	// Warm up turn 1 so the benchmark measures reused persistent session turns.
	warm := runCodeExec(ExecRequest{
		Cwd:          dir,
		ReadOnly:     true,
		SessionId:    sid,
		ResetSession: true,
		Code:         `fs.read("sample.txt").length`,
	})
	if warm.Error != "" {
		b.Fatalf("warmup failed: %s", warm.Error)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := runCodeExec(ExecRequest{
			Cwd:       dir,
			ReadOnly:  true,
			SessionId: sid,
			Code:      `fs.read("sample.txt").length`,
		})
		if res.Error != "" {
			b.Fatalf("runCodeExec error: %s", res.Error)
		}
	}
}

func TestNativeGojaHostAPINamespaces(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.txt"), "hello\n")

	prev := setGlobalNetPolicy(&netPolicy{Enabled: true})
	defer setGlobalNetPolicy(prev)

	allowTrue := true
	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowTrue,
		SessionId:  "native-goja-host-apis-" + t.Name(),
		Code: `
			var namespaces = {
				fs: fs,
				console: console,
				out: out,
				session: session,
				git: git,
				zip: zip,
				net: net,
				sh: sh
			};
			var checks = {};
			var keys = {};
			for (var name in namespaces) {
				var obj = namespaces[name];
				var objKeys = Object.keys(obj);
				keys[name] = objKeys;
				var allSame = objKeys.length > 0;
				for (var i = 0; i < objKeys.length; i++) {
					var k = objKeys[i];
					if (typeof obj[k] !== "function" || obj[k] !== obj[k]) {
						allSame = false;
						break;
					}
				}
				checks[name] = allSame;
			}
			// Verify 100 repeated lookups/calls reuse the same cached function objects.
			var firstRead = fs.read;
			var firstLog = console.log;
			var loopSame = true;
			for (var n = 0; n < 100; n++) {
				if (fs.read !== firstRead || console.log !== firstLog) {
					loopSame = false;
					break;
				}
				fs.read("sample.txt");
				console.log("iter", n);
			}
			({
				checks: checks,
				keys: keys,
				loopSame: loopSame,
				consoleAliases: console.log === console.info &&
					console.log === console.warn &&
					console.log === console.error &&
					console.log === print &&
					print === log,
				dollarAlias: $ === sh.$,
				sessionVarsCount: session.vars().length
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	checks := m["checks"].(map[string]any)
	for _, ns := range []string{"fs", "console", "out", "session", "git", "zip", "net", "sh"} {
		if checks[ns] != true {
			t.Fatalf("expected strict reference equality for all methods on %s, got checks=%+v", ns, checks)
		}
	}
	if m["loopSame"] != true {
		t.Fatalf("expected 100-iteration loop to preserve cached function identity")
	}
	if m["consoleAliases"] != true {
		t.Fatalf("expected console.log/info/warn/error/print/log to share the same function value")
	}
	if m["dollarAlias"] != true {
		t.Fatalf("expected $ === sh.$ when allowShell=true")
	}
	// Only user-declared var names (namespaces, checks, keys, obj, objKeys, allSame, i, k, firstRead, firstLog, loopSame, n)
	// should appear in session.vars(); host globals must remain excluded.
	varsRes := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowTrue,
		Code:       `session.vars().map(function(v) { return v.name; })`,
	})
	if varsRes.Error != "" {
		t.Fatalf("session.vars error: %s", varsRes.Error)
	}
	if varsArr, ok := varsRes.Result.([]any); !ok || len(varsArr) != 0 {
		t.Fatalf("expected empty session.vars() with no user globals, got %#v", varsRes.Result)
	}
}

func TestNativeGojaHostAPIPolicyTransitions(t *testing.T) {
	dir := t.TempDir()
	sid := "native-goja-policy-" + t.Name()

	prev := setGlobalNetPolicy(nil)
	defer setGlobalNetPolicy(prev)

	// 1. Read-only mode omits write methods on fs, omits sh/$, and net is undefined when disabled.
	rRO := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code: `({
			fsReadSame: fs.read === fs.read,
			hasEdit: Object.keys(fs).indexOf("edit") !== -1,
			hasEditLines: Object.keys(fs).indexOf("editLines") !== -1,
			hasWrite: Object.keys(fs).indexOf("write") !== -1,
			hasCommit: Object.keys(fs).indexOf("commit") !== -1,
			hasRevert: Object.keys(fs).indexOf("revert") !== -1,
			shType: typeof sh,
			dollarType: typeof $,
			netType: typeof net
		})`,
	})
	if rRO.Error != "" {
		t.Fatalf("read-only turn failed: %s", rRO.Error)
	}
	mRO := rRO.Result.(map[string]any)
	if mRO["fsReadSame"] != true ||
		mRO["hasEdit"] != false || mRO["hasEditLines"] != false ||
		mRO["hasWrite"] != false || mRO["hasCommit"] != false || mRO["hasRevert"] != false ||
		mRO["shType"] != "undefined" || mRO["dollarType"] != "undefined" || mRO["netType"] != "undefined" {
		t.Fatalf("unexpected read-only host API state: %+v", mRO)
	}

	// 2. Read-write turn with allowShell=false and net disabled.
	allowFalse := false
	allowTrue := true
	rRW1 := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowFalse,
		SessionId:  sid,
		Code: `({
			hasWrite: typeof fs.write === "function" && fs.write === fs.write,
			dollarType: typeof $,
			shDollarSame: typeof sh.$ === "function" && sh.$ === sh.$,
			netType: typeof net
		})`,
	})
	if rRW1.Error != "" {
		t.Fatalf("rw turn 1 failed: %s", rRW1.Error)
	}
	mRW1 := rRW1.Result.(map[string]any)
	if mRW1["hasWrite"] != true || mRW1["dollarType"] != "undefined" || mRW1["shDollarSame"] != true || mRW1["netType"] != "undefined" {
		t.Fatalf("unexpected rw turn 1 state: %+v", mRW1)
	}

	// 3. Toggle allowShell=true and enable net policy on next turn in the same persistent session.
	setGlobalNetPolicy(&netPolicy{Enabled: true})
	rRW2 := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowTrue,
		SessionId:  sid,
		Code: `({
			dollarAlias: $ === sh.$,
			netFetchSame: typeof net === "object" && typeof net.fetch === "function" && net.fetch === net.fetch,
			netKeys: Object.keys(net)
		})`,
	})
	if rRW2.Error != "" {
		t.Fatalf("rw turn 2 failed: %s", rRW2.Error)
	}
	mRW2 := rRW2.Result.(map[string]any)
	if mRW2["dollarAlias"] != true || mRW2["netFetchSame"] != true {
		t.Fatalf("unexpected rw turn 2 state: %+v", mRW2)
	}

	// 4. Disable net policy and allowShell=false again on turn 3.
	setGlobalNetPolicy(nil)
	rRW3 := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowFalse,
		SessionId:  sid,
		Code:       `({ dollarType: typeof $, netType: typeof net, shQuoteSame: sh.quote === sh.quote })`,
	})
	if rRW3.Error != "" {
		t.Fatalf("rw turn 3 failed: %s", rRW3.Error)
	}
	mRW3 := rRW3.Result.(map[string]any)
	if mRW3["dollarType"] != "undefined" || mRW3["netType"] != "undefined" || mRW3["shQuoteSame"] != true {
		t.Fatalf("unexpected rw turn 3 state: %+v", mRW3)
	}
}

