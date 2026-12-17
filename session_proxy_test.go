package main

import (
	"archive/zip"
	"errors"
	"os"
	"os/exec"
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
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644); err != nil {
		t.Fatalf("write git file: %v", err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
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
	allowFalse := false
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
	r2 := runCodeExec(ExecRequest{
		Cwd:        dirB,
		AllowShell: &allowFalse,
		Code: `
			var out = {};
			try { out.jobs = sh.jobs(); } catch (e) { out.jobsErr = String(e); }
			try { out.wait = sh.wait(` + jobIDStr + `, 2000); } catch (e) { out.waitErr = String(e); }
			out;
		`,
	})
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
