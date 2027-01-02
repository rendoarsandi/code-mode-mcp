package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitForFileNonEmpty(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			if s := strings.TrimSpace(string(data)); s != "" {
				return s
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for non-empty file %s", path)
	return ""
}

func TestStdioNotificationsCancelledKillsShellProcessGroupAndRecoversSession(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "child.pid")
	sessID := "cancel-shell-" + t.Name()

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
		err := serveStdioWithWorkers(inR, outW, 1)
		_ = outW.Close()
		srvDone <- err
	}()

	// Launch a long-running shell command spawning a grandchild process inside code_exec.
	slowReq := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"sessionId":%s,"timeoutMs":60000,"code":"sh.check('sleep 20 & echo $! > child.pid; wait'); return 'should-not-finish'"}}}`+"\n",
		mustJSON(tmp), mustJSON(sessID),
	)
	if _, err := inW.WriteString(slowReq); err != nil {
		t.Fatal(err)
	}

	waitForFileNonEmpty(t, pidFile, 5*time.Second)
	pid := readPIDFile(t, pidFile)

	// Send MCP notifications/cancelled for requestId=1 while the single worker is saturated.
	tCancel := time.Now()
	cancelNotif := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"client timeout"}}` + "\n"
	followReq := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"sessionId":%s,"code":"const ok = 'recovered'; return ok;"}}}`+"\n",
		mustJSON(tmp), mustJSON(sessID),
	)
	if _, err := inW.WriteString(cancelNotif + followReq); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var responses []rpcResponse
	var rawLines []string
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		rawLines = append(rawLines, line)
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json response %q: %v", line, err)
		}
		responses = append(responses, resp)
	}
	elapsed := time.Since(tCancel)
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if elapsed >= 5*time.Second {
		t.Fatalf("expected cancellation + follow-up to complete promptly (<5s), took %v", elapsed)
	}
	// Grandchild process in the spawned process group must be terminated.
	waitForPIDDead(t, pid, 2*time.Second)

	// Per MCP spec, cancelled request (id=1) must not emit a response; follow-up (id=2) must succeed.
	if len(responses) != 1 || string(responses[0].ID) != "2" {
		t.Fatalf("expected only response id=2 after cancelling id=1, got %d responses: %v", len(responses), rawLines)
	}
	if !strings.Contains(rawLines[0], "recovered") || strings.Contains(rawLines[0], `"isError":true`) {
		t.Fatalf("unexpected follow-up response after cancellation: %s", rawLines[0])
	}
}

func TestStdioNotificationsCancelledInterruptsJSAndSkipsQueuedRequest(t *testing.T) {
	tmp := t.TempDir()
	startedFile := filepath.Join(tmp, "started.txt")
	queuedMarker := filepath.Join(tmp, "queued.txt")
	sessID := "cancel-js-" + t.Name()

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
		// 1 worker: req-a occupies the worker, req-b waits in the queue.
		err := serveStdioWithWorkers(inR, outW, 1)
		_ = outW.Close()
		srvDone <- err
	}()

	reqA := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":"req-a","method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"sessionId":%s,"timeoutMs":60000,"code":"fs.write('started.txt','1'); fs.commit(); while (true) {}"}}}`+"\n",
		mustJSON(tmp), mustJSON(sessID),
	)
	reqB := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":"req-b","method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"fs.write('queued.txt','ran')"}}}`+"\n",
		mustJSON(tmp),
	)
	if _, err := inW.WriteString(reqA + reqB); err != nil {
		t.Fatal(err)
	}

	waitForFileNonEmpty(t, startedFile, 5*time.Second)

	tCancel := time.Now()
	cancelB := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"req-b"}}` + "\n"
	cancelA := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"req-a"}}` + "\n"
	cancelUnknown := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"unknown-id"}}` + "\n"
	reqC := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":"req-c","method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"sessionId":%s,"code":"const v = 42; return v;"}}}`+"\n",
		mustJSON(tmp), mustJSON(sessID),
	)
	if _, err := inW.WriteString(cancelB + cancelA + cancelUnknown + reqC); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var rawLines []string
	var ids []string
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		rawLines = append(rawLines, line)
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json response %q: %v", line, err)
		}
		ids = append(ids, string(resp.ID))
	}
	elapsed := time.Since(tCancel)
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if elapsed >= 5*time.Second {
		t.Fatalf("expected JS interrupt cancellation to finish promptly, took %v", elapsed)
	}
	if _, err := os.Stat(queuedMarker); !os.IsNotExist(err) {
		t.Fatalf("queued cancelled request req-b should not have executed (stat err=%v)", err)
	}
	if len(ids) != 1 || ids[0] != `"req-c"` {
		t.Fatalf("expected only req-c response, got ids=%v lines=%v", ids, rawLines)
	}
	if !strings.Contains(rawLines[0], "42") || strings.Contains(rawLines[0], `"isError":true`) {
		t.Fatalf("unexpected req-c response: %s", rawLines[0])
	}
}

func TestStdioWriteErrorCancelsInflightShell(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "pipe-child.pid")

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
		err := serveStdioWithWorkers(inR, outW, 2)
		_ = outW.Close()
		srvDone <- err
	}()

	slowReq := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"timeoutMs":60000,"code":"sh.run('sleep 20 & echo $! > pipe-child.pid; wait')"}}}`+"\n",
		mustJSON(tmp),
	)
	if _, err := inW.WriteString(slowReq); err != nil {
		t.Fatal(err)
	}
	waitForFileNonEmpty(t, pidFile, 5*time.Second)
	pid := readPIDFile(t, pidFile)

	// Simulate broken client transport: close stdout reader and trigger a fast response write.
	_ = outR.Close()
	tFail := time.Now()
	_, _ = inW.WriteString(`{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n")
	_ = inW.Close()

	srvErr := <-srvDone
	_ = inR.Close()
	if srvErr == nil {
		t.Fatalf("expected broken pipe write error from serveStdioWithWorkers, got nil")
	}
	if elapsed := time.Since(tFail); elapsed >= 5*time.Second {
		t.Fatalf("expected broken transport to cancel in-flight shell promptly, took %v", elapsed)
	}
	waitForPIDDead(t, pid, 2*time.Second)
}

func TestSearchPathsOption(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"cmd", filepath.Join("internal", "sub"), "docs"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, filepath.Join(dir, "cmd", "app.go"), "package cmd\nfunc RunChangelog() string { return \"changelog-cmd\" }\n")
	mustWriteFile(t, filepath.Join(dir, "internal", "sub", "sync.go"), "package sub\nfunc SyncChangelog() string { return RunChangelog() }\n")
	mustWriteFile(t, filepath.Join(dir, "docs", "notes.md"), "changelog in docs\n")

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
const grepDirs = fs.grep("changelog", { paths: ["cmd", "internal"], ignoreCase: true });
const grepDedup = fs.grep("changelog", { paths: ["cmd", "cmd/app.go"], ignoreCase: true });
const grepEmpty = fs.grep("changelog", { paths: [] });
const grepSingleStr = fs.grep("changelog", { paths: "cmd", ignoreCase: true });
const grepManyPaths = fs.grepMany(["RunChangelog", "SyncChangelog"], { paths: ["cmd", "internal"] });
const grepFnPaths = fs.grepFn("changelog-cmd", { paths: ["cmd", "internal"] });
const symPaths = fs.findSymbol("SyncChangelog", { paths: ["cmd", "internal"] });
const callerPaths = fs.callers("RunChangelog", { paths: ["internal"] });
return {
	grepDirFiles: grepDirs.map(h => h.file),
	grepDedupCount: grepDedup.length,
	grepEmptyCount: grepEmpty.length,
	grepSingleCount: grepSingleStr.length,
	grepManyCounts: grepManyPaths.map(r => r.count),
	grepFnSyms: grepFnPaths.map(f => f.symbol),
	symFiles: symPaths.map(s => s.file),
	callerFiles: callerPaths.map(c => c.file),
};`,
	})
	if res.Error != "" {
		t.Fatalf("TestSearchPathsOption failed: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T (%#v)", res.Result, res.Result)
	}
	gotFiles := fmt.Sprint(m["grepDirFiles"])
	if !strings.Contains(gotFiles, "cmd/app.go") || !strings.Contains(gotFiles, "internal/sub/sync.go") || strings.Contains(gotFiles, "docs/notes.md") {
		t.Fatalf("unexpected grepDirFiles: %s", gotFiles)
	}
	if fmt.Sprint(m["grepDedupCount"]) != "1" {
		t.Fatalf("expected overlapping paths to deduplicate to 1 hit, got %v", m["grepDedupCount"])
	}
	if fmt.Sprint(m["grepEmptyCount"]) != "0" {
		t.Fatalf("expected empty paths:[] to return 0 hits, got %v", m["grepEmptyCount"])
	}
	if fmt.Sprint(m["grepSingleCount"]) != "1" {
		t.Fatalf("expected single-string paths to return 1 hit, got %v", m["grepSingleCount"])
	}
	if fmt.Sprint(m["grepManyCounts"]) != "[2 1]" {
		t.Fatalf("unexpected grepManyCounts: %v", m["grepManyCounts"])
	}
	if fmt.Sprint(m["grepFnSyms"]) != "[RunChangelog]" {
		t.Fatalf("unexpected grepFnSyms: %v", m["grepFnSyms"])
	}
	if fmt.Sprint(m["symFiles"]) != "[internal/sub/sync.go]" {
		t.Fatalf("unexpected symFiles: %v", m["symFiles"])
	}
	if fmt.Sprint(m["callerFiles"]) != "[internal/sub/sync.go]" {
		t.Fatalf("unexpected callerFiles: %v", m["callerFiles"])
	}

	// Error cases: combining paths with glob/dir/path, empty element, and traversal containment.
	for _, tc := range []struct {
		name string
		code string
		want string
	}{
		{"combine_with_glob", `fs.grep("changelog", { glob: "*.go", paths: ["cmd"] })`, `cannot combine "paths"`},
		{"combine_with_pos_glob", `fs.grep("changelog", "cmd", { paths: ["internal"] })`, `cannot combine "paths"`},
		{"empty_elem", `fs.grep("changelog", { paths: ["cmd", ""] })`, "cannot contain empty strings"},
		{"grepMany_item_conflict", `fs.grepMany([{ pattern: "changelog", dir: "cmd", paths: ["internal"] }])`, `cannot combine "paths"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: tc.code})
			if !strings.Contains(r.Error, tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, r.Error)
			}
		})
	}
}

func TestGitDiffBaseHead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	mustWriteFile(t, filepath.Join(dir, "a.txt"), "v1\n")
	mustWriteFile(t, filepath.Join(dir, "b.txt"), "b1\n")
	runGit("add", "a.txt", "b.txt")
	runGit("commit", "-q", "-m", "c1")

	mustWriteFile(t, filepath.Join(dir, "a.txt"), "v2\n")
	mustWriteFile(t, filepath.Join(dir, "b.txt"), "b2\n")
	runGit("add", "a.txt", "b.txt")
	runGit("commit", "-q", "-m", "c2")

	mustWriteFile(t, filepath.Join(dir, "a.txt"), "v3\n")

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `({
			baseHead: git.diff({ base: "HEAD~1", head: "HEAD", path: "a.txt" }),
			baseHeadStat: git.diff({ base: "HEAD~1", head: "HEAD", stat: true }),
			baseWorktree: git.diff({ base: "HEAD~1", path: "a.txt" }),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("TestGitDiffBaseHead failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	bh := fmt.Sprint(m["baseHead"])
	if !strings.Contains(bh, "-v1") || !strings.Contains(bh, "+v2") || strings.Contains(bh, "+v3") {
		t.Fatalf("unexpected base+head diff: %s", bh)
	}
	bhs := fmt.Sprint(m["baseHeadStat"])
	if !strings.Contains(bhs, "a.txt") || !strings.Contains(bhs, "b.txt") {
		t.Fatalf("unexpected base+head stat diff: %s", bhs)
	}
	bw := fmt.Sprint(m["baseWorktree"])
	if !strings.Contains(bw, "-v1") || !strings.Contains(bw, "+v3") {
		t.Fatalf("unexpected base-only worktree diff: %s", bw)
	}

	for _, tc := range []struct {
		name string
		code string
		want string
	}{
		{"head_without_base", `git.diff({ head: "HEAD" })`, "head option requires base"},
		{"rev_and_base", `git.diff({ rev: "HEAD~1..HEAD", base: "HEAD~1" })`, "cannot combine rev/ref with base/head"},
		{"staged_base_head", `git.diff({ staged: true, base: "HEAD~1", head: "HEAD" })`, "cannot combine staged/cached with both base and head"},
		{"flag_injection_base", `git.diff({ base: "--no-index", head: "HEAD" })`, "cannot start with '-'"},
		{"flag_injection_head", `git.diff({ base: "HEAD~1", head: "--stat" })`, "cannot start with '-'"},
		{"bad_base_type", `git.diff({ base: 123, head: "HEAD" })`, "base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: tc.code})
			if !strings.Contains(r.Error, tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, r.Error)
			}
		})
	}
}
